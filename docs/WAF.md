# Optional Coraza WAF

Berth's firewall uses a separately distributed `berth-waf` executable containing Coraza
v3.8.1 and OWASP CRS v4.25.0. The panel stores policy and matching events in SQLite.
The engine is not imported by `berth-agent` or `berth-panel`. The platform switch is off
by default. Existing nodes need an agent update supporting `Hello.waf`, but do not need
to rerun install.sh or create a system user.

## Request and response flow

```mermaid
flowchart LR
    Client[Visitor] --> CF[Cloudflare, when used]
    Client --> T
    CF --> T[Traefik TLS termination]
    T --> E[Berth Edge: preview gate]
    E --> App[Application]
    E <-->|Private Unix socket: request phases 1/2| W[Coraza + CRS plugin]
    App --> R[Edge: response headers]
    R <-->|Optional phase 3| W
    R --> Client
```

WAF is an inspection side process, not the upstream forwarding proxy. Edge checks preview
authentication before WAF. It inspects method, URI, headers and a bounded prefix of the
request body, then replays the complete body to the application. Body limits default to
128 KiB; the effective limit is the smaller of the project and platform limits. Oversized
bodies are inspected partially, not rejected solely for their size. An actual request-body
read error returns 408 because the request cannot safely be replayed after a failed read.
Only actual 101 switching-protocol responses skip response inspection. A client-supplied
Upgrade header does not bypass request-body or ordinary response inspection. Platform wake pages and
Berth's own edge endpoints are not inspected.

Each environment can separately enable `response_headers` (default false). Edge calls
Coraza phase 3 inside `ReverseProxy.ModifyResponse`, before stripping backend headers,
injecting the toolbar or writing headers to the visitor. A blocking verdict produces the
Berth 403 page; unavailable inspection follows the effective fail mode. Response bodies
are never buffered or inspected, including SSE streams. Consequently this does not detect
SQL errors or stack traces that occur only in response bodies. CRS status/header rules
are used; the phase-3 outbound anomaly threshold is 4. For example CRS 950100 at PL2
matches a 5xx response status. Phase 4 is not implemented.

Phase 3 retains the original Coraza transaction, keyed by an edge-generated random
256-bit token and profile ID. There are at most 128 retained transactions per process,
with a ten-minute crash-cleanup lease and a one-minute reap timer. The edge releases a
transaction when the proxy finishes, errors or is cancelled. A response consumes it once;
configuration replacement leaves existing transactions intact. A response after the lease
expires is explicitly unavailable and follows fail_mode. Long responses are not cut off
at the request inspection timeout; each inspection call gets its own timeout.

## Enabling and effective policy

1. A platform administrator enables WAF under Plugins → Firewall.
2. The panel verifies and stages the signed artifact for each supported ingress node.
3. The agent starts the isolated plugin. Its state appears in the platform view.
4. A project member enables production or previews in project preview settings. First
   enablement forces log mode. Review matching events before choosing block mode.

Platform settings include maximum paranoia (default 2, range 1–4), permission to block,
default fail_mode, inspection timeout (10–500 ms, default 50), body cap (0–1024 KiB),
CPU parallelism, memory budget, retention and visitor-IP policy. Production and previews
have independent enabled/mode/paranoia/fail_mode/response_headers settings. `inherit`
uses the platform failure policy. Effective paranoia is capped by the platform maximum.

The fail policy applies during download, startup, crashes, configuration failure, queue
saturation, timeout and missing response transactions. `open` permits the request or
response; `closed` returns 503. Older agents without an explicit WAF capability get a
static 503 route for closed policies, never an unknown field that silently bypasses them.
Open policies on an old agent cannot inspect traffic. Turning the platform off removes
WAF policy from routes and asynchronously stops/removes node plugin runtime files while
retaining project settings and historical events.

## Repository configuration

A member must explicitly enable `allow_repo_config` first. The live deployment's saved
job configuration supplies this section:

```json
{"waf":{"mode":"block","paranoia":2,"exclusions":[{"rule_id":941100,"path_prefix":"/api/posts","target":"ARGS:content"}]}}
```

Repository policy can request block mode or higher paranoia and add exclusions, subject
to platform caps. It cannot enable WAF for a disabled environment or change fail_mode or
response_headers. Fork preview repository policy is always ignored. Rollback follows the
restored live deployment's saved configuration. At most 200 effective exclusions apply,
with project exclusions first and repository additions using the remaining capacity.
Exclusions accept validated CRS IDs, optional literal path prefixes and a restricted
parameter/header/cookie target grammar. They are not arbitrary SecLang. Prefix matching
is literal prefix matching (e.g. `/api` also matches `/api2`).

## Distribution and lifecycle

Release CI builds `berth-waf-linux-amd64` and `berth-waf-linux-arm64` with CGO disabled.
They sit beside panel/agent assets in the same version directory at the configured R2
release root (default `https://releases.evumi.dev/berth`). They are signed through the
existing SHA256SUMS + minisign mechanism. Default installation tarballs exclude WAF.
The publisher accepts old releases without WAF, or a complete architecture pair; a partial
pair fails validation.

The panel verifies the signed manifest and binary SHA256 before serving a staged artifact
at `/downloads/plugins/{version}/berth-waf-linux-{arch}`. The mTLS agent stream carries
`SetWAFPlugin` with version, expected SHA256, URL and resource settings. The agent verifies
the checksum again and requires its own version to match. The panel currently requires
node and panel versions to match when enabling. Downloads reject redirects and are capped
at 64 MiB. Local protocol version 2 uses bounded HTTP/JSON on an inherited Unix listener
FD; `/hello`, `/configure`, `/inspect`, `/response` and `/release` are private endpoints.
There is no public WAF management port and no generic third-party plugin loader.

The supervisor persists desired state, restores it for the same agent version, retries
crashes with backoff and stops retrying after five failures until a new command/retry.
The reinstall API clears the panel's accepted-command cache and retries verification and
configuration; a cached artifact with the correct hash may be reused. Event ingestion runs
independently from artifact download/reconciliation.

## Isolation and resource limits

The ingress agent must run as root on Linux to establish isolation. The child drops to
numeric UID/GID 65534 with no supplementary groups, receives a minimal root-owned chroot,
new PID/network/IPC/mount namespaces and only the inherited Unix listener. No passwd
entry is needed. Environment variables are limited to GOMAXPROCS, GOMEMLIMIT and GODEBUG.
The child receives no Docker socket, credentials, mounted host files or raw engine log
sink. Failure to create isolation fails installation; there is no root fallback. This is
OS namespace/chroot isolation, not a syscall sandbox or a hard cgroup quota.

CPU parallelism and Go memory targets are soft controls. The supervisor samples RSS once
per second and terminates an over-budget process; this is reactive and does not guarantee
peak RSS. There is no measured memory/performance promise. Earlier standalone prototype
binary-size measurements were not measurements of the integrated agent delta. Actual
release binary sizes and runtime resource use must be measured on target Linux nodes.

Bounds: 32 active profiles, 200 exclusions/profile, 4 MiB local protocol messages, 32 edge
request buffers, engine concurrency derived from configured CPU (max 64), 128 retained
response transactions, 1000 queued node events, batches of 100 events. Profiles beyond
32 remain routed with failure policy and cannot inspect until capacity is available.

## Visitor IP and Cloudflare

Only a loopback Traefik connection can supply X-Forwarded-For. The rightmost address is
used as the original peer. The default **Direct / Cloudflare (automatic)** mode supports
both kinds of traffic at the same time. CF-Connecting-IP is accepted only when that
peer is within official Cloudflare ranges; other peers use their actual address. A direct client cannot gain trust by adding a
Cloudflare address to the left of the chain. Untrusted CF-Connecting-IP is removed before
forwarding on WAF-enabled domains. Custom mode supports a restricted IP header and
explicit trusted CIDRs, separately from automatic Cloudflare detection. Legacy saved
`direct` and `cloudflare` settings both resolve to automatic mode. The API and agent wire
value remains `cloudflare` for compatibility with existing agents; writes normalize legacy
`direct` to that value. Custom headers and ranges are preserved only in custom mode;
automatic mode always uses the official range list supplied by the panel. A proxy chain before Traefik must preserve the actual peer;
Traefik forwardedHeaders.insecure must not be enabled.

Built-in ranges seed startup; the panel fetches the Cloudflare IP API daily, persists a
validated last-known-good list and retains it on failure. Retry attempts are at most hourly.
Unit tests cover direct spoofing, forged left chain, IPv4, IPv6 and invalid headers. A real
Traefik/Cloudflare end-to-end deployment has not been exercised in this macOS environment.

## APIs and storage

All paths below are under `/api/v1`, use normal session/CSRF or scoped API authorization,
and return `Cache-Control: no-store`. Platform operations require platform admin; project
reads require membership and writes require member/owner. Project IDs are loaded through
the org store before collaborator availability checks, preserving cross-tenant 404s.

| Method | Path | Result |
|---|---|---|
| GET/PUT | `/platform/waf` | Settings, node status/counters, Cloudflare ranges |
| POST | `/platform/waf/reinstall` | 202 accepted; retry verified installation |
| GET/PUT | `/orgs/{org}/projects/{project}/waf` | Settings, platform limits, effective production/previews |
| POST | `.../waf/exclusions` | Add a validated exclusion |
| DELETE | `.../waf/exclusions/{exclusion}` | Remove exclusion |
| GET | `.../waf/events` | `{items,next}`; filters env, service, action, rule_id, request_id, before, limit (1–200) |
| GET | `.../waf/stats` | `{total,blocked,logged}` for retained project matching events |

SQLite migration 0053 adds `project_waf` and `waf_events`. Platform policy and Cloudflare
ranges use system_settings. All tenant methods are org-scoped with cross-tenant tests.
Retention runs every reconciliation cycle, defaults to seven days and caps retained rows
at 100,000 per organization. Matching events contain fixed CRS IDs, action, request ID,
host, method, client IP and scoped object IDs. No paths, parameter names, body values or
macro-expanded CRS messages are stored. The node discards raw engine stderr/stdout.

Node counters are agent-lifetime inspection attempts, block/log verdicts, timeouts, failures
and dropped events. Response-header verdicts also increment verdict/error counters, so
these are not unique-request totals. Project stats count retained matching events, not all
traffic; no hourly throughput, latency, rule-ranking or packet-tracing claim is made.

## Verification status

Targeted engine, edge, API, SQLite, routing, agentsrv, updates, repository parser and panel
command suites pass; engine/edge/supervisor/panel WAF race tests pass. Tests cover SQLi,
JSON XSS, log/block, scoped exclusions, body replay, missing plugin failure policy,
Cloudflare spoofing, old agents, live repository/rollback/fork selection, retained event
stats, tenant isolation and phase-3 status rules/cleanup. Publisher tests include optional
complete WAF pairs and partial-pair rejection. Linux amd64 plugin and isolation tests
cross-compile. `TestIsolationRuntime` requires a root Linux test machine and explicit
BERTH_WAF_TEST_BINARY; it exercises namespaces/UID and a NoNewPrivileges child, but was
not executed here. Cross-compilation is not runtime isolation proof. The unrelated agent
suite test `TestExternalPortGuardHostListener` failed on this macOS host and is not a WAF
verification success. Browser preview uses mock API fixtures, not a real node plugin.
