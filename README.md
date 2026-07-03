# metamaker — InfluxDB 1.x meta.db reconstruction tool

metamaker reconstructs or repairs an InfluxDB 1.x `meta.db` by scanning an existing
`data/` and `wal/` directory tree and re-creating missing shard group registrations
without requiring a full export/import. It reuses InfluxDB v1.7.6 internals for
binary compatibility with `influxd`.

This repository contains:
- `cmd/metamaker` — the CLI (inspect / patch / verify / build)
- `internal/scan` — read-only disk scan (TSM footer + WAL)
- `internal/plan` / `internal/infer` — reconcile and construct shard groups
- `internal/metaio` — safe meta.db read/write (atomic write + fsync + verify)

Why use metamaker
- Zero-import recovery: restore queryable history in-place without exporting TBs
- Safe-by-default: `patch` writes to `-out` only and `verify` blocks unsafe output
- Compatible: reuses InfluxDB v1.7.6 internals so file formats match exactly

Quick links
- Full operations manual (English): [OPERATIONS_EN.md](OPERATIONS_EN.md)
- 操作手册（中文）：[OPERATIONS_CN.md](OPERATIONS_CN.md)
- 个人记录：`do.md` (保留为作者个人工作记录)

Build
```bash
# Set GOPROXY if needed
export GOPROXY=https://goproxy.cn,direct

# Build for local Linux use / produce portable binary
go build -o metamaker ./cmd/metamaker
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o metamaker-linux ./cmd/metamaker

# Note: do NOT run `go mod tidy` for this repo when using influxdb v1.7.6
# (it pulls in pre-module test deps). Use the provided go.mod / go.sum.
```

High-level workflow (recommended)
1. `inspect` — read-only scan and reconcile report (classifies shards C1~C5)
2. `patch` — construct new meta and write to `-out` (never overwrites the input meta)
3. `verify` — independent invariants check (overlaps, retention, uniqueness)
4. Deploy `-out` file as `meta.db` on a stopped `influxd` and restart the service

When to use `build` instead of `patch`
- `patch` is the preferred, safest path: it preserves users/CQs/subscriptions and
    injects only missing shard group registrations.
- `build` creates a fresh meta from disk-only inference and does NOT include
    users/CQs/subscriptions: use it only if no usable meta exists and you can
    re-create those elements manually.

Subcommands
```bash
# Inspect (read-only)
./metamaker inspect -data /path/to/data -wal /path/to/wal -meta /path/to/meta.db -json inspect.json

# Patch (produces a new meta file at -out) — patch performs an internal verify
./metamaker patch -data /path/to/data -wal /path/to/wal -meta /path/to/meta.db -out meta.rebuilt.db -db <db>

# Verify (standalone)
./metamaker verify -meta meta.rebuilt.db -data /path/to/data -wal /path/to/wal

# Build (last resort)
./metamaker build -data /path/to/data -wal /path/to/wal -out meta.new.db -db <db> -rp <rp> -duration <duration>
```

Security & operational notes
- `patch` will refuse to write output if it detects:
    - shard directories that contain mixed (old + new) data (C2)
    - groups that would be immediately deleted by retention (EndTime + Duration in the past)
    - overlapping shard groups that break invariants
- Always stop `influxd` before replacing `meta.db` and keep a backup copy.
- Prefer running `inspect` first and review C2/C3/C5 flags before patching.

For the full, step-by-step recovery playbook, operational checklist, and
appendices (C2 handling, retention edge cases, quarantine/export/import flow),
see the operations manual: [OPERATIONS_EN.md](OPERATIONS_EN.md).

C2 = 污染后 influxd 把新数据写进了旧 shard 目录（shard ID 被重新分配）。纯改 meta 无法修复——一个 shard 只能属于一个时间窗口。处理：

1. `influx_inspect export -database <db> -retention <rp> -datadir .../data -waldir .../wal -out shard_<id>.lp`，用 `-start/-end` 把该 shard 的新、旧数据分别导出；
2. 旧数据部分：另存；该目录此后视为"新窗口 shard"（C1）；
3. `metamaker patch -skip-conflicts` 处理其余 shard；
4. influxd 恢复后通过 `/write` 或 `influx -import` 回灌旧数据（会自动落入正确的旧窗口 shard——patch 已注册了那些窗口）。

## 生产恢复 SOP（先在隔离环境验证，再动生产）

```bash
# ===== 0. 准备 =====
systemctl stop influxdb                     # 必须先停服！运行中的 influxd 会随时覆盖 meta.db
cp -a /path/to/meta /backup/meta.bak.$(date +%Y%m%d%H%M)
ls /path/to/data/<db>/<rp>/ > /backup/shard_dirs.txt   # 记录磁盘 shard 清单

# ===== 1. 隔离环境验证（另一台机器或容器，用 data/wal 的副本）=====
metamaker inspect -data <data> -wal <wal> -meta <meta.db>   # 审阅报告，确认 C2 为空或已处置
metamaker patch   -data <data> -wal <wal> -meta <meta.db> -out meta.rebuilt.db
metamaker verify  -meta meta.rebuilt.db -data <data> -wal <wal>

# 把 meta.rebuilt.db 放入隔离实例的 meta/ 目录（重命名为 meta.db，注意 chown influxdb:influxdb）
# 启动 influxd，检查：
#   - 日志无 "error opening shard"
#   - SHOW SHARDS 与 /backup/shard_dirs.txt 逐一对上（条数、ID、起止时间）
#   - SHOW RETENTION POLICIES ON <db> 正确
#   - 抽样查询：每月窗口 SELECT count(*) ... WHERE time >= ... AND time < ...
#                最早/最晚点 SELECT * ... ORDER BY time ASC/DESC LIMIT 1
#   - 与 influx_inspect export 抽样窗口的行数/首尾时间比对

# ===== 2. 生产执行 =====
# 停服（已停）→ 替换 meta.db → chown → 启动 → 复跑上面的检查 → 恢复写入流量
# 观察新写入是否正常创建 shard（新 shard ID 应大于磁盘所有旧目录 ID）
```

注意事项：

- meta.db 恢复是**全量替换**，会覆盖 users/CQ/subscriptions 等其它元数据——本工具的 patch 模式以现有 meta 为基底，这些信息会保留；build 模式则不含它们，需事后重建用户。
- 同时建议 `systemctl disable influxdb` 或为 systemd unit 添加共享存储挂载依赖（`RequiresMountsFor=/work/influxdb_data`），根治"挂载滞后写本地盘"的事故根因。
- 跑 patch 前确认 influxd 已干净关闭（WAL 已读入扫描，但 .tsm.tmp 等中间产物会被忽略）。

## 实现说明

| 包 | 职责 |
|---|---|
| `internal/scan` | 枚举 `data/<db>/<rp>/<id>`（跳过 `_series`/非数字目录/`.tsm.tmp`），TSM footer + WAL 取每 shard 实际时间范围 |
| `internal/infer` | ShardGroupDuration 推断（RP duration 规则 + 单窗口校验 + 窗口间距交叉验证） |
| `internal/plan` | 对账分类 C1~C5 + 补丁构造（注入 shard group、修正计数器、组重叠检查） |
| `internal/metaio` | meta.db 读取 / 原子写出（tmp + fsync + rename + 回读校验，与 influxd snapshot() 行为一致） |
| `internal/verify` | 不变式校验（注册唯一性、数据范围 ⊆ 窗口、无重叠、计数器、retention 不会误删） |
| `internal/testfix` | 用 influxdb 自带 tsm1 writer 生成测试 fixture（与真实 influxd 同一套写文件代码） |

patch 在写出前会自动跑一遍 verify，校验不过拒绝落盘。

## 参考

- [influxdata/influxdb#27280](https://github.com/influxdata/influxdb/issues/27280) — 官方确认 meta-maker 私有工具存在
- [influxdata/influxdb#9413](https://github.com/influxdata/influxdb/issues/9413) — 手工拷 meta.db 失败先例（shard 注册与磁盘不符 → 数据在但查不到）
- [influxdata/influxdb#8688](https://github.com/influxdata/influxdb/issues/8688) — export/import 兜底路径
- v1.7.6 源码：`services/meta/data.go`（CreateShardGroup / Truncate 语义）、`services/meta/client.go`（snapshot 写入）、`tsdb/store.go`（loadShards 扫描规则）、`tsdb/engine/tsm1/{reader,wal}.go`
