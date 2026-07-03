// Package scan 枚举 InfluxDB 1.x data/wal 目录，提取每个 shard 的实际数据时间范围。
// 只读，不会修改任何文件。
package scan

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// SeriesFileDirectory 与 tsdb/store.go 中常量一致：db 目录下与 RP 平级的系列文件目录，必须跳过。
const SeriesFileDirectory = "_series"

// TSMFileRange 单个 TSM 文件的时间范围（unixnano）。
type TSMFileRange struct {
	Path string `json:"path"`
	Min  int64  `json:"min"`
	Max  int64  `json:"max"`
}

// ShardOnDisk 磁盘上的一个 shard 目录及其实际数据范围。
type ShardOnDisk struct {
	DB   string `json:"db"`
	RP   string `json:"rp"`
	ID   uint64 `json:"id"`
	Path string `json:"path"`

	HasTSM bool `json:"has_tsm"`
	HasWAL bool `json:"has_wal"`

	// TSM ∪ WAL 合并后的实际数据范围（unixnano, UTC）。仅当 HasTSM||HasWAL 时有效。
	Min int64 `json:"min"`
	Max int64 `json:"max"`

	TSMFiles []TSMFileRange `json:"tsm_files,omitempty"`
	Warnings []string       `json:"warnings,omitempty"`
}

// Empty 表示该 shard 目录中没有任何可读数据。
func (s *ShardOnDisk) Empty() bool { return !s.HasTSM && !s.HasWAL }

func (s *ShardOnDisk) MinTime() time.Time { return time.Unix(0, s.Min).UTC() }
func (s *ShardOnDisk) MaxTime() time.Time { return time.Unix(0, s.Max).UTC() }

// Key 返回 db/rp/id 形式的唯一键。
func (s *ShardOnDisk) Key() string { return fmt.Sprintf("%s/%s/%d", s.DB, s.RP, s.ID) }

// Result 扫描结果。
type Result struct {
	Shards   []ShardOnDisk `json:"shards"`
	Warnings []string      `json:"warnings,omitempty"` // 全局告警（非法目录名等）
}

// MaxShardID 返回全部 db（含 _internal）中最大的 shard 目录 ID；无 shard 时返回 0。
func (r *Result) MaxShardID() uint64 {
	var max uint64
	for i := range r.Shards {
		if r.Shards[i].ID > max {
			max = r.Shards[i].ID
		}
	}
	return max
}

// ScanDataDir 遍历 data/<db>/<rp>/<shardID> 三层目录，合并 walDir 下镜像路径的 WAL 数据范围。
// dbFilter 非空时只保留该 db 的 shard（但所有 db 的 shard ID 仍参与扫描，用于 MaxShardID —— 由调用方
// 决定是否过滤；本函数总是返回全部 db 的 shard，由 Result 上的过滤辅助函数处理展示层过滤）。
func ScanDataDir(dataDir, walDir string) (*Result, error) {
	res := &Result{}

	dbs, err := os.ReadDir(dataDir)
	if err != nil {
		return nil, fmt.Errorf("read data dir %s: %w", dataDir, err)
	}
	for _, db := range dbs {
		if !db.IsDir() || db.Name() == SeriesFileDirectory {
			continue
		}
		dbPath := filepath.Join(dataDir, db.Name())
		rps, err := os.ReadDir(dbPath)
		if err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("read db dir %s: %v", dbPath, err))
			continue
		}
		for _, rp := range rps {
			if !rp.IsDir() || rp.Name() == SeriesFileDirectory {
				continue
			}
			rpPath := filepath.Join(dbPath, rp.Name())
			shards, err := os.ReadDir(rpPath)
			if err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("read rp dir %s: %v", rpPath, err))
				continue
			}
			for _, sh := range shards {
				if !sh.IsDir() {
					continue
				}
				id, err := strconv.ParseUint(sh.Name(), 10, 64)
				if err != nil {
					// 与 store.loadShards 行为一致：非数字目录不是 shard
					res.Warnings = append(res.Warnings, fmt.Sprintf("skip non-numeric dir %s", filepath.Join(rpPath, sh.Name())))
					continue
				}
				sd := scanShard(db.Name(), rp.Name(), id, filepath.Join(rpPath, sh.Name()),
					filepath.Join(walDir, db.Name(), rp.Name(), sh.Name()))
				res.Shards = append(res.Shards, sd)
			}
		}
	}

	sort.Slice(res.Shards, func(i, j int) bool {
		a, b := &res.Shards[i], &res.Shards[j]
		if a.DB != b.DB {
			return a.DB < b.DB
		}
		if a.RP != b.RP {
			return a.RP < b.RP
		}
		return a.ID < b.ID
	})
	return res, nil
}

func scanShard(db, rp string, id uint64, shardPath, walPath string) ShardOnDisk {
	sd := ShardOnDisk{DB: db, RP: rp, ID: id, Path: shardPath}

	entries, err := os.ReadDir(shardPath)
	if err != nil {
		sd.Warnings = append(sd.Warnings, fmt.Sprintf("read shard dir: %v", err))
		return sd
	}
	for _, e := range entries {
		if e.IsDir() {
			continue // index/ 等子目录
		}
		name := e.Name()
		switch {
		case strings.HasSuffix(name, ".tsm"):
			p := filepath.Join(shardPath, name)
			min, max, err := TSMTimeRange(p)
			if err != nil {
				sd.Warnings = append(sd.Warnings, fmt.Sprintf("tsm %s: %v", name, err))
				continue
			}
			sd.TSMFiles = append(sd.TSMFiles, TSMFileRange{Path: p, Min: min, Max: max})
			sd.mergeRange(min, max)
			sd.HasTSM = true
		case strings.HasSuffix(name, ".tsm.tmp"):
			// 未完成的 compaction 产物，influxd 启动时也会忽略
		case strings.HasSuffix(name, ".bad"):
			sd.Warnings = append(sd.Warnings, fmt.Sprintf("found bad file %s (skipped)", name))
		}
	}

	wmin, wmax, ok, warns := WALShardTimeRange(walPath)
	sd.Warnings = append(sd.Warnings, warns...)
	if ok {
		sd.mergeRange(wmin, wmax) // 必须先 merge 再置标志：mergeRange 用标志判断是否已初始化
		sd.HasWAL = true
	}
	return sd
}

func (s *ShardOnDisk) mergeRange(min, max int64) {
	if !s.HasTSM && !s.HasWAL {
		s.Min, s.Max = min, max
		return
	}
	if min < s.Min {
		s.Min = min
	}
	if max > s.Max {
		s.Max = max
	}
}

// Filter 返回仅包含指定 db（非空时）的 shard 视图；空 filter 返回全部。
func (r *Result) Filter(db string) []ShardOnDisk {
	if db == "" {
		return r.Shards
	}
	var out []ShardOnDisk
	for _, s := range r.Shards {
		if s.DB == db {
			out = append(out, s)
		}
	}
	return out
}
