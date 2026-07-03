package main

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/influxdata/influxdb/services/meta"

	"metamaker/internal/metaio"
	"metamaker/internal/testfix"
)

// TestE2E 复现事故场景跑完整 CLI 流程：
// 污染 meta（db/rp 重建 + 1 个新 shard）+ 磁盘旧 shard → inspect → patch → verify → 检查产物。
func TestE2E(t *testing.T) {
	sgd := 7 * 24 * time.Hour
	w0 := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	w3 := w0.Add(3 * sgd)
	hour := int64(time.Hour)

	dataDir, walDir, workDir := t.TempDir(), t.TempDir(), t.TempDir()

	// 磁盘：influxd 新建的 shard 5（w3 窗口）+ 旧 shard 8/9（w0、w0+7d 窗口，meta 无记录）
	s5 := testfix.ShardDir(t, dataDir, "metric_db", "k2y_raw", 5)
	testfix.WriteTSM(t, s5, "000000001-000000001.tsm", w3.UnixNano()+hour)
	s8 := testfix.ShardDir(t, dataDir, "metric_db", "k2y_raw", 8)
	testfix.WriteTSM(t, s8, "000000001-000000001.tsm", w0.UnixNano()+hour, w0.UnixNano()+100*hour)
	testfix.ShardDir(t, dataDir, "metric_db", "k2y_raw", 9)
	w9 := testfix.WALShardDir(t, walDir, "metric_db", "k2y_raw", 9)
	testfix.WriteWAL(t, w9, "_00001.wal", w0.Add(sgd).UnixNano()+2*hour)

	// 污染 meta
	polluted := &meta.Data{
		Term: 1, Index: 10, ClusterID: 1,
		MaxShardGroupID: 3, MaxShardID: 5,
		Databases: []meta.DatabaseInfo{{
			Name:                   "metric_db",
			DefaultRetentionPolicy: "k2y_raw",
			RetentionPolicies: []meta.RetentionPolicyInfo{{
				Name: "k2y_raw", ReplicaN: 1,
				Duration: 17520 * time.Hour, ShardGroupDuration: sgd,
				ShardGroups: []meta.ShardGroupInfo{{
					ID: 3, StartTime: w3, EndTime: w3.Add(sgd),
					Shards: []meta.ShardInfo{{ID: 5}},
				}},
			}},
		}},
	}
	metaPath := filepath.Join(workDir, "meta.db")
	if err := metaio.WriteMetaAtomic(polluted, metaPath); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(workDir, "meta.rebuilt.db")

	if err := cmdInspect([]string{"-data", dataDir, "-wal", walDir, "-meta", metaPath}); err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if err := cmdPatch([]string{"-data", dataDir, "-wal", walDir, "-meta", metaPath, "-out", outPath}); err != nil {
		t.Fatalf("patch: %v", err)
	}
	// 安全闸门：-out == -meta 必须拒绝
	if err := cmdPatch([]string{"-data", dataDir, "-wal", walDir, "-meta", metaPath, "-out", metaPath}); err == nil {
		t.Fatal("patch must refuse -out == -meta")
	}
	// -out 已存在且无 -force 必须拒绝
	if err := cmdPatch([]string{"-data", dataDir, "-wal", walDir, "-meta", metaPath, "-out", outPath}); err == nil {
		t.Fatal("patch must refuse existing -out without -force")
	}
	if err := cmdVerify([]string{"-meta", outPath, "-data", dataDir, "-wal", walDir}); err != nil {
		t.Fatalf("verify: %v", err)
	}

	// 产物断言
	got, err := metaio.LoadMeta(outPath)
	if err != nil {
		t.Fatal(err)
	}
	rpi := got.Database("metric_db").RetentionPolicy("k2y_raw")
	if len(rpi.ShardGroups) != 3 {
		t.Fatalf("expected 3 groups in rebuilt meta, got %d", len(rpi.ShardGroups))
	}
	// 输入 meta.db 未被修改
	orig, err := metaio.LoadMeta(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(orig.Database("metric_db").RetentionPolicy("k2y_raw").ShardGroups) != 1 {
		t.Fatal("input meta.db was modified!")
	}
}
