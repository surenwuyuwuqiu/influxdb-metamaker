// Package plan 构造 meta.db 补丁：把磁盘上未注册的 shard 注入现有 meta.Data。
package plan

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/influxdata/influxdb/services/meta"

	"metamaker/internal/infer"
	"metamaker/internal/scan"
)

// Options 补丁构造选项。
type Options struct {
	DBFilter      string        // 非空时只处理该 db 的 C3 shard
	SGDOverride   time.Duration // >0 时强制使用该 ShardGroupDuration
	SkipConflicts bool          // C2 存在时跳过这些 shard 继续（默认中止）
	AllowSpanning bool          // 允许为跨窗口 shard 生成加宽组（默认中止）
}

// AddedGroup 一次注入动作的记录。
type AddedGroup struct {
	DB       string    `json:"db"`
	RP       string    `json:"rp"`
	GroupID  uint64    `json:"group_id"`
	ShardID  uint64    `json:"shard_id"`
	Start    time.Time `json:"start"`
	End      time.Time `json:"end"`
	Appended bool      `json:"appended"` // true = 追加进已有组而非新建
}

// Patch 补丁结果。NewMeta 是可直接序列化写出的新 meta。
type Patch struct {
	NewMeta   *meta.Data
	Added     []AddedGroup
	Conflicts []Conflict
	Warnings  []string
}

// BuildPatch 基于现有 meta 注入缺失 shard group。cur 不会被修改。
func BuildPatch(cur *meta.Data, scanRes *scan.Result, opts Options) (*Patch, error) {
	newData := cur.Clone()
	p := &Patch{NewMeta: newData}

	p.Conflicts = Classify(newData, scanRes.Shards)

	if c2 := ByClass(p.Conflicts, C2Mixed); len(c2) > 0 {
		if !opts.SkipConflicts {
			var b strings.Builder
			fmt.Fprintf(&b, "%d C2 (mixed/reused shard dir) conflicts found — patching would leave data unqueryable (see issue #9413). Resolve them first (README C2 SOP) or pass --skip-conflicts to patch the rest:\n", len(c2))
			for _, c := range c2 {
				fmt.Fprintf(&b, "  - %s: %s\n", c.Shard.Key(), c.Detail)
			}
			return p, fmt.Errorf("%s", b.String())
		}
		for _, c := range c2 {
			p.Warnings = append(p.Warnings, fmt.Sprintf("SKIPPED C2 shard %s: %s", c.Shard.Key(), c.Detail))
		}
	}

	// 收集待注入的 C3 shard，按 db/rp 分组
	type rpKey struct{ db, rp string }
	byRP := map[rpKey][]scan.ShardOnDisk{}
	for _, c := range ByClass(p.Conflicts, C3Unregistered) {
		s := *c.Shard
		if opts.DBFilter != "" && s.DB != opts.DBFilter {
			p.Warnings = append(p.Warnings, fmt.Sprintf(
				"shard %s is unregistered but excluded by -db filter (%s); it will remain unqueryable", s.Key(), opts.DBFilter))
			continue
		}
		k := rpKey{s.DB, s.RP}
		byRP[k] = append(byRP[k], s)
	}
	if len(byRP) == 0 {
		p.Warnings = append(p.Warnings, "no unregistered shards to inject; meta is unchanged except Index bump")
	}

	keys := make([]rpKey, 0, len(byRP))
	for k := range byRP {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].db != keys[j].db {
			return keys[i].db < keys[j].db
		}
		return keys[i].rp < keys[j].rp
	})

	nextSGID := newData.MaxShardGroupID

	for _, k := range keys {
		shards := byRP[k]
		dbi := newData.Database(k.db)
		if dbi == nil {
			return p, fmt.Errorf("database %q not found in meta — create it first (CREATE DATABASE) or use 'metamaker build'", k.db)
		}
		rpi := dbi.RetentionPolicy(k.rp)
		if rpi == nil {
			return p, fmt.Errorf("retention policy %q on %q not found in meta — create it first (CREATE RETENTION POLICY)", k.rp, k.db)
		}

		// 确定 SGD：override > RP 已声明值 > 规则推断
		sgd := opts.SGDOverride
		src := "flag"
		if sgd <= 0 {
			if rpi.ShardGroupDuration > 0 {
				sgd, src = rpi.ShardGroupDuration, "meta RP"
			} else {
				res := infer.Infer(rpi.Duration, shards)
				sgd, src = res.SGD, res.Source
				p.Warnings = append(p.Warnings, res.Notes...)
			}
		}
		p.Warnings = append(p.Warnings, fmt.Sprintf("%s/%s: using ShardGroupDuration=%s (source: %s)", k.db, k.rp, sgd, src))

		violations := infer.Validate(sgd, shards)
		spanning := map[uint64]bool{}
		if len(violations) > 0 {
			if !opts.AllowSpanning {
				var b strings.Builder
				fmt.Fprintf(&b, "%d shard(s) in %s/%s span beyond a single %s window — SGD may be wrong (try -sgd) or pass --allow-spanning-groups:\n", len(violations), k.db, k.rp, sgd)
				for _, v := range violations {
					fmt.Fprintf(&b, "  - %s\n", v)
				}
				return p, fmt.Errorf("%s", b.String())
			}
			for _, v := range violations {
				spanning[v.Shard.ID] = true
				p.Warnings = append(p.Warnings, fmt.Sprintf("WIDENED group for spanning shard %s: %s", v.Shard.Key(), v))
			}
		}

		sort.Slice(shards, func(i, j int) bool { return shards[i].Min < shards[j].Min })

		for _, s := range shards {
			start := s.MinTime().Truncate(sgd)
			end := start.Add(sgd)
			if spanning[s.ID] {
				end = s.MaxTime().Truncate(sgd).Add(sgd)
			}

			// 已有组覆盖该数据起点 → 追加而非新建
			if g := groupContaining(rpi, s.MinTime()); g != nil {
				if !s.MaxTime().Before(g.EndTime) {
					return p, fmt.Errorf("shard %s data [%s, %s] starts inside existing group %d window [%s, %s) but extends beyond it — cannot place safely",
						s.Key(), s.MinTime().Format(time.RFC3339), s.MaxTime().Format(time.RFC3339),
						g.ID, g.StartTime.Format(time.RFC3339), g.EndTime.Format(time.RFC3339))
				}
				g.Shards = append(g.Shards, meta.ShardInfo{ID: s.ID})
				p.Added = append(p.Added, AddedGroup{DB: k.db, RP: k.rp, GroupID: g.ID, ShardID: s.ID,
					Start: g.StartTime, End: g.EndTime, Appended: true})
				p.Warnings = append(p.Warnings, fmt.Sprintf(
					"shard %d appended to EXISTING group %d (window already occupied) — queries merge all shards in a group, acceptable for recovery", s.ID, g.ID))
				continue
			}

			nextSGID++
			rpi.ShardGroups = append(rpi.ShardGroups, meta.ShardGroupInfo{
				ID:        nextSGID,
				StartTime: start.UTC(),
				EndTime:   end.UTC(),
				Shards:    []meta.ShardInfo{{ID: s.ID}},
			})
			p.Added = append(p.Added, AddedGroup{DB: k.db, RP: k.rp, GroupID: nextSGID, ShardID: s.ID, Start: start, End: end})
		}

		sort.Sort(meta.ShardGroupInfos(rpi.ShardGroups))
		if err := checkNoOverlap(k.db, k.rp, rpi.ShardGroups); err != nil {
			return p, err
		}
	}

	// 计数器修正：覆盖全部 db（含 _internal）的磁盘最大 ID，防止未来分配冲突
	if diskMax := scanRes.MaxShardID(); diskMax > newData.MaxShardID {
		newData.MaxShardID = diskMax
	}
	if nextSGID > newData.MaxShardGroupID {
		newData.MaxShardGroupID = nextSGID
	}
	newData.Index++

	return p, nil
}

// groupContaining 返回包含时刻 t 的未删除组（Contains 语义 [Start, End)）。
func groupContaining(rpi *meta.RetentionPolicyInfo, t time.Time) *meta.ShardGroupInfo {
	for i := range rpi.ShardGroups {
		g := &rpi.ShardGroups[i]
		if g.Deleted() {
			continue
		}
		if !t.Before(g.StartTime) && t.Before(g.EndTime) {
			return g
		}
	}
	return nil
}

// checkNoOverlap 校验同 RP 内未删除组的 [Start, End) 两两不相交（要求已按 StartTime 排序）。
func checkNoOverlap(db, rp string, groups []meta.ShardGroupInfo) error {
	var prev *meta.ShardGroupInfo
	for i := range groups {
		g := &groups[i]
		if g.Deleted() {
			continue
		}
		if prev != nil && g.StartTime.Before(prev.EndTime) {
			return fmt.Errorf("overlapping shard groups in %s/%s: group %d [%s, %s) overlaps group %d [%s, %s)",
				db, rp,
				prev.ID, prev.StartTime.Format(time.RFC3339), prev.EndTime.Format(time.RFC3339),
				g.ID, g.StartTime.Format(time.RFC3339), g.EndTime.Format(time.RFC3339))
		}
		prev = g
	}
	return nil
}
