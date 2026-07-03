package scan_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"metamaker/internal/scan"
	"metamaker/internal/testfix"
)

// 时间基准：2026-01-05T00:00:00Z 恰好是 7d 窗口边界（unix epoch 对齐）
var base = time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC).UnixNano()

const hour = int64(time.Hour)

func TestScanDataDir(t *testing.T) {
	dataDir := t.TempDir()
	walDir := t.TempDir()

	// shard 8: 两个 TSM 文件 + WAL（WAL 把 max 推后）
	s8 := testfix.ShardDir(t, dataDir, "metric_db", "k2y_raw", 8)
	testfix.WriteTSM(t, s8, "000000001-000000001.tsm", base+1*hour, base+10*hour)
	testfix.WriteTSM(t, s8, "000000002-000000001.tsm", base+5*hour, base+20*hour)
	w8 := testfix.WALShardDir(t, walDir, "metric_db", "k2y_raw", 8)
	testfix.WriteWAL(t, w8, "_00001.wal", base+30*hour)

	// shard 9: 仅 WAL（数据还没 snapshot 成 TSM）
	testfix.ShardDir(t, dataDir, "metric_db", "k2y_raw", 9)
	w9 := testfix.WALShardDir(t, walDir, "metric_db", "k2y_raw", 9)
	testfix.WriteWAL(t, w9, "_00001.wal", base+170*hour, base+175*hour)

	// shard 10: 空目录
	testfix.ShardDir(t, dataDir, "metric_db", "k2y_raw", 10)

	// shard 11: 含 .tsm.tmp（应被忽略）+ 正常 TSM
	s11 := testfix.ShardDir(t, dataDir, "metric_db", "k2y_raw", 11)
	testfix.WriteTSM(t, s11, "000000001-000000001.tsm", base+340*hour)
	if err := os.WriteFile(filepath.Join(s11, "000000002-000000001.tsm.tmp"), []byte("junk"), 0644); err != nil {
		t.Fatal(err)
	}

	// _series 目录（必须跳过）、非数字目录
	if err := os.MkdirAll(filepath.Join(dataDir, "metric_db", "_series"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "metric_db", "k2y_raw", "notanumber"), 0755); err != nil {
		t.Fatal(err)
	}

	// _internal 高 ID shard（参与 MaxShardID）
	si := testfix.ShardDir(t, dataDir, "_internal", "monitor", 99)
	testfix.WriteTSM(t, si, "000000001-000000001.tsm", base)

	res, err := scan.ScanDataDir(dataDir, walDir)
	if err != nil {
		t.Fatal(err)
	}

	byKey := map[string]scan.ShardOnDisk{}
	for _, s := range res.Shards {
		byKey[s.Key()] = s
	}

	s := byKey["metric_db/k2y_raw/8"]
	if !s.HasTSM || !s.HasWAL {
		t.Errorf("shard 8: expected TSM+WAL, got tsm=%v wal=%v", s.HasTSM, s.HasWAL)
	}
	if s.Min != base+1*hour || s.Max != base+30*hour {
		t.Errorf("shard 8 range: got [%d, %d], want [%d, %d]", s.Min, s.Max, base+1*hour, base+30*hour)
	}
	if len(s.TSMFiles) != 2 {
		t.Errorf("shard 8: expected 2 tsm files, got %d", len(s.TSMFiles))
	}

	s = byKey["metric_db/k2y_raw/9"]
	if s.HasTSM || !s.HasWAL {
		t.Errorf("shard 9: expected WAL-only, got tsm=%v wal=%v", s.HasTSM, s.HasWAL)
	}
	if s.Min != base+170*hour || s.Max != base+175*hour {
		t.Errorf("shard 9 range: got [%d, %d]", s.Min, s.Max)
	}

	s = byKey["metric_db/k2y_raw/10"]
	if !s.Empty() {
		t.Errorf("shard 10: expected empty")
	}

	s = byKey["metric_db/k2y_raw/11"]
	if !s.HasTSM || len(s.TSMFiles) != 1 {
		t.Errorf("shard 11: .tsm.tmp must be ignored, got %d tsm files", len(s.TSMFiles))
	}

	if _, ok := byKey["metric_db/_series/0"]; ok {
		t.Errorf("_series must be skipped")
	}
	if got := res.MaxShardID(); got != 99 {
		t.Errorf("MaxShardID: got %d, want 99 (must include _internal)", got)
	}
	if got := len(res.Filter("metric_db")); got != 4 {
		t.Errorf("Filter(metric_db): got %d shards, want 4", got)
	}
}
