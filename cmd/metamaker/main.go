// metamaker — InfluxDB OSS 1.x meta.db 重建工具。
//
// 从完整的 data/wal 目录反向重建/修补 meta.db 中丢失的 shard group 注册，
// 等价于 InfluxData 私有工具 meta-maker（见 influxdata/influxdb#27280）。
//
// 安全约定：任何子命令都不会写入 -meta 指向的文件；patch/build 只写 -out。
package main

import (
	"flag"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/influxdata/influxdb/services/meta"

	"metamaker/internal/infer"
	"metamaker/internal/metaio"
	"metamaker/internal/plan"
	"metamaker/internal/report"
	"metamaker/internal/scan"
	"metamaker/internal/verify"
)

const usage = `metamaker — rebuild InfluxDB 1.x meta.db shard registrations from data/wal dirs

Usage:
  metamaker inspect -data <dir> -wal <dir> [-meta meta.db] [-db <name>] [-json out.json]
      Read-only scan. Prints per-shard time ranges; with -meta also prints the
      reconciliation report (C1..C5).

  metamaker patch -data <dir> -wal <dir> -meta <current meta.db> -out <new file>
                  [-db <name>] [-sgd 168h] [-skip-conflicts] [-allow-spanning-groups] [-force]
      Inject missing shard groups into a COPY of the current meta.db and write it
      to -out. Refuses to overwrite -meta. Aborts on C2 conflicts by default.

  metamaker build -data <dir> -wal <dir> -out <new file>
                  -db <name> -rp <name> -duration <dur> [-sgd <dur>] [-force]
      Build a meta.db from scratch (when no usable old meta exists).

  metamaker verify -meta <meta.db> -data <dir> -wal <dir> [-db <name>] [-json out.json]
      Check all invariants between meta.db and disk. Exit 0 = pass, 1 = errors.

Run 'metamaker <command> -h' for command flags.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "inspect":
		err = cmdInspect(os.Args[2:])
	case "patch":
		err = cmdPatch(os.Args[2:])
	case "build":
		err = cmdBuild(os.Args[2:])
	case "verify":
		err = cmdVerify(os.Args[2:])
	case "-h", "--help", "help":
		fmt.Print(usage)
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func cmdInspect(args []string) error {
	fs := flag.NewFlagSet("inspect", flag.ExitOnError)
	dataDir := fs.String("data", "", "path to data dir (required)")
	walDir := fs.String("wal", "", "path to wal dir (required)")
	metaPath := fs.String("meta", "", "path to current meta.db (optional, enables reconciliation report)")
	dbFilter := fs.String("db", "", "only show shards of this database")
	jsonOut := fs.String("json", "", "also write full result as JSON to this file")
	fs.Parse(args)
	if *dataDir == "" || *walDir == "" {
		return fmt.Errorf("inspect: -data and -wal are required")
	}

	res, err := scan.ScanDataDir(*dataDir, *walDir)
	if err != nil {
		return err
	}
	for _, w := range res.Warnings {
		fmt.Printf("warn: %s\n", w)
	}
	report.PrintShards(os.Stdout, res.Filter(*dbFilter))
	fmt.Printf("\nmax shard dir ID on disk (all DBs incl. _internal): %d\n", res.MaxShardID())

	out := struct {
		Shards    []scan.ShardOnDisk `json:"shards"`
		MaxID     uint64             `json:"max_shard_id_on_disk"`
		Conflicts []plan.Conflict    `json:"conflicts,omitempty"`
	}{Shards: res.Filter(*dbFilter), MaxID: res.MaxShardID()}

	if *metaPath != "" {
		cur, err := metaio.LoadMeta(*metaPath)
		if err != nil {
			return err
		}
		conflicts := plan.Classify(cur, res.Shards)
		report.PrintConflicts(os.Stdout, conflicts)
		out.Conflicts = conflicts
		fmt.Printf("\nmeta counters: MaxShardID=%d MaxShardGroupID=%d Index=%d\n", cur.MaxShardID, cur.MaxShardGroupID, cur.Index)
		if cur.MaxShardID < res.MaxShardID() {
			fmt.Printf("!! meta MaxShardID (%d) < disk max (%d): future shard allocations would reuse existing dirs — patch will fix this\n",
				cur.MaxShardID, res.MaxShardID())
		}
	}

	if *jsonOut != "" {
		if err := report.WriteJSON(*jsonOut, out); err != nil {
			return err
		}
		fmt.Printf("\nJSON written to %s\n", *jsonOut)
	}
	return nil
}

func cmdPatch(args []string) error {
	fs := flag.NewFlagSet("patch", flag.ExitOnError)
	dataDir := fs.String("data", "", "path to data dir (required)")
	walDir := fs.String("wal", "", "path to wal dir (required)")
	metaPath := fs.String("meta", "", "path to CURRENT meta.db (read-only, required)")
	outPath := fs.String("out", "", "path to write the NEW meta.db (required, must differ from -meta)")
	dbFilter := fs.String("db", "", "only register shards of this database")
	sgdFlag := fs.Duration("sgd", 0, "override ShardGroupDuration (e.g. 168h); default: from RP in meta")
	skipConflicts := fs.Bool("skip-conflicts", false, "skip C2 (mixed/reused) shards instead of aborting")
	allowSpanning := fs.Bool("allow-spanning-groups", false, "create widened groups for shards spanning multiple windows")
	force := fs.Bool("force", false, "overwrite -out if it already exists")
	fs.Parse(args)
	if *dataDir == "" || *walDir == "" || *metaPath == "" || *outPath == "" {
		return fmt.Errorf("patch: -data, -wal, -meta and -out are all required")
	}
	if metaio.SamePath(*metaPath, *outPath) {
		return fmt.Errorf("patch: -out must NOT be the same file as -meta (this tool never modifies the input meta.db)")
	}
	if _, err := os.Stat(*outPath); err == nil && !*force {
		return fmt.Errorf("patch: %s already exists; pass -force to overwrite", *outPath)
	}
	warnIfInfluxdRunning()
	fmt.Println("REMINDER: stop influxd and back up the whole meta/ dir before deploying the patched file.")

	cur, err := metaio.LoadMeta(*metaPath)
	if err != nil {
		return err
	}
	res, err := scan.ScanDataDir(*dataDir, *walDir)
	if err != nil {
		return err
	}

	p, err := plan.BuildPatch(cur, res, plan.Options{
		DBFilter:      *dbFilter,
		SGDOverride:   *sgdFlag,
		SkipConflicts: *skipConflicts,
		AllowSpanning: *allowSpanning,
	})
	if p != nil && len(p.Conflicts) > 0 {
		report.PrintConflicts(os.Stdout, p.Conflicts)
	}
	if err != nil {
		return err
	}
	report.PrintPatch(os.Stdout, p)

	// 写出前先跑一遍 verify，把会"查不到数据"的产物拦在落盘之前
	v := verify.Verify(p.NewMeta, res, *dbFilter, time.Now().UTC())
	if v.HasErrors() {
		fmt.Println("\npre-write verification FAILED — refusing to write output:")
		report.PrintVerify(os.Stdout, v)
		return fmt.Errorf("patched meta failed verification")
	}

	if err := metaio.WriteMetaAtomic(p.NewMeta, *outPath); err != nil {
		return err
	}
	fmt.Printf("\nOK: new meta written to %s (MaxShardID=%d MaxShardGroupID=%d Index=%d)\n",
		*outPath, p.NewMeta.MaxShardID, p.NewMeta.MaxShardGroupID, p.NewMeta.Index)
	fmt.Println("Next: run 'metamaker verify' against it, then validate on an ISOLATED influxd before production.")
	return nil
}

func cmdBuild(args []string) error {
	fs := flag.NewFlagSet("build", flag.ExitOnError)
	dataDir := fs.String("data", "", "path to data dir (required)")
	walDir := fs.String("wal", "", "path to wal dir (required)")
	outPath := fs.String("out", "", "path to write the NEW meta.db (required)")
	dbName := fs.String("db", "", "database name (required)")
	rpName := fs.String("rp", "", "retention policy name (required)")
	duration := fs.Duration("duration", 0, "RP duration (e.g. 17520h); 0 = infinite")
	sgdFlag := fs.Duration("sgd", 0, "ShardGroupDuration; default derived from -duration")
	force := fs.Bool("force", false, "overwrite -out if it already exists")
	fs.Parse(args)
	if *dataDir == "" || *walDir == "" || *outPath == "" || *dbName == "" || *rpName == "" {
		return fmt.Errorf("build: -data, -wal, -out, -db and -rp are all required")
	}
	if _, err := os.Stat(*outPath); err == nil && !*force {
		return fmt.Errorf("build: %s already exists; pass -force to overwrite", *outPath)
	}
	warnIfInfluxdRunning()

	sgd := *sgdFlag
	if sgd <= 0 {
		sgd = infer.ExpectedSGD(*duration)
	}

	// 最小可用的空 meta：单机 OSS 下 Term/Index 从 1 开始即可被 influxd 加载
	cur := &meta.Data{Term: 1, Index: 1, ClusterID: uint64(time.Now().UnixNano())}
	cur.Databases = []meta.DatabaseInfo{{
		Name:                   *dbName,
		DefaultRetentionPolicy: *rpName,
		RetentionPolicies: []meta.RetentionPolicyInfo{{
			Name:               *rpName,
			ReplicaN:           1,
			Duration:           *duration,
			ShardGroupDuration: sgd,
		}},
	}}

	res, err := scan.ScanDataDir(*dataDir, *walDir)
	if err != nil {
		return err
	}
	p, err := plan.BuildPatch(cur, res, plan.Options{DBFilter: *dbName, SGDOverride: sgd})
	if p != nil && len(p.Conflicts) > 0 {
		report.PrintConflicts(os.Stdout, p.Conflicts)
	}
	if err != nil {
		return err
	}
	report.PrintPatch(os.Stdout, p)

	v := verify.Verify(p.NewMeta, res, *dbName, time.Now().UTC())
	if v.HasErrors() {
		fmt.Println("\npre-write verification FAILED — refusing to write output:")
		report.PrintVerify(os.Stdout, v)
		return fmt.Errorf("built meta failed verification")
	}
	if err := metaio.WriteMetaAtomic(p.NewMeta, *outPath); err != nil {
		return err
	}
	fmt.Printf("\nOK: new meta written to %s\n", *outPath)
	return nil
}

func cmdVerify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	metaPath := fs.String("meta", "", "path to meta.db to verify (required)")
	dataDir := fs.String("data", "", "path to data dir (required)")
	walDir := fs.String("wal", "", "path to wal dir (required)")
	dbFilter := fs.String("db", "", "only verify shards of this database")
	jsonOut := fs.String("json", "", "also write findings as JSON to this file")
	fs.Parse(args)
	if *metaPath == "" || *dataDir == "" || *walDir == "" {
		return fmt.Errorf("verify: -meta, -data and -wal are required")
	}

	d, err := metaio.LoadMeta(*metaPath)
	if err != nil {
		return err
	}
	res, err := scan.ScanDataDir(*dataDir, *walDir)
	if err != nil {
		return err
	}
	v := verify.Verify(d, res, *dbFilter, time.Now().UTC())
	report.PrintVerify(os.Stdout, v)
	if *jsonOut != "" {
		if err := report.WriteJSON(*jsonOut, v); err != nil {
			return err
		}
	}
	if v.HasErrors() {
		os.Exit(1)
	}
	return nil
}

// warnIfInfluxdRunning 探测本机 8086 端口；influxd 运行期间其内部 snapshot 可能随时覆盖 meta.db。
func warnIfInfluxdRunning() {
	conn, err := net.DialTimeout("tcp", "127.0.0.1:8086", 300*time.Millisecond)
	if err == nil {
		conn.Close()
		fmt.Println("WARNING: something is listening on 127.0.0.1:8086 — if influxd is running, STOP IT first; a live influxd can overwrite meta.db at any time.")
	}
}
