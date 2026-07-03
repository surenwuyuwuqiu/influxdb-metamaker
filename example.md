# metamaker — InfluxDB OSS 1.x meta.db 重建工具

从完整的 `data/` + `wal/` 目录反向重建/修补 `meta.db` 中丢失的 shard group 注册，实现**零导入原地恢复**（替代 `influx_inspect export` → `influx -import` 的全量重灌）。

等价于 InfluxData 私有内部工具 **meta-maker**（官方在 [influxdata/influxdb#27280](https://github.com/influxdata/influxdb/issues/27280) 中确认其存在但 "strictly internal"，不开源）。本工具直接复用 `github.com/influxdata/influxdb@v1.7.6` 的 `services/meta` 与 `tsdb/engine/tsm1` 包，保证文件格式与 influxd 完全一致。

## 适用场景

InfluxDB OSS 1.x 单机版，**data 目录完整、meta.db 丢失/污染**：

- `SHOW DATABASES` / `SHOW SHARDS` 看不到旧库/旧时间片；
- 重建 db/RP 后 measurements 能列出，但带时间范围的历史查询查不到数据（查询路由依赖 meta 中的 shard group 注册，meta 是单向权威，influxd 不会把磁盘上的"孤儿 shard"反向注册回 meta）。

典型诱因：共享存储挂载滞后导致 influxd 写本地盘生成新 meta.db；误删 meta 目录；meta.db 损坏。

## 原理

InfluxDB 1.x 的 meta.db 是 `meta.Data` 结构的纯 protobuf 序列化（无文件头/校验和）。磁盘目录 `data/<db>/<rp>/<shardID>/` 中：

- shardID 目录名即 meta 中的 shard ID；
- 每个 `.tsm` 文件 footer index 中持久化了全文件 min/max 时间戳（无需扫描数据块）；
- 尚未落盘的数据在 `wal/<db>/<rp>/<shardID>/_N.wal`。

工具扫描全部 shard 取实际数据范围（TSM ∪ WAL），按 RP 的 ShardGroupDuration 把每个 shard 归入理论窗口 `[Truncate(min, SGD), +SGD)`，构造 `ShardGroupInfo` 注入 meta，并修正 `MaxShardID`/`MaxShardGroupID`（防止未来 influxd 分配的新 shard ID 复用磁盘已有目录——这正是二次事故的来源）。

## 构建

```bash
# 国内网络需要 GOPROXY
export GOPROXY=https://goproxy.cn,direct

go build -o metamaker ./cmd/metamaker                                   # 本机
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o metamaker-linux ./cmd/metamaker  # 部署到服务器

go test ./...   # 全部单测 + 端到端测试
```

> 注意：不要运行 `go mod tidy`——influxdb v1.7.6 是 pre-modules 项目，tidy 会去解析其**测试**依赖链（`flux/control` 等）而失败。`go.mod`/`go.sum` 已锁定全部实际构建依赖（关键钉死项：`flux v0.7.1`、`willf/bitset v1.1.10`），直接 build/test 即可；若 go 报 missing go.sum entry，用 `GOFLAGS=-mod=mod go build ./...` 让它自动补。

## 子命令

所有子命令**绝不写入 `-meta` 指向的文件**；`patch`/`build` 只写 `-out`。

```bash
# 1. 只读扫描 + 与现有 meta 对账（先看这个）
metamaker inspect -data /work/influxdb_data/influxdb/data/data \
                  -wal  /work/influxdb_data/influxdb/data/wal \
                  -meta /work/influxdb_data/influxdb/data/meta/meta.db \
                  -json inspect.json

# 2. 基于现有（污染）meta 注入缺失 shard group，写到新文件
metamaker patch   -data .../data -wal .../wal \
                  -meta .../meta/meta.db -out ./meta.rebuilt.db \
                  [-db metric_db] [-sgd 168h] [-skip-conflicts] [-allow-spanning-groups]

# 3. 校验产物（exit 0 = 全部不变式通过）
metamaker verify  -meta ./meta.rebuilt.db -data .../data -wal .../wal

# 4. 兜底：完全没有可用 meta 时从零生成
metamaker build   -data .../data -wal .../wal -out ./meta.new.db \
                  -db metric_db -rp k2y_raw -duration 17520h
```

### 对账分类（inspect / patch 输出）

| 类别 | 含义 | 处理 |
|---|---|---|
| C1 | shard 已注册且磁盘数据落在组窗口内（influxd 新建的正常 shard） | 保留不动 |
| **C2** | **shard 目录被复用**：meta 注册在近期窗口，但目录里还有旧窗口数据（新旧混合） | **patch 默认中止**，见下方 C2 SOP |
| C3 | 磁盘有数据、meta 无记录（恢复主体） | patch 注入 shard group |
| C4 | meta 有记录、磁盘无目录（注册了但没写过数据的空 shard） | 保留，无害 |
| C5 | 空目录 / `_internal` 旧 shard | 跳过（仍参与 MaxShardID 计算），建议归档 |

### C2 混合 shard 处置 SOP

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
