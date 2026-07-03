// Package infer 推断与校验 ShardGroupDuration（SGD）。
package infer

import (
	"fmt"
	"sort"
	"time"

	"metamaker/internal/scan"
)

// Candidates influxd 1.x 默认规则下可能出现的 SGD 取值。
var Candidates = []time.Duration{7 * 24 * time.Hour, 24 * time.Hour, time.Hour}

// ExpectedSGD 复刻 v1.7.6 services/meta/data.go shardGroupDuration() 的默认规则。
func ExpectedSGD(rpDuration time.Duration) time.Duration {
	if rpDuration >= 180*24*time.Hour || rpDuration == 0 {
		return 7 * 24 * time.Hour
	} else if rpDuration >= 2*24*time.Hour {
		return 24 * time.Hour
	}
	return time.Hour
}

// Violation 一个不满足"整个 shard 落在单一 SGD 窗口内"的 shard。
type Violation struct {
	Shard       scan.ShardOnDisk
	WindowStart time.Time // Truncate(min, sgd)
	WindowEnd   time.Time // WindowStart + sgd
}

func (v Violation) String() string {
	return fmt.Sprintf("shard %s data [%s, %s] spans beyond window [%s, %s)",
		v.Shard.Key(),
		v.Shard.MinTime().Format(time.RFC3339), v.Shard.MaxTime().Format(time.RFC3339),
		v.WindowStart.Format(time.RFC3339), v.WindowEnd.Format(time.RFC3339))
}

// Validate 校验给定 SGD 下每个非空 shard 是否落在单一理论窗口 [Truncate(min,sgd), +sgd) 内。
func Validate(sgd time.Duration, shards []scan.ShardOnDisk) (violations []Violation) {
	for _, s := range shards {
		if s.Empty() {
			continue
		}
		start := s.MinTime().Truncate(sgd)
		end := start.Add(sgd)
		// 区间语义 [start, end)：max 必须严格小于 end
		if !s.MaxTime().Before(end) {
			violations = append(violations, Violation{Shard: s, WindowStart: start, WindowEnd: end})
		}
	}
	return violations
}

// InferResult SGD 推断结果。
type InferResult struct {
	SGD        time.Duration
	Source     string // "rule" / "candidate-scan" / "flag"
	Violations []Violation
	Notes      []string
}

// Infer 综合推断 SGD：
//  1. 先用 RP duration 的默认规则（rpDuration 为 0 表示未知，规则给 7d）；
//  2. 校验所有 shard 是否单窗口；通过即采纳；
//  3. 不通过则按 Candidates 逐个试，取第一个全通过的；
//  4. 全部失败返回规则值 + 违例清单，由调用方决定中止或加宽。
//
// 另外用 distinct 窗口起点的最小间距交叉验证（仅产生 Note，不否决）。
func Infer(rpDuration time.Duration, shards []scan.ShardOnDisk) InferResult {
	ruleSGD := ExpectedSGD(rpDuration)
	if v := Validate(ruleSGD, shards); len(v) == 0 {
		res := InferResult{SGD: ruleSGD, Source: "rule"}
		res.Notes = crossCheckSpacing(ruleSGD, shards)
		return res
	}
	for _, c := range Candidates {
		if c == ruleSGD {
			continue
		}
		if v := Validate(c, shards); len(v) == 0 {
			res := InferResult{SGD: c, Source: "candidate-scan"}
			res.Notes = append(res.Notes, fmt.Sprintf(
				"rule-based SGD %s failed validation, %s passed instead — RP duration may differ from expected", ruleSGD, c))
			res.Notes = append(res.Notes, crossCheckSpacing(c, shards)...)
			return res
		}
	}
	return InferResult{SGD: ruleSGD, Source: "rule", Violations: Validate(ruleSGD, shards)}
}

// crossCheckSpacing 检查 distinct 窗口起点之间的最小间距是否 ≈ SGD 的整数倍（理论上必然），
// 以及最小非零间距是否远大于 SGD（可能暗示真实 SGD 更大，仅提示）。
func crossCheckSpacing(sgd time.Duration, shards []scan.ShardOnDisk) []string {
	startSet := map[int64]struct{}{}
	for _, s := range shards {
		if s.Empty() {
			continue
		}
		startSet[s.MinTime().Truncate(sgd).UnixNano()] = struct{}{}
	}
	if len(startSet) < 2 {
		return nil
	}
	starts := make([]int64, 0, len(startSet))
	for k := range startSet {
		starts = append(starts, k)
	}
	sort.Slice(starts, func(i, j int) bool { return starts[i] < starts[j] })
	minGap := time.Duration(starts[1] - starts[0])
	for i := 2; i < len(starts); i++ {
		g := time.Duration(starts[i] - starts[i-1])
		if g < minGap {
			minGap = g
		}
	}
	var notes []string
	if minGap > sgd {
		notes = append(notes, fmt.Sprintf(
			"min spacing between shard windows is %s (> SGD %s); actual SGD might be larger — review before patch", minGap, sgd))
	}
	return notes
}
