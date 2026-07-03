# metamaker — InfluxDB 1.x meta.db 重建工具（中文说明）

metamaker 可以在 `data/` 与 `wal/` 目录完整的前提下，反向重建或修补 InfluxDB 1.x 的 `meta.db` 中缺失的 shard group 注册，从而实现「零导入原地恢复」，替代耗时的 export → import 流程。

核心特点
- 零导入：直接基于磁盘数据恢复查询可见性，无需导出 TB 级数据
- 安全优先：`patch` 只写 `-out`，`verify` 会在落盘前拦截危险变更
- 格式兼容：复用 InfluxDB v1.7.6 官方包，保证 `meta.db` 格式与 `influxd` 一致

项目结构（要点）
- `cmd/metamaker`：CLI（`inspect` / `patch` / `verify` / `build`）
- `internal/scan`：只读磁盘扫描（TSM footer + WAL）
- `internal/plan`、`internal/infer`：对账与窗口推断
- `internal/metaio`：meta.db 原子读写（tmp + fsync + rename + 回读校验）

快速开始
```bash
# 构建
export GOPROXY=https://goproxy.cn,direct
go build -o metamaker ./cmd/metamaker
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o metamaker-linux ./cmd/metamaker

# Inspect（只读）
./metamaker inspect -data /path/to/data -wal /path/to/wal -meta /path/to/meta.db -json inspect.json

# Patch（在写出前内置 verify；只写 -out）
./metamaker patch -data /path/to/data -wal /path/to/wal -meta /path/to/meta.db -out meta.rebuilt.db -db <db>

# Verify（独立校验）
./metamaker verify -meta meta.rebuilt.db -data /path/to/data -wal /path/to/wal

# Build（兜底，最后手段，不含 users/CQ/subscriptions）
./metamaker build -data /path/to/data -wal /path/to/wal -out meta.new.db -db <db> -rp <rp> -duration <duration>
```

使用建议
- 首选 `patch`：能保留 `users` / `continuous queries` / `subscriptions` 等元数据；仅当没有任何可用 meta 或可接受丢失这些元数据时使用 `build`。
- 每次更换 `meta.db` 前必须停止 `influxd` 并备份现有 meta（`cp -a /path/to/meta /backup/meta.bak`）。
- 运行 `inspect` 审阅 C1~C5 分类：若出现 C2（目录被复用/混合数据）或 retention 风险（EndTime+Duration 已过期），请按手册处置并不要盲目落盘。

文档与手册
- 英文操作手册（详尽可重现流程）：[OPERATIONS_EN.md](OPERATIONS_EN.md)
- 中文操作手册（建议流程与常见问题）：[OPERATIONS_CN.md](OPERATIONS_CN.md)
- 个人工作记录（保留原始 `do.md` 作为作者笔记）

注意事项
- 不要运行 `go mod tidy`（influxdb v1.7.6 在模块化环境下可能解析测试依赖导致失败）
- 在生产环境操作前，先在隔离环境（拷贝的数据）上完整演练 `inspect` → `patch` → `verify` → 部署流程

参考与致谢
- 参考了 InfluxDB v1.7.6 的 `services/meta` 与 `tsdb/engine/tsm1` 实现以保证兼容性
- 致谢：本工具的设计受 influxdata 内部工具 meta-maker 启发

License: MIT（若需其他许可请说明）
