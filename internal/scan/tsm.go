package scan

import (
	"os"

	"github.com/influxdata/influxdb/tsdb/engine/tsm1"
)

// TSMTimeRange 读取单个 .tsm 文件 footer index 中的全文件时间范围（unixnano）。
// 复用 influxdb v1.7.6 的 tsm1.TSMReader，会应用同目录 tombstone（范围为有效数据范围）。
func TSMTimeRange(path string) (min, max int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	r, err := tsm1.NewTSMReader(f)
	if err != nil {
		f.Close()
		return 0, 0, err
	}
	defer r.Close() // 同时关闭底层 *os.File
	min, max = r.TimeRange()
	return min, max, nil
}
