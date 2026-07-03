package plan

import (
	"fmt"
	"time"

	"github.com/influxdata/influxdb/services/meta"

	"metamaker/internal/scan"
)

// ConflictClass 磁盘 shard 与现有 meta 的对账分类。
type ConflictClass string

const (
	// C1 一致：ID 已在 meta 同 db/rp 下注册，且磁盘数据范围落在所属组窗口内（influxd 新建的正常 shard）。
	C1Consistent ConflictClass = "C1-consistent"
	// C2 混合/复用：ID 已在 meta 注册，但磁盘数据超出所属组窗口（目录被新 meta 复用，新旧数据混合），
	// 或注册位置（db/rp）与磁盘路径不符。纯靠 meta 无法修复，默认中止 patch。
	C2Mixed ConflictClass = "C2-mixed"
	// C3 缺失注册：磁盘有数据、meta 无记录（本次恢复主体），patch 注入 shard group。
	C3Unregistered ConflictClass = "C3-unregistered"
	// C4 空注册：meta 有记录、磁盘无对应目录（influxd 注册了但还没写过数据），保留不动。
	C4MetaOnly ConflictClass = "C4-meta-only"
	// C5 空目录：磁盘 shard 目录无任何 TSM/WAL 数据且 meta 无记录，无法推断时间范围，跳过并提示。
	C5EmptyDir ConflictClass = "C5-empty-dir"
)

// metaShardLoc meta 中一个 shard 的注册位置。
type metaShardLoc struct {
	DB, RP string
	Group  *meta.ShardGroupInfo
}

// Conflict 一条对账记录。
type Conflict struct {
	Class  ConflictClass     `json:"class"`
	Shard  *scan.ShardOnDisk `json:"shard,omitempty"` // C4 时为 nil
	Detail string            `json:"detail"`

	// C4 专用
	MetaDB      string `json:"meta_db,omitempty"`
	MetaRP      string `json:"meta_rp,omitempty"`
	MetaShardID uint64 `json:"meta_shard_id,omitempty"`
}

// indexMetaShards 建立 shard ID → 注册位置 的索引（跳过已删除的组）。
func indexMetaShards(d *meta.Data) map[uint64][]metaShardLoc {
	idx := map[uint64][]metaShardLoc{}
	for di := range d.Databases {
		db := &d.Databases[di]
		for ri := range db.RetentionPolicies {
			rp := &db.RetentionPolicies[ri]
			for gi := range rp.ShardGroups {
				g := &rp.ShardGroups[gi]
				if g.Deleted() {
					continue
				}
				for si := range g.Shards {
					id := g.Shards[si].ID
					idx[id] = append(idx[id], metaShardLoc{DB: db.Name, RP: rp.Name, Group: g})
				}
			}
		}
	}
	return idx
}

// Classify 对账：磁盘 shard（含 _internal，但 _internal 只参与 C2 检测不产生 C3）vs 现有 meta。
func Classify(cur *meta.Data, shards []scan.ShardOnDisk) []Conflict {
	idx := indexMetaShards(cur)
	var out []Conflict
	seenOnDisk := map[uint64]bool{}

	for i := range shards {
		s := &shards[i]
		seenOnDisk[s.ID] = true
		locs := idx[s.ID]

		if len(locs) == 0 {
			if s.Empty() {
				out = append(out, Conflict{Class: C5EmptyDir, Shard: s,
					Detail: "empty shard dir with no TSM/WAL data and no meta record; cannot infer time range (consider archiving the dir)"})
				continue
			}
			if s.DB == "_internal" {
				// _internal 旧 shard 不注入（监控数据可弃），仅参与 MaxShardID 计算
				out = append(out, Conflict{Class: C5EmptyDir, Shard: s,
					Detail: "_internal shard not registered in meta; skipped by policy (old monitoring data, recommend archiving)"})
				continue
			}
			out = append(out, Conflict{Class: C3Unregistered, Shard: s,
				Detail: fmt.Sprintf("on disk with data [%s, %s] but missing from meta; will register",
					s.MinTime().Format(time.RFC3339), s.MaxTime().Format(time.RFC3339))})
			continue
		}

		// ID 在 meta 中注册（可能多处——本身就是异常）
		var matched *metaShardLoc
		for li := range locs {
			if locs[li].DB == s.DB && locs[li].RP == s.RP {
				matched = &locs[li]
				break
			}
		}
		if matched == nil {
			out = append(out, Conflict{Class: C2Mixed, Shard: s,
				Detail: fmt.Sprintf("shard ID %d registered in meta under %s/%s but disk dir is %s/%s",
					s.ID, locs[0].DB, locs[0].RP, s.DB, s.RP)})
			continue
		}
		if len(locs) > 1 {
			out = append(out, Conflict{Class: C2Mixed, Shard: s,
				Detail: fmt.Sprintf("shard ID %d registered %d times in meta (corrupt meta)", s.ID, len(locs))})
			continue
		}

		g := matched.Group
		if s.Empty() {
			out = append(out, Conflict{Class: C1Consistent, Shard: s,
				Detail: "registered in meta; dir has no data yet"})
			continue
		}
		// 磁盘数据必须完全落在组窗口 [Start, End) 内
		if !s.MinTime().Before(g.StartTime) && s.MaxTime().Before(g.EndTime) {
			out = append(out, Conflict{Class: C1Consistent, Shard: s,
				Detail: fmt.Sprintf("registered, data within group window [%s, %s)",
					g.StartTime.Format(time.RFC3339), g.EndTime.Format(time.RFC3339))})
		} else {
			out = append(out, Conflict{Class: C2Mixed, Shard: s,
				Detail: fmt.Sprintf("dir REUSED: meta group window [%s, %s) but disk data spans [%s, %s] — old and new data mixed in one shard; see README C2 SOP (export/split/re-import)",
					g.StartTime.Format(time.RFC3339), g.EndTime.Format(time.RFC3339),
					s.MinTime().Format(time.RFC3339), s.MaxTime().Format(time.RFC3339))})
		}
	}

	// C4：meta 有、磁盘无
	for id, locs := range idx {
		if seenOnDisk[id] {
			continue
		}
		for _, loc := range locs {
			out = append(out, Conflict{Class: C4MetaOnly, MetaDB: loc.DB, MetaRP: loc.RP, MetaShardID: id,
				Detail: fmt.Sprintf("shard %d registered in meta under %s/%s but no dir on disk (empty shard, harmless)", id, loc.DB, loc.RP)})
		}
	}
	return out
}

// ByClass 按类别过滤。
func ByClass(cs []Conflict, class ConflictClass) []Conflict {
	var out []Conflict
	for _, c := range cs {
		if c.Class == class {
			out = append(out, c)
		}
	}
	return out
}
