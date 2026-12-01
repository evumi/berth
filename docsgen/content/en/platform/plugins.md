---
nav: Platform plugins
summary: The four optional platform plugins at /o/$org/plugins, shared pluginhost signing and Linux CLONE_NEWNET/chroot/cgroup v2 isolation
---
# Platform plugins

Platform administrators manage Berth's four optional plugins from one page: `/o/$org/plugins`. Every plugin is disabled by default so unused capabilities add zero background binaries, processes, or idle memory.

## The four plugins {#catalog}

| Plugin | URL query | Binary / module | Target nodes | Purpose |
|---|---|---|---|---|
| **Firewall (WAF)** | `?plugin=waf` | `berth-waf` (Coraza v3.8.1 + OWASP CRS v4.25.0) | Ingress | HTTP request inspection (phases 1–2), optional response phase 3, rate limits, IP rules, per-project exclusions and event logs |
| **JavaScript extensions** | `?plugin=scripts` | `berth-moe` (MoeJS v0.1.0) | Ingress | Synchronous sandboxed JS hooks (`request`, `deploy`, `webhook`, `notification`, and low-frequency OTel hooks) |
| **Geographic routing** | `?plugin=geo` | `geoplugin` (DB-IP country lite `.mmdb` mmap in Edge) | Ingress | Country lookup (`X-Berth-Client-Country`) and post-ingress region preference for opted-in public stateless HTTP services |
| **OpenTelemetry** | `?plugin=otel` | `berth-otel` (OTLP engine) | Worker and ingress | Bridge OTLP ingestion, redaction, 1m RED histograms, smart trace retention, per-org SQLite storage, and optional OTLP export |

## Signed distribution and shared isolation (`pluginhost`) {#isolation}

The three executable plugins (`berth-waf`, `berth-moe`, and `berth-otel`) are shipped as separate official Linux `amd64` / `arm64` release artifacts — none of their engines are linked into `berth-panel` or `berth-agent`. Shared panel and agent infrastructure (`internal/panel/pluginhost` and `internal/agent/pluginhost`) enforces the same supply-chain and runtime boundary across them:

1. **Signed release staging**: when enabled, `berth-panel` downloads `SHA256SUMS` and `SHA256SUMS.minisig` for the matching release tag, verifies the minisign signature against the pinned release public key, checks the binary's SHA-256 (max `64 MiB`), caches it under `<DataDir>/plugins/<name>/<version>/berth-<name>-linux-<arch>`, and serves it at `/downloads/plugins/<version>/berth-waf-linux-<arch>` for `berth-waf` and `/downloads/<name>/<version>/<binary>` for `berth-moe` and `berth-otel` with `Cache-Control: public, max-age=31536000, immutable`.
2. **Agent verification**: root Linux agents verify the version matches the running agent, download with redirects and cookies disabled, check SHA-256 atomically, and install the executable `0555`. When disabled, supervision loops sleep with no idle timers.
3. **Linux sandbox**: each binary plugin runs as an unprivileged child process (`UID/GID 65534`, empty supplementary groups) inside a minimal `chroot` with:
   - `CLONE_NEWNET | CLONE_NEWPID | CLONE_NEWIPC | CLONE_NEWNS` (zero network interfaces, private PID/IPC/mount namespaces)
   - `Pdeathsig: SIGKILL` (exits immediately if the agent exits)
   - `cgroup v2` containment under `/sys/fs/cgroup/berth-<name>` (`pids.max = 64`, `memory.max` from configured MiB limit) plus `GOMAXPROCS`, `GOMEMLIMIT`, and RSS supervision
   - Private `0600` Unix domain socket inherited as `--listen-fd 3` (and for `berth-otel`, a second pre-connected Unix socket `--egress-fd 4` to `berth-agent`'s outbound relay so credentials never enter the sandbox)

## Firewall: Coraza WAF (`berth-waf`) {#waf}

- Runs Coraza + OWASP CRS on ingress nodes; Edge sends request phases 1–2 (and optional response status/header phase 3) over the private Unix socket and replays the buffered request body (default `128 KiB` prefix) to the upstream app.
- Default visitor IP handling detects direct and verified Cloudflare traffic automatically; custom reverse proxies can be configured with explicit headers and trusted CIDRs.
- Each project controls production and preview policies independently (`enabled`, `mode` log/block, `paranoia`, `fail_mode`, `response_headers`, and CRS rule exclusions).
- CLI: [platform waf](/docs/commands/platform-waf), [platform waf-set](/docs/commands/platform-waf-set), [platform waf-reinstall](/docs/commands/platform-waf-reinstall), [waf get](/docs/commands/waf-get), [waf set](/docs/commands/waf-set), [waf events](/docs/commands/waf-events).

## JavaScript extensions: MoeJS (`berth-moe`) {#moe}

- Executes immutable, versioned JS scripts exporting `default function(input)` with no host I/O, network, timers, `eval`, or `Function` constructor. Source is capped at `64 KiB`, input `128 KiB`, output `32 KiB`, approximate VM memory `16 MiB`, and execution `250 ms` (`50 ms` for edge request rules).
- Supports five hook families:
  - **Request rules** (`request`, per project): run after preview gate and WAF to `allow`, `log`, `block` (403), `redirect` (root-relative), or `respond` (4xx/5xx plain text).
  - **Deployment admission** (`deploy`, per project): allow or deny deploys before image resolution or builds.
  - **Inbound webhook converters** (`webhook`, per project): transform signed `POST /script-webhooks/{org}/{webhook}` payloads into `{event: "deploy", ref, commit}` or `{event: "ignore"}`.
  - **Notification templates** (`notification`, per org): customize plain-text titles and messages across notification channels, falling back to built-in text on error.
  - **Low-frequency OTel hooks** (`otel_sampling`, `otel_alert`, `otel_error_group`, per service): dynamic sampling overrides, alert enrichment/suppression, and custom error grouping without touching the per-span hot path.
- CLI: [platform moe](/docs/commands/platform-moe), [platform moe-set](/docs/commands/platform-moe-set), [script list](/docs/commands/script-list), [script create](/docs/commands/script-create), [script bind](/docs/commands/script-bind), [script test](/docs/commands/script-test).

## Geographic routing: GeoIP (`geoplugin`) {#geo}

- Unlike the three binary plugins, `geoplugin` is a data-backed module inside ingress Edge with no separate process or IPC hop.
- Agents download the monthly `dbip-country-lite-YYYY-MM.mmdb.gz` database (checksum-verified against the pinned release baseline, refreshed every `24 h`) and share one read-only memory-mapped lookup table across all opted-in services.
- Populates `X-Berth-Client-Country` (when not already provided by a verified Cloudflare peer) and selects preferred backend regions after a request reaches ingress.
- CLI: [platform geo](/docs/commands/platform-geo), [platform geo-set](/docs/commands/platform-geo-set), [service geo](/docs/commands/service-geo), [service geo-set](/docs/commands/service-geo-set).

## OpenTelemetry (`berth-otel`) {#otel}

- Runs on worker and ingress nodes with dual Unix sockets (`--listen-fd 3` + `--egress-fd 4`) to ingest bridge OTLP traffic, redact secrets, aggregate 1-minute RED histograms, retain error/slow/sampled traces, and optionally forward to external OTLP endpoints or in-Berth OTel services.
- Full architecture, 4-tier UI workflow, per-org SQLite storage, and SDK setup are covered in the [OpenTelemetry (OTel) guide](/docs/platform/otel).
- CLI: [platform otel](/docs/commands/platform-otel), [platform otel-set](/docs/commands/platform-otel-set).
