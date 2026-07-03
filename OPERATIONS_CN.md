# metamaker — 操作手册（中文）

本操作手册记录在 `meta.db` 丢失或损坏但 `data/` 与 `wal/` 完整时，使用本仓库 `metamaker` 工具进行恢复的推荐流程与注意事项。

目标
- 在不进行全量 export/import 的前提下，通过扫描磁盘（TSM footer + WAL）重建缺失的 shard group 注册，使历史数据可查询。
- 优先使用 `patch`，以保留 users/CQ/subscriptions 等元数据；仅在无可用 meta 时才使用 `build`。

前提
- 已构建 `metamaker` 或 `metamaker-linux` 可执行文件
- 在替换 `meta.db` 时 `influxd` 必须停止
- 有故障节点的 `data/` 与 `wal/` 的完整副本，或能访问原始共享存储

高阶流程
1. 构建工具：
```bash
go build -o metamaker ./cmd/metamaker
```
2. 准备恢复目录并 rsync（只拷业务库，避免 `_internal`）：
```bash
mkdir -p /work/recover
rsync -a /path/to/origin/data/data/metric_db/ /work/recover/data/data/metric_db/
rsync -a /path/to/origin/data/wal/metric_db/ /work/recover/data/wal/metric_db/
```
3. 在恢复节点上先创建相同 DB/RP 骨架（正确的 retention duration），然后停止 `influxd`。
4. 运行 `inspect` 并审阅 C1~C5 报告；若发现 C2 或 retention 风险则暂停处置。
```bash
./metamaker inspect -data /work/recover/data/data -wal /work/recover/data/wal -meta /path/to/meta/meta.db -json inspect.json
```
5. 若 `inspect` 报告没有阻断项，运行 `patch` 生成 `meta.rebuilt.db`（patch 内置 verify，会拒绝写出不安全的产物）：
```bash
./metamaker patch -data /work/recover/data/data -wal /work/recover/data/wal -meta /path/to/meta/meta.db -out /work/recover/meta.rebuilt.db -db metric_db
```
6. 可选再运行 `verify`：
```bash
./metamaker verify -meta /work/recover/meta.rebuilt.db -data /work/recover/data/data -wal /work/recover/data/wal
```
7. 在停止的 `influxd` 主机上原子替换 `meta.db` 并启动服务，验证 `SHOW SHARDS`、抽样查询和日志中无 `error opening shard`。

何时使用 `build`
- 仅当没有任何可用 meta，且你可以手动重建 users/CQ/subscriptions 时使用 `build`。`build` 生成的 meta 不含原有用户/持续查询信息。

附录：常见问题与处置要点
- C2（目录被复用，新旧数据混合）：隔离该 shard 目录 → 重跑 patch → 启动 influxd → 对隔离目录用 `influx_inspect export` 导出，再用 `influx -import` 回灌。
- Retention 报错（EndTime+Duration 已过期）：临时增大 RP duration 或将报错组移入 quarantine，然后重跑 patch。

更多详细示例、脚本片段及实战记录请参阅仓库历史中的中文记录文件或联系作者。
