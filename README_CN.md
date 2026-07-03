<div align="center">
  <h1>metamaker</h1>
  <p>直接从磁盘反向重建 / 修补 InfluxDB 1.x 的 <code>meta.db</code><br>零导入、原地恢复 shard group 注册，无需 export/import 全量重灌</p>
</div>

<div align="center">

<a href="README.md">English</a> &nbsp;|&nbsp; 简体中文

<br>

<a href="https://github.com/surenwuyuwuqiu/influxdb-metamaker/releases/latest"><img src="https://img.shields.io/github/v/release/surenwuyuwuqiu/influxdb-metamaker" alt="GitHub release" /></a>
<a href="https://github.com/surenwuyuwuqiu/influxdb-metamaker"><img src="https://img.shields.io/badge/platform-Linux%20%7C%20macOS%20%7C%20Windows-blue" alt="Platform" /></a>
<a href="https://github.com/surenwuyuwuqiu/influxdb-metamaker"><img src="https://img.shields.io/badge/go-1.25%2B-00ADD8" alt="Go version" /></a>
<a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-green" alt="License" /></a>
<a href="https://github.com/surenwuyuwuqiu/influxdb-metamaker"><img src="https://img.shields.io/github/stars/surenwuyuwuqiu/influxdb-metamaker?style=social" alt="GitHub stars" /></a>

</div>

## 目录

- [为什么用 metamaker](#为什么用-metamaker)
- [适用场景](#适用场景)
- [原理](#原理)
- [下载安装](#下载安装)
- [从源码构建](#从源码构建)
- [子命令](#子命令)
- [对账分类](#对账分类)
- [生产恢复 SOP](#生产恢复-sop)
- [C2 混合 shard 处置](#c2-混合-shard-处置)
- [实现说明](#实现说明)
- [参考](#参考)
- [反馈与贡献](#反馈与贡献)
- [开源协议](#开源协议)

## 为什么用 metamaker

metamaker 可以在 `data/` 与 `wal/` 目录完整的前提下，反向重建或修补 InfluxDB 1.x 的 `meta.db` 中缺失的 shard group 注册，从而实现「零导入原地恢复」，替代耗时的 `export` → `import` 全量重灌流程。它直接复用 InfluxDB v1.7.6 内部包（`services/meta`、`tsdb/engine/tsm1`），保证产物文件与 `influxd` 位级兼容。

本工具在功能上等价于 InfluxData 官方私有内部工具 **meta-maker**——官方在 [influxdata/influxdb#27280](https://github.com/influxdata/influxdb/issues/27280) 中确认了它的存在，但从未开源。

- **零导入恢复** —— 直接原地恢复查询可见性，无需导出 TB 级历史数据
- **安全优先** —— `patch` 只写 `-out`，绝不触碰输入的 `-meta`；落盘前 `verify` 会拦截不安全的产物
- **格式兼容** —— 复用 InfluxDB v1.7.6 官方包，保证文件格式与 `influxd` 完全一致

## 适用场景

InfluxDB OSS 1.x 单机版，**`data/` 目录完整，但 `meta.db` 丢失或损坏**：

- `SHOW DATABASES` / `SHOW SHARDS` 看不到旧库或旧时间片
- 手动重建 db/RP 后，measurements 能正常列出，但带时间范围的历史查询查不到数据（查询路由依赖 meta 中的 shard group 注册；meta 是单向权威，`influxd` 不会把磁盘上的"孤儿 shard"自动反向注册回 meta）

典型诱因：共享存储挂载滞后导致 `influxd` 转而在本地盘写出一份全新的 `meta.db`；误删 `meta` 目录；`meta.db` 文件损坏。

## 原理

InfluxDB 1.x 的 `meta.db` 是 `meta.Data` 结构的纯 protobuf 序列化（无文件头、无校验和）。磁盘目录 `data/<db>/<rp>/<shardID>/` 中：

- 目录名本身就是 meta 中记录的 shard ID
- 每个 `.tsm` 文件的 footer index 里持久化了整个文件的 min/max 时间戳（无需扫描数据块即可取到）
- 尚未落盘的数据保存在 `wal/<db>/<rp>/<shardID>/_N.wal`

metamaker 扫描全部 shard 取其实际数据范围（TSM ∪ WAL），按 retention policy 的 ShardGroupDuration 把每个 shard 归入理论窗口 `[Truncate(min, ShardGroupDuration), +ShardGroupDuration)`，据此构造 `ShardGroupInfo` 并注入 meta；同时修正 `MaxShardID` / `MaxShardGroupID`，防止未来 `influxd` 分配的新 shard ID 复用磁盘上已有的目录——这正是二次事故（且更难排查）的根源。

## 下载安装

预编译二进制发布在 [GitHub Releases](https://github.com/surenwuyuwuqiu/influxdb-metamaker/releases)。

- **Linux (amd64)**：`metamaker-linux-amd64` —— 静态编译（`CGO_ENABLED=0`），无运行时依赖

其他平台目前没有预编译产物，请从源码构建——这是一个无外部依赖的小型 Go 二进制，构建很快（见下文）。

## 从源码构建

需要 [Go](https://go.dev/dl/) 1.25+。

```bash
git clone https://github.com/surenwuyuwuqiu/influxdb-metamaker.git
cd influxdb-metamaker

# 国内网络需要设置 GOPROXY
export GOPROXY=https://goproxy.cn,direct

go build -o metamaker ./cmd/metamaker                                              # 本机使用
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o metamaker-linux ./cmd/metamaker  # 便携式 Linux 二进制

go test ./...   # 全部单测 + 端到端测试
```

> 注意：不要在本仓库运行 `go mod tidy`——`influxdb v1.7.6` 是 pre-modules 项目，`tidy` 会尝试解析它**测试代码**的依赖链（`flux/control` 等）并因此失败。`go.mod` / `go.sum` 已经钉死了构建和测试实际需要的全部依赖，直接 build/test 即可；如果 Go 报 `missing go.sum entry`，跑一次 `GOFLAGS=-mod=mod go build ./...` 让它自动补全即可。

## 子命令

任何子命令都**绝不会写入 `-meta` 指向的文件**；`patch` 和 `build` 只写 `-out`。

```bash
# 1. 只读扫描 + 与现有 meta 对账（建议从这个开始）
metamaker inspect -data /path/to/data -wal /path/to/wal -meta /path/to/meta.db -json inspect.json

# 2. 基于现有（可能已损坏的）meta 的一份拷贝，注入缺失的 shard group
metamaker patch -data /path/to/data -wal /path/to/wal -meta /path/to/meta.db -out meta.rebuilt.db \
                -db <db> [-sgd 168h] [-skip-conflicts] [-allow-spanning-groups]

# 3. 校验产物（exit 0 = 全部不变式通过）
metamaker verify -meta meta.rebuilt.db -data /path/to/data -wal /path/to/wal

# 4. 兜底：完全没有可用 meta 时，仅从磁盘数据从零构建
metamaker build -data /path/to/data -wal /path/to/wal -out meta.new.db \
                -db <db> -rp <rp> -duration <duration>
```

`patch` 是首选的、最安全的路径——它会保留现有 meta 中的 users / continuous queries / subscriptions，只补充缺失的 shard group 注册。仅当完全没有可用的 meta 时才使用 `build`；它生成的是不含用户/CQ/订阅信息的裸 meta。

## 对账分类

`inspect` 与 `patch` 会把每个磁盘上的 shard 归入以下五类之一：

| 类别 | 含义 | 处理方式 |
|---|---|---|
| C1 | shard 已注册，且磁盘数据范围落在组窗口内（`influxd` 自己新建的正常 shard） | 保留不动 |
| **C2** | **shard 目录被复用**：meta 把它注册在近期窗口，但目录里混有旧窗口数据 | **`patch` 默认中止**，处置见下方 [C2 混合 shard 处置](#c2-混合-shard-处置) |
| C3 | 磁盘有数据、meta 无记录（恢复的主体） | `patch` 注入新的 shard group |
| C4 | meta 有记录、磁盘无对应目录（注册了但从未写过数据的空 shard） | 保留，无害 |
| C5 | 空目录 / 陈旧的 `_internal` shard | 跳过（仍参与 `MaxShardID` 计算），建议归档处理 |

## 生产恢复 SOP

务必先在隔离环境完整验证一遍，切勿未经演练直接在生产上操作。

```bash
# ===== 0. 准备 =====
systemctl stop influxdb                                # 必须先停服！运行中的 influxd 随时可能覆盖 meta.db
cp -a /path/to/meta /backup/meta.bak.$(date +%Y%m%d%H%M)
ls /path/to/data/<db>/<rp>/ > /backup/shard_dirs.txt    # 记录磁盘上的 shard 清单

# ===== 1. 隔离环境验证（另一台机器或容器，用 data/wal 的副本）=====
metamaker inspect -data <data> -wal <wal> -meta <meta.db>          # 审阅报告，确认 C2 为空或已处置
metamaker patch   -data <data> -wal <wal> -meta <meta.db> -out meta.rebuilt.db
metamaker verify  -meta meta.rebuilt.db -data <data> -wal <wal>

# 把 meta.rebuilt.db 放入隔离实例的 meta/ 目录（重命名为 meta.db，注意 chown influxdb:influxdb）
# 启动 influxd，检查：
#   - 日志中没有 "error opening shard"
#   - SHOW SHARDS 与 /backup/shard_dirs.txt 逐一对上（条数、ID、起止时间）
#   - SHOW RETENTION POLICIES ON <db> 正确
#   - 抽样查询：按月窗口 SELECT count(*) ... WHERE time >= ... AND time < ...
#     最早/最晚点：SELECT * ... ORDER BY time ASC/DESC LIMIT 1
#   - 与 influx_inspect export 抽样窗口的行数、首尾时间比对

# ===== 2. 生产执行 =====
# 停服（已停）→ 替换 meta.db → chown → 启动 → 复跑上面的检查 → 恢复写入流量
# 观察新写入是否正常创建 shard（新 shard ID 应大于磁盘上所有已有目录 ID）
```

注意事项：

- meta.db 恢复是**全量替换**，正常情况下会覆盖 users / CQ / subscriptions 等其他元数据——`patch` 以现有 meta 为基底，这些信息会被保留；`build` 模式则不含它们，需事后手动重建用户。
- 建议同时执行 `systemctl disable influxdb`，或为 systemd unit 添加共享存储挂载依赖（`RequiresMountsFor=/work/influxdb_data`），从根本上消除"挂载滞后导致写本地盘"的事故根因。
- 跑 `patch` 前请确认 `influxd` 已经干净关闭（WAL 会被读入扫描，但 `.tsm.tmp` 等中间产物会被忽略）。

## C2 混合 shard 处置

C2 产生的原因是：污染发生后，`influxd` 把新数据写进了一个旧的 shard 目录（该 shard ID 被重新分配使用）。仅修改 meta 无法修复这种情况——一个 shard 只能属于一个时间窗口。处置流程：

1. 用 `influx_inspect export -database <db> -retention <rp> -datadir .../data -waldir .../wal -out shard_<id>.lp`，配合 `-start`/`-end` 把该 shard 的新、旧数据分别导出。
2. 旧数据部分单独保存；此后把该目录视为一个"新窗口 shard"（即 C1）。
3. 用 `metamaker patch -skip-conflicts` 处理剩余的 shard。
4. `influxd` 恢复运行后，通过 `/write` 或 `influx -import` 把旧数据回灌（会自动落入正确的旧窗口 shard——因为 `patch` 已经注册了那些窗口）。

## 实现说明

| 包 | 职责 |
|---|---|
| `internal/scan` | 枚举 `data/<db>/<rp>/<id>`（跳过 `_series`、非数字目录、`.tsm.tmp`），读取 TSM footer + WAL 取每个 shard 的实际时间范围 |
| `internal/infer` | 推断 `ShardGroupDuration`（RP duration 规则 + 单窗口校验 + 窗口间距交叉验证） |
| `internal/plan` | 对账分类（C1~C5）+ 补丁构造（注入 shard group、修正计数器、检查组重叠） |
| `internal/metaio` | `meta.db` 读取 / 原子写出（tmp + fsync + rename + 回读校验，行为与 `influxd` 自身的 `snapshot()` 一致） |
| `internal/verify` | 不变式校验（注册唯一性、数据范围 ⊆ 窗口、无重叠、计数器正确、retention 不会误删数据） |
| `internal/testfix` | 使用 influxdb 自带的 `tsm1` writer 生成测试 fixture（与真实 `influxd` 完全相同的写文件代码路径） |

`patch` 在写出前会自动跑一遍 `verify`，校验不通过则拒绝落盘。

## 参考

- [influxdata/influxdb#27280](https://github.com/influxdata/influxdb/issues/27280) —— 官方确认私有工具 meta-maker 的存在
- [influxdata/influxdb#9413](https://github.com/influxdata/influxdb/issues/9413) —— 手工拷贝 `meta.db` 失败的先例（shard 注册与磁盘不符 → 数据存在但查不到）
- [influxdata/influxdb#8688](https://github.com/influxdata/influxdb/issues/8688) —— export/import 兜底路径
- v1.7.6 源码：`services/meta/data.go`（`CreateShardGroup` / `Truncate` 语义）、`services/meta/client.go`（snapshot 写入）、`tsdb/store.go`（`loadShards` 扫描规则）、`tsdb/engine/tsm1/{reader,wal}.go`

## 反馈与贡献

欢迎通过 [GitHub Issues](https://github.com/surenwuyuwuqiu/influxdb-metamaker/issues) 提交问题、建议或使用反馈，涉及具体案例时请附上 `inspect.json` 样本。也欢迎提交 Pull Request，参见 [CONTRIBUTING.md](CONTRIBUTING.md)。

完整的分步恢复流程、操作检查清单请参阅操作手册：[OPERATIONS_EN.md](OPERATIONS_EN.md)（英文）/ [OPERATIONS_CN.md](OPERATIONS_CN.md)（中文）。

## 开源协议

MIT —— 详见 [LICENSE](LICENSE)。
</content>
