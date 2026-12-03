---
nav: OpenTelemetry (OTel)
summary: Isolated berth-otel plugin, 3-hop ingestion, built-in per-org RED/traces/service map/error tracking, OTLP export, moejs hooks and CLI/MCP
---
# OpenTelemetry (OTel)

Berth ships OpenTelemetry observability as an optional, signed node plugin (`berth-otel`) paired with per-organization built-in storage and optional OTLP export. When the plugin is disabled, Berth downloads no binary, runs no collector process, creates no telemetry databases, and injects no `OTEL_*` variables.

## Dual-socket isolation architecture {#architecture}

`berth-otel` is built separately from `berth-agent` so the agent links zero OTLP dependencies. On Linux, each worker or ingress agent runs `berth-otel` inside a minimal `chroot` as UID/GID `65534` with `CLONE_NEWNET | CLONE_NEWPID | CLONE_NEWIPC | CLONE_NEWNS` and a dedicated `berth-otel` cgroup v2 (`pids.max=64`, configurable CPU and `memory.max`). Because `berth-otel` has zero network interfaces, it talks only over two inherited Unix domain sockets (`--listen-fd 3` and `--egress-fd 4`):

```diagram:otel-architecture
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

External destination API keys stay in `berth-agent` memory and never enter `berth-otel`. An OOM or malformed payload can only restart `berth-otel`, never `berth-agent` or application containers.

## Four-tier setup and UI workflow {#workflow}

1. **Platform plugin** (`/o/$org/plugins?plugin=otel`, platform admins): enable `berth-otel`, set per-node CPU (`1–16` cores, default `1`) and memory (`64–4096` MiB, default `128`), set default per-organization retention (`1–90` days, default `90`) and storage cap (`32–102400` MB, up to 100 GB, default `100`), configure the optional bridge OTLP/gRPC port (default `7303`, `0` disables), and monitor per-node RSS/counters and per-org disk usage. See [Platform plugins](/docs/platform/plugins).
2. **Project capability and Project `OTEL` tab**: turn on `otel` under **Project settings → Capabilities** (requires the platform plugin to be enabled). The project top bar then gains an **OTEL** tab (`/o/$org/projects/$project/otel`) with four views:
   - **Services overview**: per-service mode, live ingestion status (`receiving`, `idle`, `never_received`, `rate_limited`, `plugin_offline`, `disabled`), and 1-hour requests, error rate, and P95 latency, with inline mode toggles.
   - **Cross-service traces**: search and filter traces across all services in the project by status, operation, HTTP status, minimum duration, service, or `trace_id`.
   - **Interactive service map**: caller-to-callee dependency graph derived from cross-service `trace_spans`, showing call volume, error rate, and average latency per edge.
   - **Quickstart**: minimal SDK setup snippets for Go, Node.js, Python, and Workers.
3. **Service settings `OTEL` tab** (`/o/$org/services/$service/settings?tab=otel`): shown for non-database, non-platform services once the platform plugin is on. Configure `mode` (`auto`, `on`, `off`), custom `service_name`, `protocol` (`http/protobuf` or `grpc`), `signals` (`traces`, `metrics`, `logs`), `traces_sampler_ratio`, `slow_threshold_ms` (default `500`), `store_normal_ratio` (default `0.1`), `include_previews`, `edge_tracing`, `browser_rum` / `browser_allowed_origins`, and optional owner-only `moejs` hook `ScriptVersion` IDs (`jsv_*`). The bottom panel previews the effective `OTEL_*` environment variables (with the bearer token masked) and current ingestion status.
4. **Service `OTEL` tab** (`/o/$org/services/$service/otel`): shown when OTel is active for the service. Displays RED time-series charts (requests, error rate, P50/P95/P99 over `15m` to `90d`), a Top Operations table that filters the trace list on click, and a trace explorer with a **Span Waterfall** drawer.

## Three-hop telemetry reporting {#reporting}

### Hop 1: Application to node bridge

When OTel is active for a service, Berth injects standard OpenTelemetry environment variables before the container starts so official OTel SDKs work without hardcoded endpoints:

| Variable | Value | Notes |
|---|---|---|
| `OTEL_EXPORTER_OTLP_ENDPOINT` | `http://<bridge-gw>:7300/v1/otel` (HTTP) or `http://<bridge-gw>:7303` (gRPC) | Rewritten by `berth-agent` to the environment's bridge gateway IP |
| `OTEL_EXPORTER_OTLP_PROTOCOL` | `http/protobuf` (default) or `grpc` | Matches service config (`grpc` requires bridge gRPC port enabled) |
| `OTEL_EXPORTER_OTLP_HEADERS` | `authorization=Bearer botel_<hmac>` | Secret; automatically added to container log/span redaction |
| `OTEL_SERVICE_NAME` | Custom `service_name` or service slug | Marked as public diagnostic var in `core.PublicLogVariable` |
| `OTEL_RESOURCE_ATTRIBUTES` | `deployment.environment.name=...,berth.org=...,berth.project=...,berth.environment=...,berth.service=...` | Merged with user-defined attributes; Berth locks `berth.*` on ingest |
| `OTEL_TRACES_EXPORTER`, `OTEL_METRICS_EXPORTER`, `OTEL_LOGS_EXPORTER` | `otlp` or `none` | Reflects enabled `signals` |
| `OTEL_TRACES_SAMPLER`, `OTEL_TRACES_SAMPLER_ARG` | `parentbased_traceidratio` and configured ratio | Defaults to `0.1` in production and previews (errors and slow traces remain 100% retained on the node) |

- **Protocols and limits**: HTTP accepts `POST /v1/otel/v1/{traces,metrics,logs}` with `application/x-protobuf` or `application/json` plus optional `Content-Encoding: gzip` (decompressed cap `1 MiB`, `413` on overflow). Bridge OTLP/gRPC listens on `--otel-grpc-port` (default `7303`, or `off`). Ingestion enforces `AnyValue` nesting depth ≤ `8` and ≤ `2048` items per request (`400` otherwise).
- **Bridge identity and restart survival**: `berth-agent` derives `botel_<hmac>` deterministically from `<DataDir>/otel.key` (`0600`) and `envID|instanceID|deploymentID`, verifies requests arrive on the container's own `berth-<envID>` bridge, and applies per-instance (`50 req/s`, `2 MiB/s`) and per-org (`200 req/s`, `8 MiB/s`) rate limits (`429` + `Retry-After: 1`). On agent restart, token mappings and redactors rebuild from running container labels so telemetry continues without restarting containers.
- **Redaction and locking**: inside `berth-otel`, any client-supplied `berth.*` attributes are stripped across resources, spans, events, links, logs, and metrics, verified `berth.*` identity attributes are locked on resources, and every value passes through the container's `redact.Redactor` (private env values, base64/URL-encoded variants, numeric matches, and the `botel_` token itself become `***`; attributes over `16 KiB` are truncated with `berth.truncated=true`).
- **Edge root spans & Request-ID correlation**: setting `edge_tracing: true` injects/propagates W3C `traceparent` at Berth Edge, returns `X-Berth-Trace-Id` alongside `X-Berth-Id`, and emits a verified Berth Edge root span stamped with `berth.request_id` (`X-Berth-Request-Id`) and `berth.id` (`X-Berth-Id`), so you can search traces directly by `trace_id`, `X-Berth-Request-Id`, or `X-Berth-Id` (`--request-id`).
- **First-party Browser RUM (`/_berth/otel/v1/traces`)**: setting `browser_rum: true` exposes a first-party edge OTLP/HTTP trace endpoint at `POST /_berth/otel/v1/traces` on the service's bound domains (with optional up to `16` extra explicit `https://` `browser_allowed_origins`, no wildcards). Berth Edge enforces `Origin` allowlist checks and strict anonymous limits (`128 KiB` max body, `30 req/min` per IP/host, `300 req/min` per host, `64` edge-wide / `16` per-host concurrent requests) before forwarding into `berth-otel`.

### Hop 2: Node to panel built-in storage

`berth-otel` aggregates telemetry locally before sending anything to the panel:

- **1-minute RED buckets**: per `(service_id, environment_id, bucket, operation)`, capped at `200` distinct operations per service-minute (overflow rolls into `__other__`), each with a 40-bucket logarithmic latency histogram (`0.5 ms` to `>60 s`) that merges additively across nodes for accurate P50/P95/P99.
- **Smart trace retention**: `100%` of `error` traces and traces slower than `slow_threshold_ms` (default `500 ms`) are kept; normal fast traces are sampled at `store_normal_ratio` (default `10%`). Traces over `64` spans keep the root span, all error spans, and slowest critical-path spans (attributes capped at `4 KiB`, exception events at `2 KiB`).
- **Reliable low-priority uplink**: `berth-agent` drains batches every `5 s` into gzip-compressed `OtelTelemetryBatch` messages (≤ `512 KiB` compressed; panel rejects > `4 MiB` decompressed) with monotonic `batch_id` (`<node_id>:<seq>`). An `8 MiB` memory queue spools up to `4 MiB` to `<DataDir>/otel-state.json` on disconnect or shutdown. `OtelBatchAck` provides `throttle_ms` backpressure; when full, low-priority normal traces evict before RED buckets and error traces. Panel enforces a `+5 min` / `-retention_days` clock-skew guard and stitches spans sharing a W3C `trace_id` across nodes automatically.

### Hop 3: Optional OTLP export destinations

Organization owners can configure export destinations under **Organization settings → Log drains** (`/o/$org/settings/log-drains`) or directly inside **Project → OpenTelemetry → Export targets** (each destination can target all projects or specific projects — e.g. one Axiom dataset or Better Stack source per project — independent of built-in storage, with per-destination `8 MiB` bounded queues and exponential retry `500 ms` to `30 s` on `429`/`5xx`/network errors):

- **External OTLP endpoints** (`target_type: "external"`): public `https://` OTLP/HTTP (base URL without trailing `/v1/{signal}`) or OTLP/gRPC (`https://host:port`) endpoints. The console includes built-in presets for **Grafana Cloud** (auto Base64 Basic auth), **Axiom** (`Bearer` + `X-Axiom-Dataset`), **Datadog** (`dd-api-key` + regional sites), **Honeycomb** (`x-honeycomb-team`), **Better Stack** (`Bearer`), **New Relic** (`api-key`), and **SigNoz** (`signoz-ingestion-key`) to prefill endpoints and assemble encrypted auth headers automatically, alongside custom OTLP targets. Outbound calls enforce `outbound.PublicGuard` + `DialDeny`, TLS 1.2+, and no redirects.
- **In-Berth target services** (`target_type: "service"`): point directly to an OTel backend service in the same organization — including Berth's three built-in one-click templates: **Grafana LGTM** (`otel-lgtm`: UI `:3000`, OTLP/gRPC `:4317`, OTLP/HTTP `:4318`), **Jaeger v2** (`jaeger`: UI `:16686`, OTLP/gRPC `:4317`, OTLP/HTTP `:4318`), and **VictoriaTraces** (`victoriatraces`: UI & OTLP/HTTP `:10428`, OTLP/gRPC `:4317`). Berth resolves the target's live backend server-side so no public OTLP endpoint is needed.
- **Same-origin credential guard and deep links**: destination headers are sealed with the org DEK (`last4` metadata only). Changing `target_type`, `protocol`, external `scheme://host:port`, or target `service_id`/`port` requires re-entering all header values (`422` otherwise). Setting an `https://` `trace_url_template` containing `{{trace_id}}` adds a one-click external trace link in the Span Waterfall drawer.

## Built-in per-org SQLite storage {#storage}

Telemetry is never stored in `berth.db`. Each organization with OTel traffic gets lazy-created, physically isolated databases under the panel data directory:

```text
<DataDir>/otel/<org-slug>/
  traces.db     # trace_summaries, trace_spans, trace_usage, acked_batches, otel_meta
  metrics.db    # service_red_1m (7d), service_red_1h (up to 90d), metric_usage, acked_batches, otel_meta
  errors.db     # error_issues, error_issue_buckets_1m (7d), error_issue_buckets_1h (90d), error_usage, otel_meta
```

- **Isolation and safety**: `Org.Slug` is immutable (`^[a-z0-9][a-z0-9-]{0,62}$`), every database writes and verifies `otel_meta.org_id` on open, and deleting an organization removes `<DataDir>/otel/<org-slug>/`. An LRU handle pool keeps at most `32` org handle sets open and checkpoints/closes handles idle for `5 minutes`.
- **Dual-trigger FIFO eviction (90 days / 100 MB default per org)**: every `5 minutes` (and asynchronously when an org crosses `90%` of its budget), Berth deletes records older than `retention_days` (`1m` RED and `1m` error buckets older than `7 days`) and, if `traces.db + metrics.db + errors.db` (including `-wal`) exceeds `max_storage_mb_per_org`, evicts oldest traces first down to an `85%` watermark while protecting `metrics.db` up to `20%` of the budget. `PRAGMA auto_vacuum = INCREMENTAL` and `PRAGMA wal_checkpoint(TRUNCATE)` return freed space to disk. One busy organization never affects another org's retention or write latency.

## Lightweight Error Tracking {#errors}

Built directly on `berth-otel` ingestion with no separate error-reporting SDK or external server:

- **Automatic fingerprinting & culprit extraction**: `berth-otel` extracts OTLP `exception` span events, error span status messages, and error logs across Go, Node.js/JS/TS, and Python (preserving Python traceback tails even on >16 KiB stacktraces), skips framework frames (`node_modules`, runtime internals) to surface the application `culprit`, and normalizes dynamic literals (UUIDs, hex IDs, numbers, IPs, timestamps) into a deterministic issue fingerprint (`err_*`).
- **Issue triage & regression detection**: issues live in per-org `errors.db` with `open`, `resolved`, and `ignored` states, assignee tracking, first/last deployment IDs, 14-day hourly trend sparklines, redacted stacktrace inspection, and one-click jump to the sample Trace Waterfall. A resolved issue that recurs automatically reopens as a regression. Both `owner`/`eng` and `qa` can triage status/assignee; `owner`/`eng` can delete issues.
- **Exact spike alerting**: `error_issue_buckets_1m` tracks per-minute counts alongside hourly buckets so sub-hour `error_spike` alerts rank top issues accurately over the configured minute window.

## Programmable hooks, alerts and log correlation {#hooks-alerts}

### Low-frequency `berth-moe` (`moejs`) hooks

When the optional JavaScript extensions plugin (`berth-moe`) is enabled, an organization **owner** can attach project `ScriptVersion` IDs (`jsv_*`, created under **Scripts** with kind `otel_sampling`, `otel_alert`, or `otel_error_group`) in a service's OTel settings. Hooks are stateless and synchronous, never run on the per-span hot path, and fall back cleanly to built-in defaults on timeout or error:

| Hook | Trigger | Input fields | Output (host-clamped) |
|---|---|---|---|
| `otel_sampling` | Control loop every `60 s` (`3 m` override TTL) | `service_id`, `environment_kind`, `recent_deployment_age_sec`, `rpm`, `error_rate`, `p95_ms`, `current_ratio` | `{traces_sampler_ratio?, slow_threshold_ms?, store_normal_ratio?}` (`ratios` `[0,1]`, `slow_threshold_ms` `[50,60000]`) |
| `otel_alert` | OTel alert firing/resolving transition | `event`, `service`, `environment`, `operation`, `error_rate`, `p95_ms`, `rpm`, `sample_trace_id`, `sample_error_type`, `sample_error_message`, `default_title`, `default_message` | `{suppress?, severity?, title?, message?, tags?}` |
| `otel_error_group` | New error patterns (LRU cached, ≤ `10/min/service`) | `service`, `operation`, `http_status`, `error_type`, `error_message_prefix` | `{fingerprint, label?}` |

### OTel & Error Tracking alert rules

Five built-in service-scoped alert kinds are available (off by default, configurable org-wide or per project/service/environment):

| Kind | Notification event | Default threshold | Window | Min requests |
|---|---|---|---|---|
| `otel_error_rate` | `service.otel_error_rate` | `5%` (`0.1–100%`) | `300 s` (`60–3600 s`) | `20` |
| `otel_p95_latency` | `service.otel_p95_latency` | `1000 ms` (`50–60000 ms`) | `300 s` (`60–3600 s`) | `20` |
| `otel_dropped` | `service.otel_dropped` | `10` dropped/rate-limited (`1–1,000,000`) | `300 s` (`60–3600 s`) | — |
| `error_new` | `service.error_new` | New or regressed error issue | `300 s` (`60–86400 s`) | — |
| `error_spike` | `service.error_spike` | `50` error events (`1–1,000,000`) | `300 s` (`60–3600 s`) | — |

### Log-trace correlation

Berth's OTLP log drain extracts W3C `trace_id` (32 hex chars) and `span_id` (16 hex chars) from JSON (`trace_id`, `traceId`, `trace.id`) and logfmt log lines. In the Span Waterfall drawer, clicking **Open logs** jumps directly to the service's runtime log search pre-filtered to that `trace_id`.

## `berth.json`, Compose and portable export {#berth-json}

Repositories can declare service OTel defaults in `berth.json` — and Docker Compose imports support the same fields under a service's `x-berth-otel` extension (also preserved in [org export](/docs/commands/org-export) and [org import](/docs/commands/org-import)):

```json
{
  "otel": {
    "mode": "on",
    "service_name": "checkout",
    "protocol": "http/protobuf",
    "traces_sampler_ratio": 0.5,
    "slow_threshold_ms": 300,
    "store_normal_ratio": 0.2,
    "signals": ["traces", "metrics", "logs"],
    "include_previews": false,
    "edge_tracing": false
  }
}
```

For security, `sampling_script`, `alert_script`, and `error_group_script` are rejected in `berth.json` (and Compose `x-berth-otel`) and must be configured in Berth service settings by an organization owner using project `ScriptVersion` IDs (`jsv_*`).

## CLI and MCP commands {#cli-mcp}

All OTel inspection and management routes are available in the CLI and over MCP (destination header secrets are redacted over MCP, and `platform` commands require `berth mcp --enable-high-risk` locally):

```bash
# Enable the platform plugin (platform admin)
berth platform otel-set --enabled=true --cpu-limit 1 --memory-limit-mb 128 --retention-days 90 --max-storage-mb-per-org 100

# Enable the project capability and tune a service
berth capability set --project prj_example --capability otel --enabled=true
berth service update --service svc_example --otel-mode on --otel-slow-ms 300 --otel-edge-tracing=true

# Inspect RED metrics, traces, service map, and effective OTEL_* env preview
berth otel overview --project prj_example
berth otel service-map --project prj_example --range 1h
berth otel red --service svc_example --range 1h
berth otel traces --service svc_example --status error --range 24h
berth otel trace --trace 0123456789abcdef0123456789abcdef
berth otel env-preview --service svc_example

# Inspect and triage grouped error issues
berth otel errors --service svc_example --status open
berth otel error --issue err_example
berth otel error-update --issue err_example --status resolved

# Manage organization export destinations
berth otel-destinations list
berth otel-destinations test --destination otd_example
```

See the command pages for [platform otel](/docs/commands/platform-otel), [otel overview](/docs/commands/otel-overview), [otel service-map](/docs/commands/otel-service-map), [otel red](/docs/commands/otel-red), [otel traces](/docs/commands/otel-traces), [otel trace](/docs/commands/otel-trace), [otel errors](/docs/commands/otel-errors), [otel error](/docs/commands/otel-error), [otel error-update](/docs/commands/otel-error-update), [otel env-preview](/docs/commands/otel-env-preview), and [otel-destinations list](/docs/commands/otel-destinations-list).
