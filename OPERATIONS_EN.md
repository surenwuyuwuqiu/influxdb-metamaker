# metamaker — Operations Manual (English)

This operations manual documents the recommended, safe procedure to recover an
InfluxDB 1.x instance when `meta.db` is missing or corrupted but the `data/` and
`wal/` directories are intact. It assumes a single-node deployment and the
metamaker CLI built from this repository.

High-level goals
- Restore shard group registration in `meta.db` using only on-disk data (TSM
  footers and WAL). Do not perform a full export/import unless unavoidable.
- Preserve existing meta elements (users, continuous queries, subscriptions)
  when possible by using `patch`.
- Use `inspect` to classify disks into categories (C1~C5) and block unsafe
  operations.

Prerequisites
- A built `metamaker` or `metamaker-linux` binary
- A stopped `influxd` instance when replacing `meta.db`
- Shared storage or copied `data/` + `wal/` directories from the failed node

Recommended workflow
1. Build the tool (if needed):
```bash
go build -o metamaker ./cmd/metamaker
```
2. Prepare a recovery working directory and copy/rsync only the business
   databases (avoid copying `_internal`):
```bash
mkdir -p /work/recover
rsync -a /path/to/origin/data/data/metric_db/ /path/to/recover/data/data/metric_db/
rsync -a /path/to/origin/data/wal/metric_db/ /path/to/recover/data/wal/metric_db/
```
3. Create the same DB/RP skeleton on the recovery node with correct retention
   `duration` (this creates a healthy meta to start from), then stop `influxd`.
4. Run `inspect` and review C1~C5 output. Block if you see C2 or retention-risk
   groups.
```bash
./metamaker inspect -data /path/to/recover/data/data -wal /path/to/recover/data/wal -meta /path/to/meta/meta.db -json inspect.json
```
5. If `inspect` is clean, run `patch` to create `meta.rebuilt.db` (patch includes
   an internal verify and will refuse to write unsafe output):
```bash
./metamaker patch -data /path/to/recover/data/data -wal /path/to/recover/data/wal -meta /path/to/meta/meta.db -out /path/to/recover/meta.rebuilt.db -db metric_db
```
6. Run `verify` on the produced file (optional but recommended):
```bash
./metamaker verify -meta /path/to/recover/meta.rebuilt.db -data /path/to/recover/data/data -wal /path/to/recover/data/wal
```
7. Replace `meta.db` atomically on the stopped `influxd` host and start the
   service. Validate `SHOW SHARDS`, sample queries and logs for `error opening shard`.

When to use `build`
- Use `build` only if no usable meta exists or you intentionally want a fresh
  meta and are ready to re-create users/CQs/subscriptions.

Appendices
- C2 handling (mixed old+new data in the same shard directory): quarantine the
  directory, re-run patch, then `influx_inspect export` + `influx -import` to
  re-insert the quarantined data.
- Retention edge cases: if verify reports EndTime+Duration in the past, either
  increase RP duration temporarily or quarantine the affected groups.

See the original Chinese operations notes retained in the repository history
for deeper examples and full command sequences.
