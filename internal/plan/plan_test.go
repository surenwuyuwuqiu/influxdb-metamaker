package plan_test

import (
	"testing"
	"time"

	"github.com/influxdata/influxdb/services/meta"

	"metamaker/internal/plan"
	"metamaker/internal/scan"
	"metamaker/internal/testfix"
)

var (
	sgd = 7 * 24 * time.Hour
	// 2026-01-05T00:00:00Z 是 7d 窗口边界
	w0 = time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	w1 = w0.Add(sgd)
	w2 = w1.Add(sgd)
	w3 = w2.Add(sgd)
)

const hour = int64(time.Hour)

// pollutedMeta 模拟事故后的 meta：db/rp 已重建（CREATE DATABASE/RP），
// influxd 运行后新建了 shard 5（注册在 w3 窗口）。无任何旧 shard 注册。
func pollutedMeta() *meta.Data {
	return &meta.Data{
		Term: 1, Index: 10, ClusterID: 12345,
		MaxShardGroupID: 3,
		MaxShardID:      5,
		Databases: []meta.DatabaseInfo{{
			Name:                   "metric_db",
			DefaultRetentionPolicy: "k2y_raw",
			RetentionPolicies: []meta.RetentionPolicyInfo{{
				Name:               "k2y_raw",
				ReplicaN:           1,
				Duration:           17520 * time.Hour,
				ShardGroupDuration: sgd,
				ShardGroups: []meta.ShardGroupInfo{{
					ID: 3, StartTime: w3, EndTime: w3.Add(sgd),
					Shards: []meta.ShardInfo{{ID: 5}},
				}},
			}},
		}},
	}
}

// buildDisk 构造磁盘现场：
//
//	shard 5  : influxd 新建的 shard，数据落在 w3 窗口内 → C1
//	shard 8  : 旧 shard，数据在 w0 窗口，meta 无记录 → C3
//	shard 9  : 旧 shard（WAL-only），数据在 w1 窗口 → C3
//	shard 10 : 空目录 → C5
//	shard 99 : _internal 旧 shard → 不注册但参与 MaxShardID
func buildDisk(t *testing.T) (dataDir, walDir string, res *scan.Result) {
	t.Helper()
	dataDir, walDir = t.TempDir(), t.TempDir()

	s5 := testfix.ShardDir(t, dataDir, "metric_db", "k2y_raw", 5)
	testfix.WriteTSM(t, s5, "000000001-000000001.tsm", w3.UnixNano()+1*hour, w3.UnixNano()+5*hour)

	s8 := testfix.ShardDir(t, dataDir, "metric_db", "k2y_raw", 8)
	testfix.WriteTSM(t, s8, "000000001-000000001.tsm", w0.UnixNano()+1*hour, w0.UnixNano()+100*hour)

	testfix.ShardDir(t, dataDir, "metric_db", "k2y_raw", 9)
	w9 := testfix.WALShardDir(t, walDir, "metric_db", "k2y_raw", 9)
	testfix.WriteWAL(t, w9, "_00001.wal", w1.UnixNano()+2*hour, w1.UnixNano()+50*hour)

	testfix.ShardDir(t, dataDir, "metric_db", "k2y_raw", 10)

	si := testfix.ShardDir(t, dataDir, "_internal", "monitor", 99)
	testfix.WriteTSM(t, si, "000000001-000000001.tsm", w0.UnixNano())

	res, err := scan.ScanDataDir(dataDir, walDir)
	if err != nil {
		t.Fatal(err)
	}
	return dataDir, walDir, res
}

func classCount(cs []plan.Conflict) map[plan.ConflictClass]int {
	m := map[plan.ConflictClass]int{}
	for _, c := range cs {
		m[c.Class]++
	}
	return m
}

func TestClassify(t *testing.T) {
	_, _, res := buildDisk(t)
	cur := pollutedMeta()

	cs := plan.Classify(cur, res.Shards)
	got := classCount(cs)
	// C1: shard 5; C3: shard 8, 9; C5: shard 10(空) + _internal 99
	if got[plan.C1Consistent] != 1 || got[plan.C3Unregistered] != 2 || got[plan.C5EmptyDir] != 2 || got[plan.C2Mixed] != 0 {
		t.Fatalf("classify counts wrong: %v", got)
	}
}

func TestClassifyC2Reused(t *testing.T) {
	// shard 5 目录含 w3 窗口外的旧数据（w0）→ 目录被复用 → C2
	dataDir, walDir := t.TempDir(), t.TempDir()
	s5 := testfix.ShardDir(t, dataDir, "metric_db", "k2y_raw", 5)
	testfix.WriteTSM(t, s5, "000000001-000000001.tsm", w0.UnixNano()+1*hour) // 旧数据
	testfix.WriteTSM(t, s5, "000000002-000000001.tsm", w3.UnixNano()+1*hour) // 新数据
	res, err := scan.ScanDataDir(dataDir, walDir)
	if err != nil {
		t.Fatal(err)
	}

	cs := plan.Classify(pollutedMeta(), res.Shards)
	if got := classCount(cs); got[plan.C2Mixed] != 1 {
		t.Fatalf("expected 1 C2, got %v", got)
	}

	// C2 默认中止 patch
	if _, err := plan.BuildPatch(pollutedMeta(), res, plan.Options{}); err == nil {
		t.Fatal("BuildPatch must abort on C2 by default")
	}
	// --skip-conflicts 跳过后可继续
	p, err := plan.BuildPatch(pollutedMeta(), res, plan.Options{SkipConflicts: true})
	if err != nil {
		t.Fatalf("BuildPatch with SkipConflicts: %v", err)
	}
	if len(p.Added) != 0 {
		t.Fatalf("nothing should be added (only shard is C2), got %d", len(p.Added))
	}
}

func TestBuildPatch(t *testing.T) {
	_, _, res := buildDisk(t)
	cur := pollutedMeta()
	origIndex := cur.Index

	p, err := plan.BuildPatch(cur, res, plan.Options{DBFilter: "metric_db"})
	if err != nil {
		t.Fatal(err)
	}

	// 输入 meta 不被修改
	if len(cur.Databases[0].RetentionPolicies[0].ShardGroups) != 1 {
		t.Fatal("input meta was mutated")
	}

	nd := p.NewMeta
	rpi := nd.Database("metric_db").RetentionPolicy("k2y_raw")
	if len(rpi.ShardGroups) != 3 { // 原有 w3 组 + 注入 w0、w1 组
		t.Fatalf("expected 3 groups, got %d", len(rpi.ShardGroups))
	}
	// 排序 + 窗口检查
	for i, want := range []struct {
		start time.Time
		shard uint64
	}{{w0, 8}, {w1, 9}, {w3, 5}} {
		g := rpi.ShardGroups[i]
		if !g.StartTime.Equal(want.start) || g.EndTime.Sub(g.StartTime) != sgd {
			t.Errorf("group[%d]: window [%s, %s), want start %s width %s", i, g.StartTime, g.EndTime, want.start, sgd)
		}
		if len(g.Shards) != 1 || g.Shards[0].ID != want.shard {
			t.Errorf("group[%d]: shards %v, want [%d]", i, g.Shards, want.shard)
		}
	}
	// 计数器：磁盘最大 ID 是 99（_internal）
	if nd.MaxShardID != 99 {
		t.Errorf("MaxShardID: got %d, want 99", nd.MaxShardID)
	}
	if nd.MaxShardGroupID < 5 { // 原 3 + 新建 2 个组
		t.Errorf("MaxShardGroupID: got %d, want >= 5", nd.MaxShardGroupID)
	}
	if nd.Index != origIndex+1 {
		t.Errorf("Index: got %d, want %d", nd.Index, origIndex+1)
	}
}

func TestBuildPatchAppendsToExistingGroup(t *testing.T) {
	// 旧 shard 8 的窗口 w0 已有一个（influxd 后建的）组 → 追加而非新建
	_, _, res := buildDisk(t)
	cur := pollutedMeta()
	rpi := cur.Database("metric_db").RetentionPolicy("k2y_raw")
	cur.MaxShardGroupID = 4
	cur.MaxShardID = 6
	rpi.ShardGroups = append(rpi.ShardGroups, meta.ShardGroupInfo{
		ID: 4, StartTime: w0, EndTime: w0.Add(sgd), Shards: []meta.ShardInfo{{ID: 6}},
	})

	p, err := plan.BuildPatch(cur, res, plan.Options{DBFilter: "metric_db"})
	if err != nil {
		t.Fatal(err)
	}
	var appended bool
	for _, a := range p.Added {
		if a.ShardID == 8 && a.Appended && a.GroupID == 4 {
			appended = true
		}
	}
	if !appended {
		t.Fatalf("shard 8 should be appended to existing group 4, actions: %+v", p.Added)
	}
}

func TestBuildPatchSpanningShard(t *testing.T) {
	// shard 数据跨两个 7d 窗口 → 默认中止；--allow-spanning-groups 生成加宽组
	dataDir, walDir := t.TempDir(), t.TempDir()
	s8 := testfix.ShardDir(t, dataDir, "metric_db", "k2y_raw", 8)
	testfix.WriteTSM(t, s8, "000000001-000000001.tsm", w0.UnixNano()+1*hour, w1.UnixNano()+5*hour)
	res, err := scan.ScanDataDir(dataDir, walDir)
	if err != nil {
		t.Fatal(err)
	}
	cur := pollutedMeta()
	if _, err := plan.BuildPatch(cur, res, plan.Options{}); err == nil {
		t.Fatal("expected abort on spanning shard")
	}
	p, err := plan.BuildPatch(cur, res, plan.Options{AllowSpanning: true})
	if err != nil {
		t.Fatal(err)
	}
	rpi := p.NewMeta.Database("metric_db").RetentionPolicy("k2y_raw")
	g := rpi.ShardGroups[0]
	if !g.StartTime.Equal(w0) || !g.EndTime.Equal(w2) {
		t.Fatalf("widened group: [%s, %s), want [%s, %s)", g.StartTime, g.EndTime, w0, w2)
	}
}

func TestBuildPatchMissingRP(t *testing.T) {
	_, _, res := buildDisk(t)
	cur := pollutedMeta()
	cur.Databases[0].RetentionPolicies[0].Name = "other_rp"
	cur.Databases[0].DefaultRetentionPolicy = "other_rp"
	if _, err := plan.BuildPatch(cur, res, plan.Options{}); err == nil {
		t.Fatal("expected error when RP missing from meta")
	}
}
