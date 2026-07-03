// Package metaio 负责 meta.db 的读取与原子写出。绝不修改输入文件。
package metaio

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"

	"github.com/influxdata/influxdb/services/meta"
)

// LoadMeta 读取并反序列化 meta.db。
func LoadMeta(path string) (*meta.Data, error) {
	buf, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	d := &meta.Data{}
	if err := d.UnmarshalBinary(buf); err != nil {
		return nil, fmt.Errorf("unmarshal %s (corrupt or not a meta.db?): %w", path, err)
	}
	return d, nil
}

// WriteMetaAtomic 序列化 meta.Data 并原子写出到 outPath：
// 临时文件 → Sync → Rename（与 influxd snapshot() 行为一致），写后回读校验。
func WriteMetaAtomic(d *meta.Data, outPath string) error {
	buf, err := d.MarshalBinary()
	if err != nil {
		return fmt.Errorf("marshal meta: %w", err)
	}

	dir := filepath.Dir(outPath)
	tmp, err := os.CreateTemp(dir, filepath.Base(outPath)+".tmp")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // rename 成功后此调用为 no-op

	if _, err := tmp.Write(buf); err != nil {
		tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpName, outPath); err != nil {
		return fmt.Errorf("rename to %s: %w", outPath, err)
	}

	// 回读校验：能 unmarshal 且字节一致
	back, err := os.ReadFile(outPath)
	if err != nil {
		return fmt.Errorf("read-back %s: %w", outPath, err)
	}
	if !bytes.Equal(back, buf) {
		return fmt.Errorf("read-back mismatch on %s: written file differs from marshaled bytes", outPath)
	}
	check := &meta.Data{}
	if err := check.UnmarshalBinary(back); err != nil {
		return fmt.Errorf("read-back unmarshal %s: %w", outPath, err)
	}
	return nil
}

// SamePath 判断两个路径是否指向同一文件（patch 的 -out 必须 != -meta 的安全闸门）。
// 路径规范化比较 + 已存在文件的 os.SameFile 双重判断。
func SamePath(a, b string) bool {
	aa, err1 := filepath.Abs(a)
	bb, err2 := filepath.Abs(b)
	if err1 == nil && err2 == nil && filepath.Clean(aa) == filepath.Clean(bb) {
		return true
	}
	fa, err1 := os.Stat(a)
	fb, err2 := os.Stat(b)
	if err1 == nil && err2 == nil {
		return os.SameFile(fa, fb)
	}
	return false
}
