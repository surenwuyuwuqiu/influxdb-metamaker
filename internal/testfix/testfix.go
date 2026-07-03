// Package testfix 用 influxdb v1.7.6 自带的 tsm1 writer 程序化生成测试 fixture
// （与真实 influxd 写出的文件格式一致 —— 同一套代码）。仅供测试使用。
package testfix

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/golang/snappy"
	"github.com/influxdata/influxdb/tsdb/engine/tsm1"
)

// WriteTSM 在 dir 下生成一个包含单 key、时间点为 times（unixnano，需升序）的 TSM 文件。
func WriteTSM(t *testing.T, dir, name string, times ...int64) string {
	t.Helper()
	path := filepath.Join(dir, name)
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create tsm %s: %v", path, err)
	}
	w, err := tsm1.NewTSMWriter(f)
	if err != nil {
		t.Fatalf("new tsm writer: %v", err)
	}
	values := make([]tsm1.Value, 0, len(times))
	for _, ts := range times {
		values = append(values, tsm1.NewValue(ts, 1.0))
	}
	if err := w.Write([]byte("cpu,host=a#!~#value"), values); err != nil {
		t.Fatalf("tsm write: %v", err)
	}
	if err := w.WriteIndex(); err != nil {
		t.Fatalf("tsm write index: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("tsm close: %v", err)
	}
	return path
}

// WriteWAL 在 dir 下生成一个含单条 WriteWALEntry 的 WAL segment。
func WriteWAL(t *testing.T, dir, name string, times ...int64) string {
	t.Helper()
	path := filepath.Join(dir, name)
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create wal %s: %v", path, err)
	}
	w := tsm1.NewWALSegmentWriter(f)
	values := make([]tsm1.Value, 0, len(times))
	for _, ts := range times {
		values = append(values, tsm1.NewValue(ts, 1.0))
	}
	entry := &tsm1.WriteWALEntry{Values: map[string][]tsm1.Value{"cpu,host=a#!~#value": values}}
	encoded, err := entry.Encode(nil)
	if err != nil {
		t.Fatalf("wal encode: %v", err)
	}
	if err := w.Write(tsm1.WriteWALEntryType, snappy.Encode(nil, encoded)); err != nil {
		t.Fatalf("wal write: %v", err)
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("wal flush: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("wal close: %v", err)
	}
	return path
}

// ShardDir 创建 data/<db>/<rp>/<id> 目录并返回路径。
func ShardDir(t *testing.T, dataDir, db, rp string, id uint64) string {
	t.Helper()
	p := filepath.Join(dataDir, db, rp, fmt.Sprintf("%d", id))
	if err := os.MkdirAll(p, 0755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	return p
}

// WALShardDir 创建 wal/<db>/<rp>/<id> 目录并返回路径。
func WALShardDir(t *testing.T, walDir, db, rp string, id uint64) string {
	t.Helper()
	p := filepath.Join(walDir, db, rp, fmt.Sprintf("%d", id))
	if err := os.MkdirAll(p, 0755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	return p
}
