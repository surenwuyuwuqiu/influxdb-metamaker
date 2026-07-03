package metaio_test

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/influxdata/influxdb/services/meta"

	"metamaker/internal/metaio"
)

func sample() *meta.Data {
	w0 := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	return &meta.Data{
		Term: 1, Index: 42, ClusterID: 999,
		MaxShardGroupID: 7, MaxShardID: 21,
		Databases: []meta.DatabaseInfo{{
			Name:                   "metric_db",
			DefaultRetentionPolicy: "k2y_raw",
			RetentionPolicies: []meta.RetentionPolicyInfo{{
				Name: "k2y_raw", ReplicaN: 1,
				Duration:           17520 * time.Hour,
				ShardGroupDuration: 168 * time.Hour,
				ShardGroups: []meta.ShardGroupInfo{{
					ID: 7, StartTime: w0, EndTime: w0.Add(168 * time.Hour),
					Shards: []meta.ShardInfo{{ID: 21}},
				}},
			}},
		}},
	}
}

func TestWriteLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "meta.db")

	orig := sample()
	if err := metaio.WriteMetaAtomic(orig, path); err != nil {
		t.Fatal(err)
	}
	back, err := metaio.LoadMeta(path)
	if err != nil {
		t.Fatal(err)
	}

	// 语义等价：marshal 两者比较（protobuf 序列化是确定性的）
	a, _ := orig.MarshalBinary()
	b, _ := back.MarshalBinary()
	if !reflect.DeepEqual(a, b) {
		t.Fatal("round-trip mismatch")
	}
	rpi := back.Database("metric_db").RetentionPolicy("k2y_raw")
	if rpi == nil || len(rpi.ShardGroups) != 1 || rpi.ShardGroups[0].Shards[0].ID != 21 {
		t.Fatal("round-trip lost shard registration")
	}
	if back.MaxShardID != 21 || back.MaxShardGroupID != 7 || back.Index != 42 {
		t.Fatalf("round-trip lost counters: %+v", back)
	}
}

func TestLoadMetaCorrupt(t *testing.T) {
	// protobuf 对很多随机字节会"成功"解出空结构，这里用确定无效的 wire 数据
	dir := t.TempDir()
	path := filepath.Join(dir, "meta.db")
	if err := writeFile(path, []byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF}); err != nil {
		t.Fatal(err)
	}
	if _, err := metaio.LoadMeta(path); err == nil {
		t.Fatal("expected error on corrupt meta.db")
	}
}

func TestSamePath(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "meta.db")
	if err := writeFile(p, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if !metaio.SamePath(p, p) {
		t.Fatal("identical path not detected")
	}
	if !metaio.SamePath(p, filepath.Join(dir, ".", "meta.db")) {
		t.Fatal("cleaned path not detected")
	}
	if metaio.SamePath(p, filepath.Join(dir, "other.db")) {
		t.Fatal("different paths reported same")
	}
}

func writeFile(path string, b []byte) error {
	return os.WriteFile(path, b, 0644)
}
