package verify_test

import (
	"testing"
	"time"

	"github.com/influxdata/influxdb/services/meta"

	"metamaker/internal/scan"
	"metamaker/internal/testfix"
	"metamaker/internal/verify"
)

var (
	sgd = 7 * 24 * time.Hour
	w0  = time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	now = time.Date(2026, 6, 11, 0, 0, 0, 0, time.UTC)
)

const hour = int64(time.Hour)

func goodMeta() *meta.Data {
	return &meta.Data{
		Term: 1, Index: 11, ClusterID: 1,
		MaxShardGroupID: 4, MaxShardID: 8,
		Databases: []meta.DatabaseInfo{{
			Name:                   "metric_db",
			DefaultRetentionPolicy: "k2y_raw",
			RetentionPolicies: []meta.RetentionPolicyInfo{{
				Name: "k2y_raw", ReplicaN: 1,
				Duration:           17520 * time.Hour,
				ShardGroupDuration: sgd,
				ShardGroups: []meta.ShardGroupInfo{{
					ID: 4, StartTime: w0, EndTime: w0.Add(sgd),
					Shards: []meta.ShardInfo{{ID: 8}},
				}},
			}},
		}},
	}
}

func disk(t *testing.T) *scan.Result {
	t.Helper()
	dataDir, walDir := t.TempDir(), t.TempDir()
	s8 := testfix.ShardDir(t, dataDir, "metric_db", "k2y_raw", 8)
	testfix.WriteTSM(t, s8, "000000001-000000001.tsm", w0.UnixNano()+1*hour, w0.UnixNano()+100*hour)
	res, err := scan.ScanDataDir(dataDir, walDir)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestVerifyGood(t *testing.T) {
	r := verify.Verify(goodMeta(), disk(t), "", now)
	if r.HasErrors() {
		t.Fatalf("expected pass, findings: %+v", r.Findings)
	}
}

func TestVerifyUnregisteredShard(t *testing.T) {
	d := goodMeta()
	d.Databases[0].RetentionPolicies[0].ShardGroups = nil // 删掉注册
	r := verify.Verify(d, disk(t), "", now)
	if !r.HasErrors() {
		t.Fatal("expected error for unregistered disk shard")
	}
}

func TestVerifyWrongWindow(t *testing.T) {
	d := goodMeta()
	g := &d.Databases[0].RetentionPolicies[0].ShardGroups[0]
	g.StartTime = w0.Add(sgd) // 窗口移走，数据不再被包含
	g.EndTime = w0.Add(2 * sgd)
	r := verify.Verify(d, disk(t), "", now)
	if !r.HasErrors() {
		t.Fatal("expected error for data outside group window")
	}
}

func TestVerifyMaxShardIDTooSmall(t *testing.T) {
	d := goodMeta()
	d.MaxShardID = 3 // < 磁盘最大 8
	r := verify.Verify(d, disk(t), "", now)
	if !r.HasErrors() {
		t.Fatal("expected error for MaxShardID < disk max")
	}
}

func TestVerifyRetentionWouldDelete(t *testing.T) {
	d := goodMeta()
	d.Databases[0].RetentionPolicies[0].Duration = 24 * time.Hour // 远小于数据年龄
	r := verify.Verify(d, disk(t), "", now)
	if !r.HasErrors() {
		t.Fatal("expected error: retention would delete the group immediately")
	}
}

func TestVerifyOverlap(t *testing.T) {
	d := goodMeta()
	rpi := &d.Databases[0].RetentionPolicies[0]
	rpi.ShardGroups = append(rpi.ShardGroups, meta.ShardGroupInfo{
		ID: 5, StartTime: w0.Add(time.Hour), EndTime: w0.Add(sgd + time.Hour),
		Shards: []meta.ShardInfo{{ID: 9}},
	})
	d.MaxShardGroupID, d.MaxShardID = 5, 9
	r := verify.Verify(d, disk(t), "", now)
	if !r.HasErrors() {
		t.Fatal("expected error for overlapping groups")
	}
}
