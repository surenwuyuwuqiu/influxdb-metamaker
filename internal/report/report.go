// Package report 人类可读 + JSON 双格式输出。
package report

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"text/tabwriter"
	"time"

	"metamaker/internal/plan"
	"metamaker/internal/scan"
	"metamaker/internal/verify"
)

const timeFmt = "2006-01-02T15:04:05Z"

// PrintShards 输出磁盘 shard 扫描表。
func PrintShards(w io.Writer, shards []scan.ShardOnDisk) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "DB\tRP\tSHARD\tTSM\tWAL\tDATA MIN (UTC)\tDATA MAX (UTC)\tWARN")
	for i := range shards {
		s := &shards[i]
		min, max := "-", "-"
		if !s.Empty() {
			min = s.MinTime().Format(timeFmt)
			max = s.MaxTime().Format(timeFmt)
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\t%s\t%s\t%d\n",
			s.DB, s.RP, s.ID, yn(s.HasTSM), yn(s.HasWAL), min, max, len(s.Warnings))
	}
	tw.Flush()
	for i := range shards {
		for _, warn := range shards[i].Warnings {
			fmt.Fprintf(w, "  warn %s: %s\n", shards[i].Key(), warn)
		}
	}
}

// PrintConflicts 输出对账分类结果。
func PrintConflicts(w io.Writer, conflicts []plan.Conflict) {
	counts := map[plan.ConflictClass]int{}
	for _, c := range conflicts {
		counts[c.Class]++
	}
	fmt.Fprintf(w, "\nReconciliation vs meta: C1(consistent)=%d  C2(MIXED/REUSED)=%d  C3(to register)=%d  C4(meta-only)=%d  C5(empty/skipped)=%d\n",
		counts[plan.C1Consistent], counts[plan.C2Mixed], counts[plan.C3Unregistered], counts[plan.C4MetaOnly], counts[plan.C5EmptyDir])
	for _, c := range conflicts {
		switch c.Class {
		case plan.C2Mixed:
			fmt.Fprintf(w, "  [C2!!] %s: %s\n", c.Shard.Key(), c.Detail)
		case plan.C3Unregistered:
			fmt.Fprintf(w, "  [C3]   %s: %s\n", c.Shard.Key(), c.Detail)
		case plan.C5EmptyDir:
			fmt.Fprintf(w, "  [C5]   %s: %s\n", c.Shard.Key(), c.Detail)
		case plan.C4MetaOnly:
			fmt.Fprintf(w, "  [C4]   %s/%s shard %d: %s\n", c.MetaDB, c.MetaRP, c.MetaShardID, c.Detail)
		}
	}
}

// PrintPatch 输出补丁动作清单。
func PrintPatch(w io.Writer, p *plan.Patch) {
	fmt.Fprintf(w, "\nPatch actions (%d shard(s) registered):\n", len(p.Added))
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "DB\tRP\tGROUP\tSHARD\tSTART (UTC)\tEND (UTC)\tMODE")
	for _, a := range p.Added {
		mode := "new group"
		if a.Appended {
			mode = "append to existing"
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%s\t%s\t%s\n",
			a.DB, a.RP, a.GroupID, a.ShardID, a.Start.UTC().Format(timeFmt), a.End.UTC().Format(timeFmt), mode)
	}
	tw.Flush()
	for _, warn := range p.Warnings {
		fmt.Fprintf(w, "  note: %s\n", warn)
	}
}

// PrintVerify 输出校验发现。
func PrintVerify(w io.Writer, r *verify.Result) {
	if len(r.Findings) == 0 {
		fmt.Fprintln(w, "verify: all invariants PASSED, no findings")
		return
	}
	for _, f := range r.Findings {
		fmt.Fprintf(w, "[%s] %s\n", f.Severity, f.Message)
	}
	if r.HasErrors() {
		fmt.Fprintln(w, "verify: FAILED (errors found)")
	} else {
		fmt.Fprintln(w, "verify: PASSED (warnings/info only)")
	}
}

// WriteJSON 把任意结构写为 JSON 文件。
func WriteJSON(path string, v interface{}) error {
	buf, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, buf, 0644)
}

// Now 统一的时间源（便于测试注入）。
func Now() time.Time { return time.Now().UTC() }

func yn(b bool) string {
	if b {
		return "Y"
	}
	return "-"
}
