// Package verify 校验 meta.db 与磁盘 data/wal 的一致性不变式。只读。
package verify

import (
	"fmt"
	"time"

	"github.com/influxdata/influxdb/services/meta"

	"metamaker/internal/scan"
)

// Severity 校验发现的级别。
type Severity string

const (
	SevError Severity = "ERROR" // 会导致数据查不到/误删，必须处理
	SevWarn  Severity = "WARN"  // 建议关注
	SevInfo  Severity = "INFO"
)

// Finding 一条校验发现。
type Finding struct {
	Severity Severity `json:"severity"`
	Message  string   `json:"message"`
}

// Result 校验结果。
type Result struct {
	Findings []Finding `json:"findings"`
}

func (r *Result) add(sev Severity, format string, args ...interface{}) {
	r.Findings = append(r.Findings, Finding{Severity: sev, Message: fmt.Sprintf(format, args...)})
}

// HasErrors 是否存在 ERROR 级发现。
func (r *Result) HasErrors() bool {
	for _, f := range r.Findings {
		if f.Severity == SevError {
			return true
		}
	}
	return false
}

// Verify 执行全部不变式校验。dbFilter 非空时只校验该 db 的 shard 注册情况
// （但 MaxShardID 校验始终覆盖全部 db）。
func Verify(d *meta.Data, scanRes *scan.Result, dbFilter string, now time.Time) *Result {
	res := &Result{}

	type loc struct {
		db, rp string
		g      *meta.ShardGroupInfo
	}
	shardIdx := map[uint64][]loc{}
	var maxGroupID uint64

	for di := range d.Databases {
		db := &d.Databases[di]
		for ri := range db.RetentionPolicies {
			rp := &db.RetentionPolicies[ri]

			// 不变式：组按 StartTime 升序、无重叠、对齐、宽度匹配 SGD
			var prev *meta.ShardGroupInfo
			for gi := range rp.ShardGroups {
				g := &rp.ShardGroups[gi]
				if g.ID > maxGroupID {
					maxGroupID = g.ID
				}
				if g.Deleted() {
					res.add(SevInfo, "%s/%s group %d is marked deleted (DeletedAt=%s)", db.Name, rp.Name, g.ID, g.DeletedAt)
					continue
				}
				if !g.TruncatedAt.IsZero() {
					res.add(SevWarn, "%s/%s group %d has non-zero TruncatedAt=%s", db.Name, rp.Name, g.ID, g.TruncatedAt)
				}
				if !g.EndTime.After(g.StartTime) {
					res.add(SevError, "%s/%s group %d has invalid window [%s, %s)", db.Name, rp.Name, g.ID,
						g.StartTime.Format(time.RFC3339), g.EndTime.Format(time.RFC3339))
				}
				if rp.ShardGroupDuration > 0 {
					if !g.StartTime.Equal(g.StartTime.Truncate(rp.ShardGroupDuration)) {
						res.add(SevWarn, "%s/%s group %d StartTime %s not aligned to SGD %s", db.Name, rp.Name, g.ID,
							g.StartTime.Format(time.RFC3339), rp.ShardGroupDuration)
					}
					w := g.EndTime.Sub(g.StartTime)
					if w != rp.ShardGroupDuration && (w%rp.ShardGroupDuration) != 0 {
						res.add(SevWarn, "%s/%s group %d width %s is not SGD %s or a multiple of it", db.Name, rp.Name, g.ID, w, rp.ShardGroupDuration)
					}
				}
				if prev != nil && g.StartTime.Before(prev.EndTime) {
					res.add(SevError, "%s/%s groups %d and %d overlap", db.Name, rp.Name, prev.ID, g.ID)
				}
				if prev != nil && g.StartTime.Before(prev.StartTime) {
					res.add(SevError, "%s/%s shard groups not sorted by StartTime (group %d before %d)", db.Name, rp.Name, g.ID, prev.ID)
				}
				// retention 安全：过期组会被 retention service 删除
				if rp.Duration > 0 && !g.EndTime.Add(rp.Duration).After(now) {
					res.add(SevError, "%s/%s group %d EndTime+Duration (%s) is in the past — retention service would DELETE it immediately",
						db.Name, rp.Name, g.ID, g.EndTime.Add(rp.Duration).Format(time.RFC3339))
				}
				for si := range g.Shards {
					shardIdx[g.Shards[si].ID] = append(shardIdx[g.Shards[si].ID], loc{db.Name, rp.Name, g})
				}
				prev = g
			}
		}
	}

	// 不变式：每个磁盘非空 shard 注册恰好一次，且数据范围 ⊆ 组窗口
	var diskMax uint64
	for i := range scanRes.Shards {
		s := &scanRes.Shards[i]
		if s.ID > diskMax {
			diskMax = s.ID
		}
		if dbFilter != "" && s.DB != dbFilter {
			continue
		}
		if s.DB == "_internal" {
			continue
		}
		locs := shardIdx[s.ID]
		if s.Empty() {
			if len(locs) == 0 {
				res.add(SevInfo, "disk shard %s is empty and unregistered (harmless)", s.Key())
			}
			continue
		}
		switch len(locs) {
		case 0:
			res.add(SevError, "disk shard %s with data [%s, %s] is NOT registered in meta — unqueryable",
				s.Key(), s.MinTime().Format(time.RFC3339), s.MaxTime().Format(time.RFC3339))
		case 1:
			l := locs[0]
			if l.db != s.DB || l.rp != s.RP {
				res.add(SevError, "disk shard %s registered under wrong location %s/%s", s.Key(), l.db, l.rp)
				break
			}
			if s.MinTime().Before(l.g.StartTime) || !s.MaxTime().Before(l.g.EndTime) {
				res.add(SevError, "disk shard %s data [%s, %s] not contained in group %d window [%s, %s)",
					s.Key(), s.MinTime().Format(time.RFC3339), s.MaxTime().Format(time.RFC3339),
					l.g.ID, l.g.StartTime.Format(time.RFC3339), l.g.EndTime.Format(time.RFC3339))
			}
		default:
			res.add(SevError, "disk shard %s registered %d times in meta", s.Key(), len(locs))
		}
	}

	// 不变式：计数器
	if d.MaxShardID < diskMax {
		res.add(SevError, "MaxShardID (%d) < max shard dir ID on disk (%d) — future shard allocation would REUSE existing dirs", d.MaxShardID, diskMax)
	}
	if d.MaxShardGroupID < maxGroupID {
		res.add(SevError, "MaxShardGroupID (%d) < max group ID in meta (%d)", d.MaxShardGroupID, maxGroupID)
	}

	return res
}
