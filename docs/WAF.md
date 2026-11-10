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

Buffering the inspected body prefix uses its own, generous receive deadline, separate from the
(short, 10–500 ms) inspection timeout: the inspection timeout budgets only the engine call, not
however long the client takes to upload. A slow upload is still inspected, not rejected with 408,
as long as it arrives within the receive deadline. Because a slow client can therefore still
reach the engine, block-mode deployments should consider `fail_mode: closed` rather than relying
on the inspection timeout to bound upload time.

Limits that are enforced as verdicts, not as "unavailable" (which `fail_mode: open` would pass
on):

- **Arguments.** The engine inspects up to 4000 arguments per source (query, path, body). A
  request with more is refused by rule 999900 (headers phase) or 999901 (body phase), shown
  in events like any rule; an application that really sends more excludes it for a path. The
  rule set's recommended configuration kept the first 1000 and dropped the rest silently, so
  padding a request with harmless arguments hid the one that carried the attack.
- **URI over 16 KiB, method over 32 bytes, more than 100 header names.** Blocked in block
  mode and logged in log mode, whatever the fail mode.
- **A body cut at the body cap** is inspected in part and never refused for its size: the
  "request body failed to parse" rule (200002) is removed for that request, because a JSON
  document cut in the middle does not parse. The mark is set inside the engine; a header of
  that name from a client is dropped.

The inspection timeout is the budget of a request without a body; each KiB of inspected body
adds 6 ms to it (inspection costs 3 to 5 ms per KiB). With one fixed value a body padded to a
few KiB timed out, which fail-open passes uninspected and fail-closed refuses. Receiving the
body prefix does not hold an inspection slot: up to 256 requests may be buffering at once, and
a slot is taken only once the body is here.

Events wait on the node, in a queue of at most 1000, until a heartbeat hands them to the panel.
The queue and the counters (inspections, blocks, the per-hour blocks behind "blocked in the last
24 hours") are saved to `waf-state.json` in the agent's data directory every few seconds and
when the agent stops, and loaded when it starts: an agent restart (so every upgrade) keeps
them. Events that could not be sent because the stream ended go back to the front of the
queue. The panel stores an event with the time the node recorded when that is within the last
24 hours and not in the future, so events that waited through a panel restart keep the time
they happened.

Each environment can separately enable `response_headers` (default false). Edge calls
Coraza phase 3 inside `ReverseProxy.ModifyResponse`, before stripping backend headers,
injecting the toolbar or writing headers to the visitor. A blocking verdict produces the
Berth 403 page; unavailable inspection follows the effective fail mode. Response bodies
are never buffered or inspected, including SSE streams. Consequently this does not detect
SQL errors or stack traces that occur only in response bodies. CRS status/header rules
are used; the phase-3 outbound anomaly threshold is 4. For example CRS 950100 at PL2
matches a 5xx response status. Phase 4 is not implemented.

Phase 3 retains the original Coraza transaction, keyed by an edge-generated random
256-bit token and profile ID. The process retains at most half as many transactions as its
memory budget has MiB, at least 128 and at most 2048 (128 at the default 256 MiB, 512 at
1024 MiB); the engine reads the budget from `GOMEMLIMIT` and the agent computes the same
number, so the edge never sends the engine one more than it keeps. A retained transaction of
a request without a body is about 70 KiB; one with a large form body can be several MiB.
There is a ten-minute crash-cleanup lease and a one-minute reap timer. The edge takes a
transaction once the request body has arrived and releases it when the response headers
have been inspected (or the response is a 101, which is not inspected), or earlier when the
proxy errors or is cancelled: a WebSocket, a download or an event stream does not hold one
while it is open.

A request that finds every transaction taken follows the fail mode, and is counted:

- fail-closed: it is answered 503 before it is inspected or sent to the application;
- fail-open: its request is inspected and the verdict enforced as usual; only its response
  headers go uninspected.

`edge_waf_response_overflow_total` on the node's metrics page (EDGE-CACHE.md
"Observability") counts both, next to `edge_waf_response_transactions` and
`edge_waf_response_capacity`, and the agent logs a warning at most once a minute while it
happens. Raise the plugin's memory budget to raise the capacity. A response consumes a
transaction once;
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
independently from artifact download/reconciliation. The panel re-sends the command on every
agent reconnect (Hello), not only on an actual change; the agent only stops and restarts a
running plugin when the resent command materially differs (enablement, version, checksum or
resource limits) from what is already running, or a caller explicitly asks for a restart. A
healthy plugin is never torn down just because the same command arrived again.

`/configure` compiles every profile independently: one bad profile (or two different profiles
somehow claiming the same id) never keeps every other, perfectly good profile off the node. It
always answers with status 200, carrying any per-profile failures in the body
(`WAFPluginStatus.rejected_profiles`); only a request-level problem unrelated to any profile's
content (too many profiles, a cancelled request) is a non-200. The agent never restarts the
plugin process over a rejected profile — the process is fine, the data was bad, and restarting
would not fix that — only over an actually unreachable plugin (no HTTP answer at all).

## Isolation and resource limits

The ingress agent must run as root on Linux to establish isolation. The child drops to
numeric UID/GID 65534 with no supplementary groups, receives a minimal root-owned chroot,
new PID/network/IPC/mount namespaces and only the inherited Unix listener. No passwd
entry is needed. Environment variables are limited to GOMAXPROCS, GOMEMLIMIT and GODEBUG.
The child receives no Docker socket, credentials, mounted host files or raw engine log
sink. Failure to create isolation fails installation; there is no root fallback. This is
OS namespace/chroot isolation, not a syscall sandbox by itself, and the agent places it in
a cgroup only when the host actually has one to offer (below).

The plugin binary applies its own resource containment at startup, best-effort — a step
here failing (e.g. no CAP_SYS_RESOURCE to lower a limit further) never fails the plugin
itself: `PR_SET_NO_NEW_PRIVS`, `RLIMIT_NOFILE` (1024) and `RLIMIT_NPROC` (1024). RLIMIT_NPROC
is accounted per real UID host-wide, not per process, and UID 65534 is shared with every
application container that runs as `nobody` without user-namespace remapping, so it is only a
backstop against a fork bomb; the cgroup `pids.max` below is the real per-plugin cap.
`RLIMIT_AS` is a generous backstop against unbounded growth (a few GiB above the
configured memory budget, capped so a very large budget does not make it effectively
unlimited), not a memory budget: compiling the CRS ruleset alone needs on the order of
2 GiB of virtual address space before a single request is processed, far above the
platform's default 256 MiB memory budget, so a tight multiple of that budget would make
the plugin fail to start under the default configuration.

When the agent detects a writable cgroup v2 (unified) hierarchy at `/sys/fs/cgroup`, it
creates a `berth-waf` leaf cgroup, sets `pids.max` (64) and
`memory.max` (the configured memory budget) and places the child in it via
`SysProcAttr.UseCgroupFD`. Unlike RLIMIT_AS, `memory.max` bounds resident memory, so it is
not subject to the same virtual-address-space overhead and can track the configured budget
directly. Without a writable unified hierarchy, this step is skipped (logged once) and
containment falls back to the RLIMITs above and RSS sampling; this is not root-only by
itself, only creating/writing under `/sys/fs/cgroup` needs root in the agent's case.

CPU parallelism and Go memory targets are soft controls. The supervisor samples RSS once
per second and terminates an over-budget process; this is reactive and does not guarantee
peak RSS. There is no measured memory/performance promise. Earlier standalone prototype
binary-size measurements were not measurements of the integrated agent delta. Actual
release binary sizes and runtime resource use must be measured on target Linux nodes.

Bounds: 32 active profiles, 200 exclusions/profile, 4 MiB local protocol messages, engine
concurrency derived from configured CPU (2x, max 64), 128 retained response transactions,
1000 queued node events, drained up to 700 per heartbeat (comfortably under the panel's 1 MiB
Receive cap even at every bounded field's maximum; higher than that risked an under-drained
queue counting most block events as Dropped under sustained load, the previous batch size was
only 100). Profiles beyond 32 remain routed with
failure policy and cannot inspect until capacity is available; which ones is reported in
`WAFPluginStatus.dropped_profiles` (chosen deterministically: the 32 lowest profile id strings
are kept), so the platform view can say which hosts on a node are not actually inspected. Each
active profile is a separately compiled Coraza+CRS instance with its own memory footprint
(not shared across profiles); the platform's default 256 MiB memory budget is sized for one,
not 32, and actual memory use under many distinct profiles is not measured here — see
"Isolation and resource limits".

Edge admits as many concurrent inspections as the running plugin's slot count (the same 2x-CPU
figure, reported by the agent's plugin manager), defaulting to 32 before any plugin has started;
past that it rejects immediately (the request's failure policy applies). Within the engine
itself, a request that cannot get a slot the instant it arrives waits instead, bounded by its
own context's deadline (the inspection timeout), rather than failing instantly; a context with
no deadline still fails instantly, since there would be nothing to bound the wait by. The two
bounds together mean a brief burst above the engine's own concurrency queues briefly rather than
failing, while a sustained excess still fails fast at the edge instead of piling up unboundedly.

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

CF-Connecting-IP, True-Client-IP and Fastly-Client-IP already pass through each ingress
node's own Traefik untouched; only X-Forwarded-For and X-Real-IP need it to trust the
configured CIDRs, and `forwardedHeaders.trustedIPs` is static Traefik configuration. Saving a
custom-header policy with one of those two headers makes every ingress node recreate its
Traefik once, seconds of downtime on that node, to pick the new trusted CIDRs up; every other
mode needs no restart. The agent persists the derived set to
`<data dir>/agent/traefik-trusted-proxies` (one CIDR per line) and re-derives it on every
routes push; `scripts/install.sh` honours that file on a re-run so a reinstall does not drop
the trust.

Built-in ranges seed startup; the panel fetches the Cloudflare IP API daily, persists a
validated last-known-good list and retains it on failure. Retry attempts are at most hourly.
A fetched list that lost more than half its ranges compared to the current one is treated as
a bad or truncated fetch, not Cloudflare actually shedding that much of their network at once,
and is rejected the same way an invalid one is: the last-known-good list stays active. The
Cloudflare fetch itself has a short (10 s) deadline; the route refresh that follows a successful
fetch runs under its own, separate deadline, since pushing routes to every domain can legitimately
take longer than fetching one small JSON document. Unit tests cover direct spoofing, forged left
chain, IPv4, IPv6, invalid headers and a drastically shrunken fetch. A real Traefik/Cloudflare
end-to-end deployment has not been exercised in this macOS environment.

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
The panel bounds every one of those fields before it ever reaches storage (request ID and
client IP at 64 bytes, host at 253, matching Host's own DNS-length bound), not only the ones
that happened to need it for some other reason.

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
BERTH_WAF_TEST_BINARY; it exercises namespaces/UID, the plugin's own NoNewPrivs (read from
the isolated child's own `/proc/<pid>/status`, not the test harness) and, when the host
has one, cgroup placement, but was not executed here. The cgroup helper's own file-writing
logic and the RLIMIT_AS derivation are covered by non-root unit tests instead.
Cross-compilation is not runtime isolation proof. The unrelated agent suite test
`TestExternalPortGuardHostListener` failed on this macOS host and is not a WAF
verification success. Browser preview uses mock API fixtures, not a real node plugin.
