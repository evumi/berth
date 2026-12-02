---
nav: Architecture
summary: Berth's system blueprint, four core engineering trade-offs, end-to-end request/deploy/telemetry journeys, port & socket matrix, and security boundaries.
---

# Architecture

Most self-hosted PaaS tools fall into one of two extremes: a thin SSH wrapper over `docker compose`, or a full Kubernetes stack (etcd + CNI + CSI + ingress controllers) that consumes gigabytes of RAM before serving a single user request. Berth takes a third path: **a tiny set of cooperating Go processes that deliver multi-tenant isolation, multi-node scheduling, zero-downtime upgrades, and kernel-sandboxed workloads by default**.

- **Single Go control plane (`berth-panel`)**: embeds the pre-compressed SPA, `/api/v1` REST API, deployment scheduler, ACME issuer, and alert engine in one binary (~**40 MiB** steady RSS, zero etcd, zero external message brokers).
- **Agent-dialed runtime (`berth-agent`) + persistent `dataplane` + on-demand `berth-builder`**: worker nodes never expose public management ports, restarting or upgrading the agent never drops live application connections, and the BuildKit/Railpack/Git stack lives in `berth-builder` (0 B RAM when idle).
- **Air-gapped node plugins (`berth-waf`, `berth-moe`, `berth-otel`)**: shipped as signed opt-in binaries locked inside network-less Linux sandboxes, communicating exclusively over inherited Unix socket file descriptors.

## System architecture blueprint {#overview}

Click **Expand** in the top-right corner of the diagram to inspect every layer, component, and protocol full-screen.

```diagram:berth-architecture
Client  : Web SPA (TanStack Start / React 19 / Live Logs & TTY / OTel Waterfall) · CLI / Git (berth CLI / GitHub App / Compose / PR Previews) · MCP / API (MCP Server / OAuth 2.1 / REST /api/v1 / llms.txt)
Ingress : Traefik v3 (ACME TLS / SNI) · Berth Edge (X-Berth-Id / traceparent) · WAF & Policy (berth-waf / Preview Gate) · Auth & RBAC (Session / OAuth / PAT) · Atomic Routing (Cache / RUM / Multi-Node)
Service : [Left Pillar: Observability & Security (berth-otel / berth-waf / Redactor / Audit & Alerts)] | [Core Stack: berth-panel -> berth-agent+buildkitd+dataplane -> Platform Capabilities -> Data Access & EgressRelay] | [Right Pillar: Mesh & Plugins (Headscale / Registry:2 / pluginhost / cgroup v2 / Handoff)]
Data    : berth.db (State DB) · Per-Org OTel DBs · Valkey KV · S3 Storage · Registry:2 · Managed DBs (PG/MySQL/Redis/Mongo) | Telemetry / Security / Governance pipelines
```

## Four core engineering trade-offs {#design-choices}

### 1. Single-binary panel + SQLite WAL / PostgreSQL
Distributed control planes introduce etcd quorum management and split-brain upgrade hazards. Berth compiles the REST API, embedded SPA, scheduler, and alert engine into one `berth-panel` binary backed by SQLite WAL (or PostgreSQL), with an optional `handoff-proxy` that queues traffic during single-writer handoffs. **Result**: runs comfortably on a 1 vCPU / 1 GiB host and scales cleanly to dozens of worker nodes with the exact same topology.

### 2. Agent-dialed mutual-TLS gRPC
Push-based control planes force operators to expose SSH or management ports on every worker node. In Berth, every node connects outbound over the Headscale WireGuard mesh (`100.64.0.0/10`) to Panel `:7001` via mutual-TLS gRPC. **Result**: zero public management ports on worker nodes, and deployment secrets travel strictly in memory over mTLS.

### 3. Decoupled `berth-agent` & `dataplane` processes
Bundling control orchestration with packet forwarding means every agent restart drops active VIP proxies, private DNS, and external database TLS sessions. Berth separates forwarding into a persistent `berth-dataplane.service` in the host netns receiving incremental updates over `dataplane.sock`. **Result**: restarting, upgrading, or recovering `berth-agent` causes zero dropped traffic.

### 4. Air-gapped plugin sandboxes (`pluginhost`)
Linking WAF rule engines, JS sandboxes, or OTLP decoders directly into the agent bloats resident memory and widens the attack surface. Berth ships `berth-waf`, `berth-moe`, and `berth-otel` as separately signed binaries launched under `chroot`, `UID 65534`, `CLONE_NEWNET`, and dedicated `cgroup v2`, talking solely over inherited Unix FDs. **Result**: zero overhead when disabled, and OOMs or hostile payloads trigger isolated plugin restarts without touching user apps.

## Three end-to-end journeys {#data-flows}

The fastest way to understand Berth is to follow three real flows across the stack:

### Journey 1: A public HTTPS request from browser to container

1. **TLS & dynamic routing (Traefik v3)**: Traefik runs on `network_mode: host` on every ingress node, handling public `80/443`, automatic ACME certificates, and SNI passthrough for Headscale DERP. Dynamic route files in `<DataDir>/traefik/dynamic/` are updated atomically by `berth-agent` (temp file + `rename`).
2. **Edge middleware & trace correlation (Berth Edge)**: requests pass through Berth Edge before hitting app containers:
   - Stamps `X-Berth-Request-Id` and `X-Berth-Id` (`<node-tag>::<deployment>::<rid>`; see [X-Berth Headers](/docs/apps/headers)).
   - When `edge_tracing` is enabled, injects/propagates W3C `traceparent`, echoes `X-Berth-Trace-Id`, and emits a verified Berth Edge root span linked to the request ID.
   - Evaluates response caching, zero-container `static` site `.site` bundles, preview-environment gates, WAF rules (over Unix socket to `berth-waf`), and first-party Browser RUM (`/_berth/otel/v1/traces`).
3. **Cross-node forwarding & sandboxed execution (`dataplane` → gVisor)**: when the target container sits on another worker node (or receives forwarded public L4 TCP traffic), traffic crosses the WireGuard mesh to the target `dataplane` VIP, enters the isolated environment bridge (`berth-<envID>`), and lands in the user container running under **gVisor (`runsc`)**.

### Journey 2: A Git push or PR preview from commit to zero-downtime switch

1. **Signed webhook & fork gate**: `berth-panel` verifies GitHub / GitLab / Gitea webhook signatures. **Fork PRs never auto-deploy**, and preview environments never implicitly inherit production variables.
2. **Per-org isolated BuildKit pools (`buildkitd`)**: builds schedule onto eligible builders using two physically separate container pools per organization:
   - Production pool: `berth-buildkit-<orgid>`;
   - Preview pool: `berth-buildkit-<orgid>.preview` (separate network and state volume so PR steps can neither read nor poison production caches).
   - Build secrets are mounted exclusively via **BuildKit Secret Mounts**, never passed as build args.
3. **Mesh registry & atomic cutover**: artifacts push to the control node's mesh-only `registry:2` (Panel CA TLS + htpasswd). The target worker pulls and starts the new container; once HTTP/gRPC/exec health checks pass, `berth-agent` atomically switches Traefik routes and drains old instances over `drain_seconds`.

### Journey 3: Telemetry & logs leaving a node with zero secret leakage

1. **Zero-config bridge ingest**: enabled containers automatically receive `OTEL_EXPORTER_OTLP_*` variables plus a per-instance HMAC token (`Bearer botel_...`), exporting to their environment bridge gateway on `:7300/v1/otel` (HTTP) or `:7303` (gRPC h2c).
2. **Dual Unix-socket air-gapped processing (`berth-otel`)**: `berth-agent` authenticates, rate-limits, and attaches verified `X-Berth-*` headers before forwarding raw bytes over `--listen-fd 3` (`otel.sock`) into the network-less `berth-otel` sandbox:
   - Strips client-spoofed `berth.*` attributes and locks verified platform identity;
   - Runs `redact.Redactor` across plain, base64, URL-encoded, and numeric secret matches;
   - Aggregates 1-minute 40-bucket RED histograms and retains 100% of error and slow traces.
3. **Dual isolated exits**:
   - **Built-in storage**: compact RED buckets, retained trace envelopes, and fingerprinted error issues stream over mTLS gRPC to `berth-panel` and land in physically separated per-org databases at `<DataDir>/otel/<org-slug>/{traces,metrics,errors}.db`;
   - **Optional forwarding**: redacted, compressed OTLP payloads return over `--egress-fd 4` (`otel-egress.sock`) to `berth-agent`'s `EgressRelay`, which injects destination API keys strictly in RAM and enforces `PublicGuard` / `DialDeny` before forwarding to Axiom, Datadog, Grafana, or Jaeger (see [OpenTelemetry (OTel)](/docs/platform/otel)).

## Ports, sockets & storage topology {#ports-storage}

| Channel | Scope & Auth | Purpose |
|---|---|---|
| `:80` / `:443` | Public Host Net · Auto ACME TLS / SNI | Traefik v3 app ingress, panel access, Headscale DERP passthrough |
| `:7000` | Loopback / `handoff-proxy` · Session / OAuth | `berth-panel` REST API, MCP Server, embedded SPA |
| `:7001` | WireGuard mesh · Mutual TLS (Panel CA) | Agent control stream, heartbeats, deploy secrets, OTel batches |
| `:8085` / UDP `3478` | Control / node mesh · WireGuard + API key | Headscale + `tailscaled` `100.64.0.0/10` encrypted mesh |
| `registry:2` | Control mesh IP only · CA TLS + htpasswd | Cross-node build artifact distribution |
| `:7300` | Env bridge gateway · Per-instance HMAC | Config gateway, D2 proxy, OTLP/HTTP (`/v1/otel`) |
| `:7301` / `:7302` | Env bridge gateway · Env credential check | Region-aware project Valkey KV / Queues / Alarms proxy |
| `:7303` | Env bridge gateway · Per-instance HMAC | OTLP/gRPC (h2c) ingest (configurable per platform) |
| Unix Socket FD | Host file perms · Zero-net namespace | `dataplane.sock` updates, on-demand `berth-builder` IPC, and `waf` / `moe` / `otel` sandboxes |
| SQLite / PG | Control `<DataDir>` · Panel process only | Primary `berth.db` and per-org isolated `otel/<org>/*.db` |

## Multi-tenancy & security boundaries {#security}

Every security invariant in Berth is enforced as a code-level contract rather than an operational convention:

| Threat Surface | Boundary | Code-Level Enforcement |
|---|---|---|
| Cross-tenant access | Org scoping | Every tenant query uses `Store.Org(orgID)` with `org_id = ?`; cross-org IDs return `404`; OTel DBs split per org |
| Container breakout | Kernel sandbox | User containers default to gVisor (`runsc`) when present; host mounts, engine sockets, and `--privileged` are forbidden |
| Command injection | Zero shell strings | No `sh -c` anywhere; moby API, BuildKit Go client, `go-git`, and strict `argv` slices for host tools |
| Secret exposure | Pre-egress mask | List APIs return `last4`; builds use BuildKit secret mounts; logs & OTel scrub secrets via `redact.Redactor` on-node |
| PR cache poisoning | Preview isolation | Fork PRs never auto-deploy; previews never inherit prod vars; separate `.preview` build pools & org HMAC cache keys |
| Outbound SSRF | IP guards | Outbound relays enforce `PublicGuard` + `DialDeny` on resolved IPs; same-org service targets route over private mesh |

## Engines & further reading {#next}

- **Docker & Rootful Podman 6.0+**: `internal/agent/engine` abstracts container lifecycle, host firewall chains (Docker `DOCKER-USER` vs Podman `mangle/FORWARD`), log drivers, and `runsc` registration transparently. See [Podman Engine & Node Storage](/docs/platform/podman).
- **Isolated node plugins**: see [Platform Plugins](/docs/platform/plugins) for signed bundle delivery, resource quotas, and cgroup v2 isolation across `berth-waf`, `berth-moe`, and `berth-otel`.
- **Built-in observability**: see [OpenTelemetry (OTel)](/docs/platform/otel) for RED histograms, cross-node trace waterfalls, Request-ID correlation, and OTLP forwarding.
