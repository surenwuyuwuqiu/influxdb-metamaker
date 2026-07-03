package scan

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/influxdata/influxdb/tsdb/engine/tsm1"
)

// WALShardTimeRange 扫描单个 shard 的 WAL 目录（wal/<db>/<rp>/<id>/_NNNNN.wal），
// 返回所有 WriteWALEntry 中数据点的时间范围。Delete 类条目只会收窄范围，保守起见忽略。
// 段尾损坏（常见于断电）记 Warning 并采用已成功读取的部分。
func WALShardTimeRange(walShardDir string) (min, max int64, ok bool, warnings []string) {
	entries, err := os.ReadDir(walShardDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, 0, false, nil
		}
		return 0, 0, false, []string{fmt.Sprintf("read wal dir %s: %v", walShardDir, err)}
	}

	var segs []string
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() && strings.HasPrefix(name, "_") && strings.HasSuffix(name, ".wal") {
			segs = append(segs, filepath.Join(walShardDir, name))
		}
	}
	sort.Strings(segs)

	for _, seg := range segs {
		smin, smax, sok, err := walSegmentTimeRange(seg)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("wal %s: %v (using partial data)", filepath.Base(seg), err))
		}
		if !sok {
			continue
		}
		if !ok {
			min, max, ok = smin, smax, true
			continue
		}
		if smin < min {
			min = smin
		}
		if smax > max {
			max = smax
		}
	}
	return min, max, ok, warnings
}

func walSegmentTimeRange(path string) (min, max int64, ok bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, false, err
	}
	r := tsm1.NewWALSegmentReader(f)
	defer r.Close()

	for r.Next() {
		entry, rerr := r.Read()
		if rerr != nil {
			// 段尾损坏：返回已读部分 + 错误信息
			return min, max, ok, rerr
		}
		we, isWrite := entry.(*tsm1.WriteWALEntry)
		if !isWrite {
			continue
		}
		for _, values := range we.Values {
			for _, v := range values {
				t := v.UnixNano()
				if !ok {
					min, max, ok = t, t, true
					continue
				}
				if t < min {
					min = t
				}
				if t > max {
					max = t
				}
			}
		}
	}
	return min, max, ok, nil
}
