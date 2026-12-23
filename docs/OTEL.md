# Optional Service OpenTelemetry (`berth-otel`)

Berth provides OpenTelemetry observability through an optional, signed node plugin (`berth-otel`), physically isolated per-organization SQLite storage on the panel, and optional OTLP export to external backends or same-organization Berth services. When disabled (the default), Berth downloads no binary, runs no collector process, creates no telemetry databases, and injects no `OTEL_*` variables.

## Dual-socket `CLONE_NEWNET` isolation architecture

`berth-otel` is compiled as a separate release artifact (`cmd/berth-otel`) so `berth-agent` links zero `go.opentelemetry.io/proto/otlp` dependencies (`internal/otelwire` carries only the small OTLP-free wire contract). On root Linux nodes, the agent launches `berth-otel` inside a minimal `chroot` as UID/GID `65534` with `CLONE_NEWNET | CLONE_NEWPID | CLONE_NEWIPC | CLONE_NEWNS`, `Pdeathsig: SIGKILL`, and a dedicated cgroup v2 (`berth-otel`, `pids.max = 64`, `memory.max` from platform config, plus `GOMAXPROCS`/`GOMEMLIMIT`). Because the plugin has zero network interfaces, all traffic flows through two inherited Unix domain sockets (`--listen-fd 3` and `--egress-fd 4`):

```text
Container --(:7300/v1/otel or :7303 gRPC)--> berth-agent
                                             (auth/limits, zero OTLP deps)
                                                │
     --listen-fd 3 (otel.sock: raw OTLP + verified X-Berth-* headers)
                                                ▼
                                            berth-otel
                                (CLONE_NEWNET + chroot + UID 65534)
                                decode protobuf/JSON/gzip · lock berth.*
                                redact secrets · 1m RED · retain traces
                                     │                        │
         compact RED + trace bundles │                        │--egress-fd 4
                                     │                        │(egress.sock)
                                     ▼                        ▼
                        berth-agent uplink queue     berth-agent egress relay
                       (OtelTelemetryBatch + Ack)   (RAM headers + PublicGuard)
                                     │                        │
                                     ▼                        ▼
                       berth-panel per-org SQLite    External / in-Berth OTLP
                   <DataDir>/otel/<org-slug>/*.db   (Axiom/Grafana/Jaeger/VT)
```

Plaintext external destination credentials stay strictly in `berth-agent` RAM (pushed only over mTLS via least-privilege `SetOtelConfig` to nodes running instances of that org) and never enter `berth-otel` or disk.

## Three-hop telemetry reporting

### Hop 1: Application container → node bridge → `berth-otel`

- **Automatic `OTEL_*` injection**: when OTel is effective for a `(service, environment)` (platform plugin enabled, service not `"off"`, non-database/non-platform, project `otel` capability on or service `mode: "on"`, and production or `include_previews: true`), the panel attaches `RunContainer.Otel` and placeholder `OTEL_*` defaults (`traces_sampler_ratio` defaults to `0.1` for both production and preview environments; error and slow traces remain `100%` retained on the node). `berth-agent` rewrites `OTEL_EXPORTER_OTLP_ENDPOINT` to the environment's bridge gateway (`http://<bridge-gw>:7300/v1/otel` for `http/protobuf` or `http://<bridge-gw>:<grpc-port>` for `grpc`, default `7303`, configurable via `--otel-grpc-port` / `off`) and injects a deterministic per-instance Bearer token into `OTEL_EXPORTER_OTLP_HEADERS=authorization=Bearer botel_<hmac>`.
- **Token derivation and restart resilience**: `botel_<hmac>` is `HMAC-SHA256(<DataDir>/otel.key, envID|instanceID|deploymentID)`. `berth-agent` verifies that requests arrive on the instance's own `berth-<envID>` bridge, compares tokens in constant time, enforces per-instance (`50 req/s`, burst `100`, `2 MiB/s`) and per-org (`200 req/s`, burst `400`, `8 MiB/s`) limits (`429` + `Retry-After: 1`), and forwards the raw body plus verified `X-Berth-*` headers over `otel.sock`. On agent restart, token mappings and container redactors rebuild from running container labels (`berth.otel.*` + `berth.redact-env`) without restarting tenant containers.
- **Protocols and validation**: OTLP/HTTP accepts `POST /v1/otel/v1/{traces,metrics,logs}` with `application/x-protobuf` or `application/json` and optional `Content-Encoding: gzip` (decompressed cap `1 MiB`, `413` on overflow); OTLP/gRPC accepts `Export` on `:7303`. `berth-otel` rejects `AnyValue` nesting depth > `8` or > `2048` items per request (`400`), strips client-supplied `berth.*` attributes across resources, spans, events, links, logs, and metrics, locks verified `berth.*` resource attributes, and redacts every value using the container's `redact.Redactor` (private env values, base64/URL-encoded forms, numeric matches, and `botel_` tokens become `***`; attributes > `16 KiB` are truncated with `berth.truncated=true`). Non-secret `OTEL_*` keys are allowlisted in `core.PublicLogVariable`; `OTEL_EXPORTER_OTLP_HEADERS` is always redacted.
- **Edge root spans & Request-ID correlation**: when `edge_tracing: true`, Berth Edge injects/propagates W3C `traceparent` upstream, returns `X-Berth-Trace-Id` alongside `X-Berth-Id`, and emits a verified Berth Edge root span stamped with `berth.edge=true`, `berth.request_id` (`X-Berth-Request-Id`), and `berth.id` (`X-Berth-Id`) so every trace is searchable by either `trace_id` or `request_id` / `X-Berth-Id`. Emission and rate/concurrency drops are exported on `/_berth/metrics` as `edge_otel_spans_emitted_total` and `edge_otel_spans_dropped_total{reason="rate_limit|in_flight"}`. Traefik v3 loopback edge tracing remains supported as an additional edge signal (`Authorization`, `Cookie`, and `Set-Cookie` stripped).
- **First-party Browser RUM (`/_berth/otel/v1/traces`)**: when `browser_rum: true`, Berth Edge serves `POST /_berth/otel/v1/traces` on the service's bound domains with strict `Origin` allowlist checks (plus up to `16` explicit `https://` `browser_allowed_origins`, no wildcards) and anonymous DoS limits (`128 KiB` max body, `30 req/min` per IP/host, `300 req/min` per host, `64` edge-wide / `16` per-host in-flight cap) before forwarding into `berth-otel`.

### Hop 2: Node → panel built-in storage

- **Node-side aggregation and smart retention**:
  - `red_buckets`: 1-minute buckets per `(org_id, service_id, env_id, bucket_ts, operation)`, capped at `200` distinct operations per service-minute (overflow into `__other__`), carrying a 40-bucket logarithmic latency histogram (`0.5 ms`–`>60 s`) that merges additively across nodes for P50/P95/P99.
  - `traces`: `100%` of `error` traces and traces with duration ≥ `slow_threshold_ms` (default `500 ms`); fast normal traces sampled at `store_normal_ratio` (default `0.1`). Traces exceeding `64` spans retain the root span, all error spans, and slowest critical-path spans (`4 KiB` attributes cap, `2 KiB` exception events cap). Traces waiting for upload are limited to `2048` and to a quarter of the plugin memory limit (`32 MiB` without one); the lowest-priority ones are evicted and counted as dropped.
- **Low-priority compressed uplink**: drained every `5 s` into gzip-compressed `AgentMessage.otel_batch` (`OtelTelemetryBatch`, ≤ `512 KiB` compressed; panel rejects > `4 MiB` decompressed) with monotonic `batch_id` (`<node_id>:<seq>`). Node queue caps at `8 MiB` RAM and spools up to `4 MiB` to `<DataDir>/otel-state.json` across disconnects/restarts. Panel replies with `OtelBatchAck{batch_id, accepted, throttle_ms}`; backpressure prioritizes RED buckets and error traces over normal trace samples. Panel drops records skewed > `+5 min` into the future or older than `retention_days`, deduplicates by `(trace_id, span_id)` and `acked_batches`, and stitches cross-node spans sharing a W3C `trace_id`.

### Hop 3: Optional OTLP export destinations

Organization owners may configure export destinations (`otd_*`, stored in `berth.db` with headers sealed under the org DEK using purpose `otel-destination-headers`), either org-wide (`project_ids: []`) or scoped to specific projects (e.g. one Axiom dataset or Better Stack source per project):

- **External (`target_type: "external"`)**: public `https://` OTLP/HTTP base URL (without `/v1/{signal}`) or OTLP/gRPC `https://host:port`. `berth-otel` batches per destination (`BatchSize = 512`, `FlushInterval = 2 s`, `8 MiB` queue, exponential backoff `500 ms`–`30 s` on retryable errors) and posts redacted compressed bytes over `--egress-fd 4` (`otel-egress.sock`, multiplexed h2c) to `berth-agent`'s `EgressRelay`, which injects headers and enforces `outbound.PublicGuard` + `DialDeny`, TLS 1.2+, and no redirects.
- **Same-org in-Berth service (`target_type: "service"`)**: targets a live production service in the same organization — including Berth's three built-in one-click templates: **Grafana LGTM** (`otel-lgtm`: UI `:3000`, OTLP/gRPC `:4317`, OTLP/HTTP `:4318`), **Jaeger v2** (`jaeger`: UI `:16686`, OTLP/gRPC `:4317`, OTLP/HTTP `:4318`), and **VictoriaTraces** (`victoriatraces`: UI & OTLP/HTTP `:10428`, OTLP/gRPC `:4317`). The panel verifies org ownership and resolves the live backend address server-side.
- **Same-origin credential guard and deep links**: updating a destination with omitted (`null`) header values retains saved secrets only while `target_type`, `protocol`, and external `scheme://host:port` (or `target_service_id` + `target_port`) remain unchanged (`422` otherwise). Optional `https://` `trace_url_template` with `{{trace_id}}` populates `external_url` on trace details.

## Per-org isolated SQLite storage

Telemetry is stored exclusively outside `berth.db`, lazily created per organization under the panel data directory:

```text
<DataDir>/otel/<org-slug>/
  traces.db       # otel_meta, acked_batches, trace_summaries, trace_spans, trace_usage
  metrics.db      # otel_meta, acked_batches, service_red_1m (7d), service_red_1h (up to 90d), metric_usage
  errors.db       # otel_meta, error_issues, error_issue_buckets_1m (7d), error_issue_buckets_1h (90d), error_usage
  stats-<YYYY>.db # yearly warm daily rollups (service_red_1d, error_buckets_1d; up to 3 years / 1095d; prior years sealed 0400)
  warm-state.json # atomic watermark + dirty-day state (zero schema page overhead in metrics.db/traces.db)
```

- **Isolation and handle pool (`internal/panel/otelstore`)**: `Org.Slug` is immutable (`^[a-z0-9][a-z0-9-]{0,62}$`), every open verifies `otel_meta.org_id == orgID` (`ErrOrgMismatch` on mismatch), and deleting an org removes `<DataDir>/otel/<org-slug>/`. An LRU pool bounds open org handle sets to `32` and checkpoints/closes idle handles after `5 minutes`.
- **Dual-trigger FIFO hot retention + 3-year Rollup-Before-Prune warm retention**: `PRAGMA journal_mode = WAL`, `synchronous = NORMAL`, `auto_vacuum = INCREMENTAL`, `busy_timeout = 5000`. Before pruning hot rows (`retention_days` `1–90`, `max_storage_mb_per_org` default `100 MB`), `PruneOrgWithWarm` rolls completed UTC days into `stats-<YYYY>.db` (retained `warm_retention_days`, `30–1095`, default `365`), seals prior years (`VACUUM` + `chmod 0400`), and deletes expired year files cleanly. `QueryRED` auto-routes across `1m`, `1h`, and `1d` warm shards (up to `3y`). The window and the retention alone pick the resolution, so a window without traffic reads as empty. Where the disk cap has evicted the finer buckets, only coarser buckets lying wholly inside the window stand in. When Step 2 cold Parquet archiving is enabled for `otel-traces` (`overflow_policy=pause_prune`), hot trace pruning also honors the verified cold archive watermark before deleting raw traces. An org at its storage cap stops storing new traces, counted in the node's `dropped` figure (held in panel memory); its RED buckets are still stored.

## Lightweight Error Tracking

Built directly on top of `berth-otel` ingestion without requiring a separate SDK or Sentry server:

- **Automatic exception extraction & fingerprinting**: `berth-otel` inspects OTLP `exception` span events (`exception.type`, `exception.message`, `exception.stacktrace`), error span status messages, and error logs. Stacktraces are parsed across Go, Node.js/JS/TS, and Python (preserving Python traceback tails even when payloads exceed `16 KiB` before redaction/truncation), skipping framework/vendor frames (`node_modules`, runtime internals) to pinpoint the top application frame (`culprit`), normalizing dynamic literals (UUIDs, hex IDs, numbers, IPs, timestamps) into a deterministic fingerprint (`err_<id>`). Optional `otel_error_group` `moejs` hooks can override the grouping key and label.
- **Per-org `errors.db` & exact spike windows**: grouped issues track `status` (`open`, `resolved`, `ignored`), `assigned_to`, `total_count`, `first_seen_at`, `last_seen_at`, `first_deployment_id`, `last_deployment_id`, sample trace/span/request IDs, redacted stacktrace, and attributes. Resolving an issue that later recurs automatically reopens it as a regression. Both `error_issue_buckets_1h` (14-day trend charts / 90-day retention) and `error_issue_buckets_1m` (7-day retention) are maintained so sub-hour `error_spike` alerts rank top issues accurately over the configured minute window.
- **Triage UI, RBAC & alerts**: Project **OTEL → Errors** and Service **OTEL → Errors** provide status/search/deployment filtering, 14-day hourly trend sparklines, stacktrace inspection with one-click jump to the sample Trace Waterfall, status triage (`open` / `resolved` / `ignored`, permitted for `owner`, `eng`, and `qa`), assignee management, and deletion (`owner`/`eng`). Two alert kinds — `error_new` (`service.error_new`) and `error_spike` (`service.error_spike`, default `50` events / `300 s`) — trigger on newly observed/regressed issues and error-rate spikes.
- **Sentry SDK-compatible ingestion, breadcrumbs & Source Map v3 symbolication**: Each `(service, environment)` can generate a numeric `project_num` + 32-hex public key (`otel_sentry_keys`, migration `0121`) producing an official-SDK-compatible DSN (`https://<public_key>@<panel-host>/api/v1/sentry/<project_num>`). Public rate-limited CORS endpoints (`POST /api/v1/sentry/api/{project_num}/envelope{/}` and `/store{/}`, authenticating via `X-Sentry-Auth`, `?sentry_key=`, or envelope `dsn` with constant-time comparison, supporting `gzip`/`deflate` up to `512 KiB`) feed directly into the same per-org `errors.db` pipeline and alerts, preserving up to 15 sanitized breadcrumbs (`berth.breadcrumbs`, stripping query/fragment secrets from URLs and capped cleanly at `3 KiB` inside `sample_attrs`) plus browser/OS/runtime/masked-user context (`sentry.*`). Uploaded Source Map v3 `.map` files (`error_sourcemaps` in per-org `traces.db`, gzip-compressed, auto-pruned with retention; accepted via JSON, `multipart/form-data`, or the `sentry-cli` compatible `POST /orgs/{org}/services/{service}/sentry-compat/releases/{release}/files{/}` endpoint) are decoded via a pure-Go ECMA-426 Base64-VLQ parser (`internal/panel/otelstore/sourcemap_vlq.go`) to symbolicate both Sentry and OTLP JS/TS/Node stacktraces on ingest.

## Four-tier UI workflow

1. **Platform plugin** (`/o/$org/plugins?plugin=otel`): global toggle, per-node CPU (`1–16`) and memory (`64–4096` MiB), default per-org hot `retention_days` (`1–90`), `warm_retention_days` (`30–1095`, default `365`), and `max_storage_mb_per_org` (`32–102400`), bridge `grpc_port`, node health/RSS table, and per-org storage usage breakdown.
2. **Project capability & Project `OTEL` tab**: toggle `otel` in Project Settings → Capabilities; opens `/o/$org/projects/$project/otel` with **Services overview**, **Errors**, **Cross-service traces**, **Interactive service map** (`OTelServiceMapView`), **Export targets**, and **SDK quickstart**.
3. **Service settings `OTEL` tab** (`/o/$org/services/$service/settings?tab=otel`): mode (`auto`/`on`/`off`), `service_name`, `protocol`, `signals`, sampling ratios, `slow_threshold_ms`, `include_previews`, `edge_tracing`, `browser_rum` / `browser_allowed_origins`, owner-only `moejs` hook `ScriptVersion` IDs (`jsv_*`), and live masked `OTEL_*` environment preview.
4. **Service `OTEL` tab** (`/o/$org/services/$service/otel`): RED trend charts (`15m`–`3y`), Top Operations table, **Errors** triage tab, trace explorer (plus archived cold Parquet partition export/lookup when enabled), and Span Waterfall drawer (with one-click **Open logs** filtered by `trace_id` and optional external trace jump). Organization export destinations and storage usage live under **Organization settings → Log drains** (`/o/$org/settings/log-drains`).

## Low-frequency `moejs` hooks, alerts, log correlation and `berth.json`

- **`moejs` hooks (`internal/moehooks`)**: optional per-service references to project `ScriptVersion` IDs (`jsv_*`, created under Scripts with matching kind; setting or changing them requires an org `owner` and `berth-moe`), never executed on the per-span hot path, always falling back to defaults on error or timeout:
  - `otel_sampling`: evaluated every `60 s` (`3 m` TTL); returns host-clamped `{traces_sampler_ratio?, slow_threshold_ms?, store_normal_ratio?}`.
  - `otel_alert`: evaluated on OTel alert state transitions; returns `{suppress?, severity?, title?, message?, tags?}`.
  - `otel_error_group`: LRU-cached (`512` entries, ≤ `10/min/service`); returns `{fingerprint, label?}`.
- **Alert kinds (`internal/panel/alerts`)**: `otel_error_rate` (`service.otel_error_rate`, default `5%`, `min_requests: 20`), `otel_p95_latency` (`service.otel_p95_latency`, default `1000 ms`, `min_requests: 20`), `otel_dropped` (`service.otel_dropped`, default `10` drops/rate-limits), `error_new` (`service.error_new`), and `error_spike` (`service.error_spike`, default `50` events / `300 s`).
- **Log-trace correlation**: `internal/panel/logdrains/otlp.go` parses W3C `trace_id`/`span_id` from JSON and logfmt runtime logs; the Span Waterfall links directly to Runtime Logs filtered by `trace_id`.
- **`berth.json`, Compose and portable export**: `berth.json` (`"otel"`) and Compose imports (`x-berth-otel`) accept non-script OTel fields (hook scripts are rejected in repository/Compose configs for security); org export/import preserves `otel` settings.
- **API, CLI and MCP**: see [API: Optional Service OpenTelemetry](API.md#optional-service-opentelemetry) and the CLI groups `berth platform otel*`, `berth otel *` (including `otel errors`, `otel error`, `otel error-update`, `otel error-delete`), `berth otel-destinations *`, and `berth service update --otel-*`.
