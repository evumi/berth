# High-Scale Edge Hosting, 100% Raw Parquet Ingest, and Isolated DuckDB Query Plugin

## Motivation

Berth's tiered hot/warm/cold telemetry pipeline handles multi-year rollups (up to 3 years) inside
compact per-org SQLite shards while keeping `berth-panel` pure Go (`CGO_ENABLED=0`) under a
tight memory envelope (`GOMEMLIMIT=128MiB`).

At multi-million daily visitor scale (4–5M+ DAU, thousands of requests per second per ingress node):
1. **Zero traffic sampling is non-negotiable**: dropping 90% of requests destroys funnel accuracy,
   404/error visibility, and audit completeness. Berth must capture **100% of Edge HTTP events**
   without sacrificing ingress throughput or bloating `berth-panel`.
2. **Ingress hot paths must scale lock-free / sharded**: static site serving, reverse-proxy
   buffering, response caching, and hourly traffic aggregation must avoid global mutexes and
   per-request heap churn.
3. **Ad-hoc multi-year exploration needs columnar OLAP without resident RAM**: operators need
   fast multi-dimensional aggregations, timeseries, and raw row lookup over 100% Parquet archives
   without linking CGO or keeping an analytical engine resident in `berth-panel` memory.

## Architecture

### 1. High-Concurrency Edge Static & Proxy Serving (`internal/agent/edge`)
- **Static bundle pool (`static.go`)**: upgraded from global `sync.Mutex` to `sync.RWMutex` with
  non-blocking `TryLock` LRU touch, per-bundle singleflight coalescing (`staticOpenFlight`) to
  prevent cold-open SHA-256 verification thundering herds, and a 16-shard `RWMutex` in-memory hot
  static file cache (128 MiB cap) so hot HTML/JS/CSS/image objects serve directly from memory with
  zero `pread` syscalls.
- **Reverse proxy & response cache (`edge.go`, `serve.go`, `cachestore.go`)**: pooled 32 KiB
  `httputil.ReverseProxy.BufferPool` (`sync.Pool`), high-concurrency `http.Transport`
  (`MaxIdleConns: 4096`, `MaxIdleConnsPerHost: 1024`, 32 KiB I/O buffers), and `sync.RWMutex`
  concurrent read fast-path in `cacheStore.lookup()`.
- **Sharded traffic collector & high-precision HLL (`traffic.go`, `internal/core/edgetraffic.go`)**:
  replaced the single collector lock with 32 independent shards and added configurable
  HyperLogLog precision (`p=10` 1 KiB ~3.25% error, `p=12` 4 KiB ~1.63% error, `p=14` 16 KiB
  ~0.81% error) with mathematically exact downfolding (`DownfoldHLL`) and mixed-precision merges.

### 2. 100% Full-Fidelity Micro-Batch Parquet Ingest (`internal/agent/edge/raw_ingest.go`, `internal/panel/coldarchive/ingest.go`)
- **Ingress capture**: every handled Edge request emits a privacy-preserving `core.EdgeTrafficEvent`
  (no raw client IP, cookie, or query string) into a 16-shard lock-minimal ring buffer.
- **Pure-Go Zstd Parquet encoding & local spool**: flushed every `flush_interval_seconds` (default
  20s) or `flush_max_rows` (default 32,768), sorted by `(service_id, at_ns)` into 65,536-row-group
  Zstd Parquet files. On transient uplink or S3 errors, encoded micro-batches spool atomically to
  `<DataDir>/edge/raw-spool/` and replay automatically on recovery.
- **Direct S3/R2 upload via panel-issued presigned PUTs**:
  - Ingress nodes call unary mTLS gRPC `AgentService.RequestRawParquetUpload` (separate HTTP/2
    stream so bulk transfers never block `Connect`).
  - `berth-panel` verifies the node's mTLS ingress identity, authoritatively resolves `orgSlug`
    via org-scoped `store.Org(orgID).Get(ctx)`, and in plaintext S3/R2 modes issues a single-use
    5-minute presigned PUT URL (S3 credentials NEVER leave `berth-panel`).
  - The node streams HTTP PUT directly to S3/R2 (redirects strictly disabled) and calls
    `CommitRawParquetUpload` with `grant_id`. `berth-panel` verifies exact byte length, SHA-256,
    Parquet structure, and **every row's `org_id == orgID`** before committing to `manifest.json`
    (deleting any tampered or cross-tenant object immediately).
  - In `local` or `encrypted` modes (where per-partition XChaCha20-Poly1305 keys stay on the panel),
    the node relays compressed Parquet bytes over mTLS in `CommitRawParquetUpload`.

### 3. Background & On-Demand Parquet Compaction (`internal/panel/coldarchive/compact.go`)
- Automatically runs during org sweeps (`compaction_enabled`, default `compaction_min_parts = 8`)
  and on demand via `POST /api/v1/orgs/{org}/telemetry/compact`.
- Decrypts and merges uncompacted micro-parts per `(dataset, day_utc)` into sorted,
  65,536-row-group Parquet files (`Compacted: true`), scrubbing any `PendingPurges` rows in the
  same pass, atomically swapping `manifest.json`, and draining superseded micro-parts via
  `PendingDeletes`.

### 4. On-Demand Isolated `berth-duckdb` Read-Only Plugin (`internal/panel/duckquery`)
- **Zero idle memory & pure-Go panel**: `berth-panel` remains `CGO_ENABLED=0`. DuckDB runs as an
  ephemeral subprocess spawned only during `POST /api/v1/orgs/{org}/telemetry/query` and exits
  immediately afterward (0 B RAM when idle).
- **Verified binary lifecycle**: pinned official DuckDB `v2.0.1` CLI release (musl static on
  `linux/amd64` and `linux/arm64`, universal on macOS) verified against hardcoded SHA-256 digests
  and extracted via pure-Go `archive/tar` + `compress/gzip` (no shell commands), with operator
  overrides via `--duckdb-bin` / `BERTH_DUCKDB_BIN` and `BERTH_DUCKDB_MIRROR`.
- **Hardened multi-tenant sandbox**:
  - **No raw user SQL**: strictly typed `QueryRequest` (`dataset`, `mode`, allowlisted `group_by`,
    typed `filters`, bounded `limit`/`offset`) compiled with strict SQL literal escaping and a
    mandatory `org_id = '<orgID>'` predicate on every scan.
  - **Per-query `0700` workspace**: `coldarchive.Manager.StagePartitionsForQuery` stages only that
    organization's verified, decrypted, purge-scrubbed Parquet files (capped by `max_scan_mb`).
  - **Engine lock-down**: invokes argv-only `duckdb -batch -no-stdin -json -c <script>` with a
    minimal environment (`HOME=<workDir>`, `TMPDIR=<spillDir>`, zero panel secrets) and executes
    `SET allowed_directories = ['<dataDir>', '<spillDir>']`, `SET temp_directory = '<spillDir>'`,
    `SET autoinstall_known_extensions = false`, `SET autoload_known_extensions = false`,
    `SET enable_external_access = false`, `SET memory_limit = '<N>MB'`, `SET threads = <T>`,
    `SET lock_configuration = true` before every `SELECT`.
  - Process-group termination (`SIGKILL` to `-pgid`) guarantees timeouts leave zero orphan workers.
