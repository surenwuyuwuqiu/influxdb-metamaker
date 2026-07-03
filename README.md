<div align="center">
  <h1>metamaker</h1>
  <p>Reconstruct or repair an InfluxDB 1.x <code>meta.db</code> straight from disk<br>Zero-import, in-place recovery of shard group registrations — no export/import required</p>
</div>

<div align="center">

English &nbsp;|&nbsp; <a href="README_CN.md">简体中文</a>

<br>

<a href="https://github.com/surenwuyuwuqiu/influxdb-metamaker/releases/latest"><img src="https://img.shields.io/github/v/release/surenwuyuwuqiu/influxdb-metamaker" alt="GitHub release" /></a>
<a href="https://github.com/surenwuyuwuqiu/influxdb-metamaker"><img src="https://img.shields.io/badge/platform-Linux%20%7C%20macOS%20%7C%20Windows-blue" alt="Platform" /></a>
<a href="https://github.com/surenwuyuwuqiu/influxdb-metamaker"><img src="https://img.shields.io/badge/go-1.25%2B-00ADD8" alt="Go version" /></a>
<a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-green" alt="License" /></a>
<a href="https://github.com/surenwuyuwuqiu/influxdb-metamaker"><img src="https://img.shields.io/github/stars/surenwuyuwuqiu/influxdb-metamaker?style=social" alt="GitHub stars" /></a>

</div>

## Table of Contents

- [Why metamaker](#why-metamaker)
- [When to use it](#when-to-use-it)
- [How it works](#how-it-works)
- [Download](#download)
- [Build from Source](#build-from-source)
- [Subcommands](#subcommands)
- [Reconciliation Categories](#reconciliation-categories)
- [Production Recovery SOP](#production-recovery-sop)
- [Handling C2 (mixed shard directories)](#handling-c2-mixed-shard-directories)
- [Implementation Notes](#implementation-notes)
- [References](#references)
- [Feedback & Contributing](#feedback--contributing)
- [License](#license)

## Why metamaker

metamaker reconstructs or repairs an InfluxDB 1.x `meta.db` by scanning an existing `data/` and `wal/` directory tree and re-creating missing shard group registrations — without requiring a full export/import. It reuses InfluxDB v1.7.6 internals (`services/meta`, `tsdb/engine/tsm1`) so the produced file is byte-for-byte compatible with `influxd`.

It is functionally equivalent to InfluxData's private internal tool **meta-maker**, whose existence was confirmed but never open-sourced (see [influxdata/influxdb#27280](https://github.com/influxdata/influxdb/issues/27280)).

- **Zero-import recovery** — restore queryable history in place without exporting terabytes of data
- **Safe by default** — `patch` only ever writes to `-out`; it never touches the input `-meta`, and `verify` blocks unsafe output before it's written
- **Binary compatible** — reuses InfluxDB v1.7.6 packages, so file formats match `influxd` exactly

## When to use it

InfluxDB OSS 1.x, single-node, **`data/` directory intact but `meta.db` missing or corrupted**:

- `SHOW DATABASES` / `SHOW SHARDS` no longer shows the old database or old time ranges
- After manually recreating the database/RP, measurements list correctly, but time-ranged queries against historical data return nothing (query routing depends on shard group registrations in meta; meta is the single source of truth, and `influxd` never re-registers orphaned on-disk shards on its own)

Typical root causes: a shared storage mount lagging behind, causing `influxd` to write a fresh `meta.db` to local disk; an accidentally deleted `meta` directory; or a corrupted `meta.db`.

## How it works

`meta.db` is a raw protobuf serialization of `meta.Data` (no header, no checksum). On disk, `data/<db>/<rp>/<shardID>/` holds:

- the shard ID as the directory name
- per-`.tsm` file footer indexes with the persisted min/max timestamp for the whole file (no need to scan data blocks)
- not-yet-flushed data in `wal/<db>/<rp>/<shardID>/_N.wal`

metamaker scans every shard for its actual data range (TSM ∪ WAL), buckets each shard into its theoretical window `[Truncate(min, ShardGroupDuration), +ShardGroupDuration)` based on the retention policy, constructs the corresponding `ShardGroupInfo`, and injects it into meta — while also correcting `MaxShardID` / `MaxShardGroupID` so that future shard allocations by `influxd` cannot reuse existing on-disk directory IDs (the root cause of a second, harder-to-diagnose incident).

## Download

Pre-built binaries are available from [GitHub Releases](https://github.com/surenwuyuwuqiu/influxdb-metamaker/releases).

- **Linux (amd64)**: `metamaker-linux-amd64` — static binary (`CGO_ENABLED=0`), no runtime dependencies

Other platforms are not pre-built yet — build from source (see below), it's a small, dependency-free Go binary.

## Build from Source

Requires [Go](https://go.dev/dl/) 1.25+.

```bash
git clone https://github.com/surenwuyuwuqiu/influxdb-metamaker.git
cd influxdb-metamaker

# Set GOPROXY if needed (e.g. mainland China network)
export GOPROXY=https://goproxy.cn,direct

go build -o metamaker ./cmd/metamaker                                              # local use
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o metamaker-linux ./cmd/metamaker  # portable Linux binary

go test ./...   # unit tests + end-to-end tests
```

> Do NOT run `go mod tidy` in this repo: `influxdb v1.7.6` is a pre-modules project, and `tidy` will try to resolve its **test-only** dependency chain (`flux/control` etc.) and fail. `go.mod` / `go.sum` already pin every dependency actually needed to build and test. If Go reports a missing `go.sum` entry, run `GOFLAGS=-mod=mod go build ./...` once to let it self-heal.

## Subcommands

No subcommand ever writes to the file passed via `-meta`; `patch` and `build` only ever write to `-out`.

```bash
# 1. Read-only scan + reconciliation against the current meta (start here)
metamaker inspect -data /path/to/data -wal /path/to/wal -meta /path/to/meta.db -json inspect.json

# 2. Inject missing shard groups into a COPY of the current (possibly broken) meta
metamaker patch -data /path/to/data -wal /path/to/wal -meta /path/to/meta.db -out meta.rebuilt.db \
                -db <db> [-sgd 168h] [-skip-conflicts] [-allow-spanning-groups]

# 3. Verify the produced file (exit 0 = all invariants pass)
metamaker verify -meta meta.rebuilt.db -data /path/to/data -wal /path/to/wal

# 4. Last resort: build a brand-new meta from disk alone (no usable old meta exists)
metamaker build -data /path/to/data -wal /path/to/wal -out meta.new.db \
                -db <db> -rp <rp> -duration <duration>
```

`patch` is the preferred, safest path — it preserves users, continuous queries, and subscriptions from the existing meta and injects only the missing shard group registrations. Use `build` only when no usable meta exists at all; it produces a bare meta without users/CQs/subscriptions.

## Reconciliation Categories

`inspect` and `patch` classify every on-disk shard into one of five categories:

| Category | Meaning | Handling |
|---|---|---|
| C1 | Shard is registered and its on-disk data range fits the group window (normal shard `influxd` created itself) | Kept as-is |
| **C2** | **Shard directory reused**: meta registers it in a recent window, but the directory still holds older-window data mixed in | **`patch` aborts by default** — see [Handling C2](#handling-c2-mixed-shard-directories) |
| C3 | Data on disk, no meta record (the main recovery target) | `patch` injects a new shard group |
| C4 | Meta record exists, no on-disk directory (registered but never written to) | Kept, harmless |
| C5 | Empty directory / stale `_internal` shard | Skipped (still counted for `MaxShardID`); archiving recommended |

## Production Recovery SOP

Validate in an isolated environment first — never run this against production without a dry run.

```bash
# ===== 0. Prepare =====
systemctl stop influxdb                                # stop the service FIRST — a running influxd can overwrite meta.db at any time
cp -a /path/to/meta /backup/meta.bak.$(date +%Y%m%d%H%M)
ls /path/to/data/<db>/<rp>/ > /backup/shard_dirs.txt    # record the on-disk shard inventory

# ===== 1. Validate in isolation (another host/container, using a copy of data/wal) =====
metamaker inspect -data <data> -wal <wal> -meta <meta.db>          # review the report — C2 should be empty or already handled
metamaker patch   -data <data> -wal <wal> -meta <meta.db> -out meta.rebuilt.db
metamaker verify  -meta meta.rebuilt.db -data <data> -wal <wal>

# Deploy meta.rebuilt.db into the isolated instance's meta/ dir (rename to meta.db, chown influxdb:influxdb)
# Start influxd and check:
#   - no "error opening shard" in the logs
#   - SHOW SHARDS matches /backup/shard_dirs.txt one-to-one (count, IDs, time ranges)
#   - SHOW RETENTION POLICIES ON <db> is correct
#   - spot-check queries per monthly window: SELECT count(*) ... WHERE time >= ... AND time < ...
#     earliest/latest points: SELECT * ... ORDER BY time ASC/DESC LIMIT 1
#   - cross-check row counts / boundary timestamps against an influx_inspect export sample

# ===== 2. Production execution =====
# Stop the service (already stopped) -> replace meta.db -> chown -> start -> re-run the checks above -> resume write traffic
# Watch that newly written shards get IDs greater than every existing on-disk directory ID
```

Notes:

- Restoring `meta.db` is a **full replacement** that would normally overwrite users/CQs/subscriptions and other metadata — `patch` starts from the existing meta so this information is preserved; `build` does not include it and requires recreating users afterward.
- Consider `systemctl disable influxdb` or adding a mount dependency to the systemd unit (`RequiresMountsFor=/work/influxdb_data`) to eliminate the "mount lags behind, writes fall to local disk" root cause for good.
- Before running `patch`, make sure `influxd` shut down cleanly (WAL will be read during the scan, but `.tsm.tmp` and other intermediate artifacts are ignored).

## Handling C2 (mixed shard directories)

C2 happens when, after contamination, `influxd` writes new data into an old shard directory (the shard ID got reassigned). Editing meta alone cannot fix this — a single shard can only belong to one time window. Procedure:

1. `influx_inspect export -database <db> -retention <rp> -datadir .../data -waldir .../wal -out shard_<id>.lp`, using `-start`/`-end` to export the old and new data of that shard separately.
2. Set the old-data portion aside; from now on treat that directory as a "new-window shard" (C1).
3. Run `metamaker patch -skip-conflicts` to process the remaining shards.
4. Once `influxd` is back up, re-insert the old data via `/write` or `influx -import` (it will land in the correct old-window shard automatically — `patch` already registered those windows).

## Implementation Notes

| Package | Responsibility |
|---|---|
| `internal/scan` | Enumerates `data/<db>/<rp>/<id>` (skipping `_series`, non-numeric dirs, `.tsm.tmp`); reads TSM footers + WAL to get each shard's actual time range |
| `internal/infer` | Infers `ShardGroupDuration` (RP duration rules + single-window validation + cross-checking window spacing) |
| `internal/plan` | Reconciliation classification (C1–C5) + patch construction (injects shard groups, fixes counters, checks group overlap) |
| `internal/metaio` | `meta.db` read / atomic write (tmp + fsync + rename + read-back verification, matching `influxd`'s own `snapshot()` behavior) |
| `internal/verify` | Invariant checks (registration uniqueness, data range ⊆ window, no overlaps, counters, retention won't silently delete data) |
| `internal/testfix` | Generates test fixtures using influxdb's own `tsm1` writer (same file-writing code path as real `influxd`) |

`patch` automatically runs `verify` before writing and refuses to write output that fails.

## References

- [influxdata/influxdb#27280](https://github.com/influxdata/influxdb/issues/27280) — official confirmation that the private meta-maker tool exists
- [influxdata/influxdb#9413](https://github.com/influxdata/influxdb/issues/9413) — a documented failure of manually copying `meta.db` (shard registration mismatched disk → data present but unqueryable)
- [influxdata/influxdb#8688](https://github.com/influxdata/influxdb/issues/8688) — the export/import fallback path
- v1.7.6 source: `services/meta/data.go` (`CreateShardGroup` / `Truncate` semantics), `services/meta/client.go` (snapshot writing), `tsdb/store.go` (`loadShards` scan rules), `tsdb/engine/tsm1/{reader,wal}.go`

## Feedback & Contributing

Issues, suggestions, and feedback are welcome via [GitHub Issues](https://github.com/surenwuyuwuqiu/influxdb-metamaker/issues); please include `inspect.json` samples where relevant. Pull Requests are welcome too — see [CONTRIBUTING.md](CONTRIBUTING.md).

For the full, step-by-step recovery playbook and operational checklist, see the operations manual: [OPERATIONS_EN.md](OPERATIONS_EN.md) (English) / [OPERATIONS_CN.md](OPERATIONS_CN.md) (中文).

## License

MIT — see [LICENSE](LICENSE).
</content>
