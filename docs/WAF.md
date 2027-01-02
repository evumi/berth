# Optional Coraza WAF

Berth's firewall uses a separately distributed `berth-waf` executable containing Coraza
v3.9.0 and OWASP CRS v4.30.0. The panel stores policy and matching events in SQLite.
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
authentication before WAF. It evaluates the project's custom rules first (see "Custom rules and
presets"). It then inspects method, URI, headers and a bounded prefix of the
request body, then replays the complete body to the application. Body limits default to
128 KiB; the effective limit is the smaller of the project and platform limits. Oversized
bodies are inspected partially, not rejected solely for their size. An actual request-body
read error returns 408 because the request cannot safely be replayed after a failed read.
Only actual 101 switching-protocol responses skip response inspection. A client-supplied
Upgrade header does not bypass request-body or ordinary response inspection. Platform wake pages and
Berth's own edge endpoints are not inspected.

Buffering the inspected body prefix uses its own, generous receive deadline, separate from the
(short, 10–500 ms) inspection timeout: the inspection timeout budgets the wait for a place and the
engine call ("Inspection time and why it runs out"), not however long the client takes to upload. A slow upload is still inspected, not rejected with 408,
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
(rounded up) adds 20 ms to it (an inspection takes ~3 ms per KiB of JSON on a slow shared 2 vCPU node at
paranoia level 1). With one fixed value a body padded to a few KiB timed out, which fail-open
passes uninspected and fail-closed refuses. Receiving the body prefix does not hold an inspection
slot: up to 256 requests may be buffering at once, 192 of them one organization's (past either
bound the request follows its fail mode and counts as `reason="buffering"`), and a slot is taken
only once the body is here.

Events wait on the node, in a queue of at most 1000, until a heartbeat hands them to the panel.
The queue and the counters (inspections, blocks, the per-hour blocks behind "blocked in the last
24 hours") are saved to `waf-state.json` in the agent's data directory every few seconds and
when the agent stops, and loaded when it starts: an agent restart (so every upgrade) keeps
them. **Merging:** an event is folded into the queued one with the same rule codes, client
address, host, environment, service and action when that one is less than 10 seconds older, and the
queued event's `count` goes up (it stands for `count` requests; `at`, `request_id` and `method` are
the first request's, and `count` is absent for a single request). Events of kind `protocol` are also
kept apart by method, route and content type; in any other merged event `route` and `content_type`
become `*` when the requests differ, and the other fields of "Event fields" are the first
request's. A scanner's burst is one event
per 10 seconds, so it neither fills the 1000-event queue nor pushes useful events out of the
organization's retained rows, and a merged event needs no queue room, so it is never counted as
`dropped`. Only events still on the node merge: what has been handed to the panel never changes.
The node's blocked and logged counters count every request, merged or not; the project stats
(`total`, `blocked`, `logged`) count retained **events**. Events that could not be sent because
the stream ended go back to the front of the queue. The panel stores an event with the time the node recorded when that is within the last
24 hours and not in the future, so events that waited through a panel restart keep the time
they happened.

### Event fields

Besides the rule codes, host, method, action and client address, an event says:

| Field | |
|---|---|
| `kind` | `protocol`: only method and content-type style rules (911xxx, 920xxx) matched; `rule`: only custom rules; `attack`: anything else. Filled in when events are read, from the matches. Protocol and custom hits together are `protocol` |
| `source`, `peer_ip` | Where `client_ip` comes from ("Where an address comes from") and the address that connected to the node |
| `route` | The path's shape, never the path: a segment that is not a plain word (letters, up to two digits at the end, a leading dot or an extension) is `:id`, as is one that follows a word like `users`, `invite` or `reset` or looks like a token, and at most six segments are kept, then `/...`. A recognition aid, not a guarantee: a secret made of ordinary words looks like a route |
| `content_type` | The media type without parameters; `invalid` when the header is not one, absent without a header |
| `request_id` | Berth's request ID; the application gets it as `X-Berth-Request-Id` |
| `client_request_id`, `trace_id` | The request's own `X-Request-Id` (1–64 of letters, digits and `._:-`) and the trace ID of its `traceparent`. The sender's word, for finding the request in the application's log, never evidence |

Events from older agents have none of `source`, `peer_ip`, `route`, `content_type` and the IDs. A
merged event stands for `count` requests: count rows and requests separately (`stats` gives both).

**Limit of the route's shape:** a segment made of letters only, such as a user name or a slug, reads
like a route's name and is kept. Do not put secrets or personal data in path segments.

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
5. Matching events are read per project (the project's WAF page) and, for platform administrators,
   across all organizations on the **Logs** tab of the platform firewall page (Plugins → Firewall).
   The tab lists events newest first, filters by action, organization and request ID, shows the
   organization, project, service and environment of each event, and a `×n` badge when the
   node merged several requests into one. It refreshes while the tab is visible. It reads
   `GET /platform/waf/events` (below) and shows what the project view shows: rule codes, host,
   method and client IP, never full paths or values ("Event fields").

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

## REST APIs: `api_compat`

With the CRS defaults, block mode answers 403 to every `PUT`, `PATCH` and `DELETE` (rule 911100
scores 5, the default threshold) and to request bodies other than form, multipart, XML, SOAP and
JSON (rule 920420). In log mode each such request is a noise event. The project setting
`api_compat` (`PUT .../waf`, default `false`, shared by production and previews) sets CRS's
`tx.allowed_methods` and `tx.allowed_request_content_type` before the rule set loads, from fixed
lists (see API.md); it is validated as a boolean, so no request text reaches the rules. It is off
by default and for projects saved earlier, so turning it on is a deliberate change of policy.
Everything else is unchanged: `TRACE`, `CONNECT`, unlisted content types and all attack rules
still apply to the new methods and types.

Limit: a body of a type the engine has no parser for is read as URL-encoded arguments, so a
multi-line `text/plain`, `application/octet-stream` or NDJSON body is also refused by rule
921150 (CR/LF in an argument name). `api_compat` does not lift that rule; a path that takes such
bodies adds an exclusion for 921150 with target `ARGS_NAMES`.

`internal/wafengine/coverage_test.go` runs real requests through the engine and is the record
of what CRS blocks at paranoia 1 (sqlmap and nikto user agents, `/.env`, `/.git/config`, backup
and dump files, path traversal, SQL injection, XSS, Log4Shell) and of the `api_compat` effect.
A CRS upgrade that changes a row fails it. Compiling a rule set is keyed by the profile fields
compilation reads (paranoia, threshold, body limit, response headers, `api_compat`, SSRF mode,
exclusions, API routes):
changing mode, fail mode, timeout or client-IP ranges reuses the compiled rules.

## API routes

`api_compat` widens the two allow-lists for the whole project. An API route widens them for one
route, and only those two: the methods of rule 911100 and the body content types of rule 920420.

```json
{"id":"wfa_…","enabled":true,"scope":"all","service_id":"svc_…","path":"/api/event",
 "match":"exact","methods":["POST"],"content_types":["text/plain"],"body":"json","note":"page views"}
```

| Field | |
|---|---|
| `scope` | `all` (default), `production`, `previews` |
| `service_id` | Only this service; empty is every service of the project |
| `path`, `match` | A literal path starting with `/`, without query, `//`, `..`, `\`, `%`, `;` or `"`; the trailing slash is dropped. `exact` (default) is that path, with or without a slash at the end; `segment` is also everything under it (`/api/event/1`, never `/api/event-other`), and not a path with `..`, `//`, `\` or `;`. The decoded path is compared, and a line break in it does not start a new one |
| `methods` | `GET HEAD POST PUT PATCH DELETE OPTIONS`, at least one; never `TRACE` or `CONNECT` |
| `content_types` | Up to 10 media types, without parameters. They count for the route's methods, and only when the request has exactly one `Content-Type` header |
| `body` | Empty (by `Content-Type`) or `json`: bodies of the listed types are parsed as JSON |

Up to 50 routes a project. The server hands out `id`. With `api_compat` on, a route adds to its
lists and takes nothing away.

**Why `body: "json"`.** `navigator.sendBeacon` and "simple" CORS requests send JSON as
`text/plain`, which has no parser: the engine reads it as a form, finds one argument with an odd name,
and what is inside the document is not inspected value by value. With `body: "json"` the JSON body
processor reads it, so attack rules see each value. That is also why a form, multipart or XML type
cannot be listed with `json`: those have a parser of their own, and reading them as JSON would hide
their content. A body on the route that is not JSON is treated like a broken `application/json`
body.

**What stays.** Every attack rule, including 921150 (CR/LF in an argument name, which only affects
bodies read as a form), the body limit, the charset rule (`text/plain; charset=utf-7` is still
refused), and both allow-lists on every other method and path. Custom rules are unaffected.
Repository configuration cannot add routes.

A route that names a service gives that service a rule set of its own, which costs the plugin's
memory once more and counts towards the 32 profiles of a node.

**Preview and observed.** `POST .../waf/api-routes/preview` says, without saving and without asking
the engine, whether the method and type of a request would pass and what allows it (`default`,
`api_compat` or a route's ID); `api_routes` in the body tries a list instead of the stored one.
`GET .../waf/api-routes/observed` groups the newest events that hit only protocol rules (up to 1000
per rule, 920420 and 911100) by service, environment, method, route and content type, busiest first,
at most 50, and marks those the settings now cover (`covered`). They are suggestions, not proof: a
scanner's requests look the same. A `route` containing `:id` or `/...` is a shape, not a path: use
`segment` with the part before it. A request that also matched an attack rule is not listed.

**Rollback.** Set `enabled` to `false` (or delete the route) and save. Rules are recompiled and the
route is as before within a route update. `api_compat` is a separate setting and behaves as before.

**Exclusions.** An exclusion's `path_prefix` may now carry `path_match`: `exact` or `segment`.
Absent (or `prefix`, which is stored as absent) keeps the literal prefix of older exclusions.

**Older agents** (no `Hello.waf_api_routes`) get the profile without routes and without exclusions
that have a `path_match`, which is stricter, never looser; `api_routes_warning` in the project WAF
response names them.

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
parameter/header/cookie target grammar. They are not arbitrary SecLang. Without `path_match`,
matching is literal prefix matching (e.g. `/api` also matches `/api2`); see "API routes" for `exact`
and `segment`.

## Custom rules and presets

CRS covers the attack signatures (SQL injection, XSS, traversal, scanners, restricted files).
Custom rules cover what it cannot express: probe paths of CMSs and admin tools, an IP allowlist
for an admin area, countries, user agents. They are data, not SecLang: a rule is a list of
structured conditions over **literal values**. There is no regular expression and no free text
that reaches a rule language, so a rule cannot cost unbounded time. Rules are judged by the
**edge in Go, before the request body is buffered and before the engine is asked**. A request a
rule blocks costs the engine nothing, editing a rule never recompiles CRS (rules are not part of
the profile ID and are removed from the profile sent to the plugin), and the rules hold when the
plugin is down: `fail_mode` only governs the engine, a blocking rule still blocks.

```json
{"id":"wfr_…","code":970001,"name":"WordPress probes","enabled":true,"action":"block","scope":"all",
 "conditions":[{"field":"path","op":"under","values":["/wp-admin"],"not":false}],
 "preset":{"id":"wordpress-probes","version":1}}
```

| Field | Operators | Values |
|---|---|---|
| `path` | `equals`, `under` (the path or anything below it: `/admin` matches `/admin` and `/admin/x`, not `/administrator`), `prefix`, `suffix`, `contains` | literals starting with `/` |
| `method` | `in` | `GET HEAD POST PUT PATCH DELETE OPTIONS TRACE CONNECT` |
| `user_agent` | `contains` (case-insensitive), `empty` | literals |
| `client_ip` | `in` | IP addresses or CIDRs |
| `country` | `in` | ISO 3166-1 alpha-2, upper case |

All conditions of a rule must hold; the values of one condition are alternatives; `not` negates
one condition. **Unknown is never blocked:** `client_ip` and `country` conditions are false when
the address cannot be parsed, the node has no country database, or the lookup finds nothing,
with or without `not`. Country rules need the geo database on the ingress nodes (platform
geographic routing, `geo_available` in the project WAF response); without it they never hit.

Paths are normalised before matching: percent-decoded twice, `\` read as `/`, `//`, `/./` and
`/../` collapsed, `;params` removed from each segment (Java servers ignore them), trailing slash
removed, lower-cased. A `prefix`, `suffix` or `contains` value ending in `/` matches as if the
request still had its trailing slash (`prefix /admin/` holds for `/admin`, `/admin/` and `/admin/x`,
not `/administrator`). Method values are compared upper-cased. A path with a NUL byte after decoding satisfies every path condition, so
such a request hits any rule whose other conditions hold. An application that gives `;` or
`%2f` a meaning of its own can still be addressed in a way a rule does not see; rules are a
filter in front of the application, not a substitute for its authorization.

`action` is `log` or `block`. A `block` rule blocks only in an environment in block mode on a
platform that allows blocking; otherwise it is logged. The response is the Berth 403 page
(`WAF_BLOCKED`), or the 429 page (`WAF_RATE_LIMITED`, with `Retry-After`) for a rate rule. Rules run in list order: log hits are collected and the first block hit ends the
walk. A request's rule hits and the engine's matches go out as **one event**, the rule codes first
(the engine's matches are cut so that at most 32 are reported). `scope` is `all`, `production` or
`previews`. Disabled rules are not sent to the edge.

**Codes.** Each rule has a code in 970000–979999, assigned by the panel, increasing per project
and **never reused** (`next_rule_code` only grows), so an old event never points at a different
rule. Events report this code in `matches[].rule_id`; the events API and its `rule_id` filter
already accept the range.

**Limits.** 50 rules per project; 10 conditions per rule; 100 values per condition; 128 bytes
per value; 100 bytes per name; 40 KiB for the rules as JSON. Rate: 1–10000 requests in
1–3600 seconds. All of a project's settings together (exclusions, rules, the platform's client IP
block) must marshal to at most 64 KiB per environment kind (`core.WAFMaxProfileBytes`, the size an
agent decodes): a save that would pass it is refused with 422, and a repository file's exclusions
are trimmed to fit. An agent that still cannot use a profile (a newer panel, a corrupt value)
follows the profile's own failure policy for that host: `fail_closed` hosts answer 503, others are
served without the WAF.

**Presets.** The catalogue is code (`internal/core/wafpresets.go`), versioned, identical in every
organization: `dotfile-probes`, `wordpress-probes`, `admin-tool-probes`, `backup-archive-probes`,
`framework-debug`, `script-clients`, `ai-crawlers`, `empty-user-agent`, `admin-allowlist`,
`ip-denylist`, `readonly-paths`, `country-block`, `country-allow` (rules judged at the edge),
`login-rate-limit`, `signup-rate-limit`, `api-rate-limit` (rate limits) and `rest-api-compat` (a
CRS setting). Applying a preset **copies** it into ordinary, editable rules that record
`preset.id` and `preset.version`; nothing follows the catalogue afterwards, because WAF rules
block traffic and a Berth upgrade must not change what a project blocks. When the catalogue holds
a newer version, the project WAF response lists it in `rule_updates` (rule id → latest version);
it is never applied automatically. No preset is applied automatically, and a preset applied to a
project in block mode may be applied with `action: "log"` first. Repository configuration
(`berth.json`) cannot add rules: a push must not be able to start refusing live traffic.

**Rate limiting.** A rule with `rate` (`requests` in `window_seconds`) counts only the requests
that match its conditions and hits once a client is over the limit; below it the rule does not
hit and the request is not an event. A `block` rule then answers 429 with `Retry-After`; a `log`
rule (or a `block` rule in an environment that is not in block mode) lets the request through
and records the hit, so a preset can be watched in log mode before it is turned to block. The
rule's order matters as for any rule: a block rule ahead of it that hits ends the walk first and
the request is not counted.

- **Per node.** Each ingress node counts for itself and nothing is shared between nodes or kept
  across an agent restart. A client that reaches every ingress node (round-robin DNS, geo
  routing, a failover) can therefore make up to `requests` × *the number of ingress nodes*
  requests per window; set the limit with that worst case in mind. Counting across nodes
  would need a shared store on the request path, which Berth does not have.
- **Client.** The address the edge resolved for the request, by the same rules as the WAF
  (Cloudflare and custom proxy trust; a header from an untrusted peer is ignored). IPv4 counts
  per address, IPv6 per /56 (a subscriber's allocation is a /64 to a /48; a /56 holder cannot
  multiply the limit by hopping /64s, a /48 holder still gets up to 256 counts), IPv4-mapped IPv6
  as the IPv4 address. With no usable address the
  request is never limited (everyone would share one count). Clients behind one address (an
  office, a mobile carrier's NAT) share a count.
- **Window.** A sliding window approximated from two fixed windows: the earlier window counts
  for the part of it that still lies inside the sliding one, so there is no burst at the window
  edge. The `requests`+1-th request is the first one refused. Refused requests are not counted,
  so a client that keeps trying is admitted again at the limit rate rather than locked out for
  as long as it keeps trying. `Retry-After` is the number of whole seconds after which a
  request would be admitted (at most twice the window).
- **State.** An in-memory table of 64 shards, one record per rule and client; the rule's limit
  and window are part of the key, so editing them starts a fresh count. It survives route-table
  updates. At most 100,000 clients per node; a full shard first drops records older than two
  windows, and if it is still full a client it has no record of is **let through** and counted
  in `edge_waf_rate_overflow_total` (fail-open, like the response-slot overflow: more addresses
  than that is a flood a per-client limit is not for). `edge_waf_rate_keys` is the number of
  clients being counted. A record is about 100 bytes, so a full table is on the order of 10 MiB.
- **Counters.** A request refused by a rate rule counts as a block on the node, like any
  rule block, and one hit by a log-mode rate rule as logged.

**Not available yet.** The `api_compat` setting is available; a build can still refuse a
feature it lacks (`core.WAFRateLimitSupported`, `core.WAFAPICompatSupported`) with 501
`not_implemented` and a reason, never storing a rule and then ignoring it.

**Agents.** `Hello.waf_rules` says an agent evaluates `rules`; `Hello.waf_rate_limit` says it
also counts requests for rules with `rate`. An agent with `waf_rules` and without
`waf_rate_limit` (a build between the two) skips rate rules, so the panel never sends them to it.
For an ingress node without `waf_rules` the panel sends the profile **without** its rules; for
one without `waf_rate_limit` it sends the profile without its rate rules. Either way it shows
`rules_unsupported` or `rate_unsupported` on the node's WAF status and `rules_warning` in the
project WAF response (for `rate_unsupported` only when the project has an enabled rate rule),
and answers the static 503 for a fail-closed host that carries rules (or rate rules) the node
cannot enforce: a weaker policy than configured is never silently enforced. This happens only
during a rolling upgrade.

**Privacy and audit.** Rules hold configuration, not secrets, but events still carry only the
rule code and the request's shape ("Event fields"), never a full path or value. Audit records (`project.waf.preset_apply`, `rule_add`,
`rule_update`, `rule_delete`, and `update` with the resulting modes and what changed) carry the
rule's shape (code, name, action, scope, `field:op:count` per condition) and never its values.

## Distribution and lifecycle

Release CI builds `berth-waf-linux-amd64` and `berth-waf-linux-arm64` with CGO disabled.
They sit beside panel/agent assets in the same version directory at the configured R2
release root (default `https://releases.evumi.dev/berth`). They are signed through the
existing SHA256SUMS + minisign mechanism. The publisher accepts old releases without WAF, or a
complete architecture pair; a partial pair fails validation.

**Bundled plugin (first choice).** The control-node release archive carries both plugins:
`berth_<version>_linux_<arch>/plugins/berth-waf-linux-amd64` and `…-arm64`, next to
`agent-binaries/`. `install.sh` (also with `--from-dir`, offline) extracts them, checks each
against SHA256SUMS like the panel and agent binaries, and installs them to
`<panel data dir>/plugins/bundled/<version>/berth-waf-linux-{amd64,arm64}` (one directory per
version, so a rollback finds its own; installs and self-updates keep only the running and the
new version). An archive without `plugins/` (older releases) still installs; the panel then
uses the release download below. The panel's self-update extracts and installs them the same
way, verifying them against the signed SHA256SUMS of the release it downloads.

Trust model: a bundled plugin has the same trust as the panel binary and the agent binaries it
ships with. Its integrity is established once, at install time (SHA256SUMS, plus the minisign
signature of SHA256SUMS with `--require-signature`, or the panel's own signature check on a
self-update); a local file replaced after that is as trusted as a replaced panel binary,
since both sit in the panel's data directory. The panel computes the digest of the bundled
file itself and hands that digest to the agents, which check the bytes they download against
it. The plugin only ever runs on ingress nodes, in the isolated sandbox below, never on the
control node.

**Staging order.** For a node at the panel's version the panel (1) stages the bundled plugin
of that version, if the file exists, with no network access; otherwise (2) fetches the signed
release metadata, `SHA256SUMS` and its signature from the release channel, verifies them and
downloads the plugin; otherwise (3) reports that there is none (below). A development or
candidate build, and an air-gapped panel, therefore get the CRS engine from the bundle.

**No plugin.** With neither a bundled plugin nor a signed release for the version
(`No WAF plugin is bundled with this panel and no signed release exists for version vX (a
development or candidate build?); custom rules still apply, the CRS engine does not run`) the
node is in the `rules_only` state: the edge enforces custom rules and rate rules itself, the
CRS engine does not run, nothing is a failure. Requests that pass the rules reach the engine
step, which has no engine: they are **not** counted as inspections or failures (the profile's
`fail_mode` still decides what happens to them: allow by default; reject refuses them with 503).
A release channel that cannot be reached is reported as that, not as a missing release.
A plugin the panel did ask for that crashes, times out or is not running counts failures as
before. Enabling the WAF still waits for a plugin before it promotes a node to ingress.

The panel verifies the signed manifest and binary SHA256 before serving a staged artifact
(and computes the SHA256 of a bundled one) at
`/downloads/plugins/{version}/berth-waf-linux-{arch}`. The mTLS agent stream carries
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

An edge table is published after its profiles are configured, so new routes wait for the
compilation, for at most 30 seconds. While it waits the agent asks `/hello` every second: a plugin
that leaves one unanswered for 5 seconds is stuck, not busy, so the agent gives up, publishes the
table (affected hosts follow their failure policy) and restarts the plugin. A plugin that is still
starting holds no routes: it gets the latest profiles before it goes into service. Backend health
checks never wait for the plugin.

## Isolation and resource limits

The ingress agent must run as root on Linux to establish isolation. The child drops to
numeric UID/GID 65534 with no supplementary groups, receives a minimal root-owned chroot,
new PID/network/IPC/mount namespaces and only the inherited Unix listener. No passwd
entry is needed. The chroot has no writable directory, so the plugin is built with
Coraza's `no_fs_access` tag: request bodies stay in memory (bounded by the body limit)
and are never written to disk. A plugin built without it cannot compile any profile there
(Coraza refuses a WAF whose temp directory is not writable), and the node reports
`compile failed: ...` for every profile. Environment variables are limited to GOMAXPROCS, GOMEMLIMIT and GODEBUG.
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
concurrency derived from configured CPU (`min(max(cpu,1)+1, 64)`, so CPU + 1), 128–2048 retained
response transactions (by memory budget),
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

Edge admits as many concurrent inspections as the running plugin has slots, and they wait in a
bounded queue above that ("Inspection time and why it runs out").

## Inspection time and why it runs out

**The same request again.** The edge remembers a verdict for a minute, by a hash of everything the
engine was shown (`internal/agent/edge/waf_verdicts.go`): a page many people open, or a flood that
repeats a request from many addresses, is inspected once a minute and costs 2 µs after that. Any
difference in the path, the query, a header or the body is another request. Only the numbers that
proxies add (`X-Forwarded-For`, `X-Request-Id`, `Cf-Ray`, ...) are left out, and only when they are
nothing but an address or a hexadecimal number. At most 32,768 requests are kept (3 MB). Blocked
requests still make events and count for bans. Not used with response header inspection, for which
the engine must know each request.

**Regular expressions.** CRS runs more than a hundred over every field, and nearly none match.
`@rx` first reads the value once with an automaton (`internal/wafengine/rx.go`) that decides whether
the pattern matches at all, and runs Go's regexp engine only when it does. The automaton decides the
same language: `TestRxAgreesWithRegexp` compares both over every pattern of CRS, and `FuzzRx` over
arbitrary ones. Its states are kept, at most 128 KiB a pattern; a text that needs more is read by
Go's engine.

**Fields once in a phase.** Coraza collects and transforms every field again for each rule. The copy
in `third_party/coraza` does it once in a phase; its README has the changes and how to update.

**Under load, only what can still finish.** A request that has waited for its place starts only if
the rest of its budget covers what requests of its size (address, headers and body) have been
taking in its organization (a moving average) and a quarter more (`internal/agent/edge/waf_cost.go`). Otherwise it ends at once as `queue_timeout`. The
engine used to start it, run out of time and throw the work away, and as Coraza does not stop, that
took the next one's time too: an engine at its CPU limit finished a sixth of what it began. A
request that did not wait is always inspected, so the average keeps learning.

**What remains.** When more arrives than the plugin's CPU can inspect, the excess still follows the
failure policy. Compare the plugin's CPU with its limit before raising anything: the limit, not the
machine, may be what is used up. Two hyperthreads of one core are not two cores.

**Places.** The engine inspects `min(max(cpu,1)+1, 64)` requests at once: one more than its CPU
limit. Inspecting is pure CPU work, so more at once finish no sooner; they share the CPU and reach
their deadlines together. The edge admits the same number (32 before a plugin has started).
Requests with 4 KiB or more of inspected body hold at most one place fewer than there are (at least
one), so a small request is not stuck behind large ones. Above that, requests wait in a queue of at
most 256, within their budget.

**Visitors take turns.** The queue serves one request of each client address (IPv6: each /64), then
the next of each. When it is full, the client with the most waiting gives up its newest. One address
that sends hundreds of requests at once therefore waits behind itself, not in front of everybody
else. Many addresses at once still share what there is: that is what rate limits and bans are for.

**How much a node takes.** Measured on one ingress node with 6 vCPU (3 cores with two threads each, Xeon at
2.8 GHz), four of them for the plugin, over HTTPS with kept connections from another machine; every
answer was a 200 or the 403 it should be:

| Requests | A second | Before¹ |
|---|---|---|
| from a blocked or banned address | 9,100 | not available |
| known from the last minute | 5,200 | 2,000 |
| new page requests, all rules | 2,400 | 1,500 |
| new attacks, all rules | 2,600 | 1,700 |
| 1 KB of JSON, all rules | 1,190 | 150, and 23 % not inspected |
| 3 KB of JSON, all rules | 640 | 1, and 99 % not inspected |

¹ The release before (Coraza 3.8.1, CRS 4.25), same machine, same settings.

While one address sent all it could over 400 connections, 40 requests a second of other visitors
were all answered, in 23 ms at the median; before, none was. With the same load from 40
addresses 79 % were: then a rate limit or bans have to help.

Roughly, one vCPU inspects 600 page requests or 300 JSON bodies of 1 KB a second, and passes on or
refuses 1,500 to 2,000. TLS and the ingress proxy, not the edge, are most of the second number.
Capacity grows with CPUs and with ingress nodes: 10,000 new page requests a second take about 25
vCPU in all, 10,000 refused ones about 7. An attack of 100,000 a second belongs in front of the
servers, at a CDN or the provider's filter.

**Budget.** The platform's inspection timeout (10–500 ms, default 50) plus 20 ms for each KiB of
inspected body, rounded up. It covers the wait in both queues, the call and the rules; not receiving
the body. The agent tells the engine what is left in the `X-Berth-Budget-Ms` header, so a request
waits for an engine slot and answers `engine_wait` instead of being dropped in silence.

**Abandoned inspections.** Coraza cannot be interrupted within a phase. When the budget ends or the
client leaves, the edge gives up at once, but the engine keeps the slot until the running phase
returns (it stops between the header phase and the body phase). That is what the next request's
`engine_wait` usually means. The engine reports `abandoned`, `abandoned_total`, `abandoned_ms` and
`abandoned_max_ms` in the node status.

**Outcomes.** Every inspection ends in one. Anything but `ok` and `partial` means there was no verdict, and the
request followed its failure policy, unless its client was gone.

| Outcome | Meaning | Counts as timeout |
|---|---|---|
| `ok` | A verdict | |
| `partial` | A verdict on the start of a body that is longer than the inspected limit. It is passed on like `ok`: refusing it would refuse every large upload. Raise the limit, or limit the size in the application | |
| `client_canceled` | The client left first; neither let through nor refused by the policy | |
| `buffer_full` | Too many bodies being received at once (256 a node, 192 an organization) | |
| `body_timeout` | The body did not arrive within the receive deadline (5 s); answered 408 whatever the policy | |
| `queue_full` | The edge queue is full, or (fail-closed) no response transaction is free | |
| `queue_timeout` | The budget ended waiting at the edge, or too little was left for the rules | yes |
| `engine_wait` | The budget ended waiting for an engine slot | yes |
| `engine_run` | The budget ended while the rules ran | yes |
| `reload` | The budget ended while the engine was compiling rules | yes |
| `rpc` | The engine's process did not answer | |
| `profile` | The engine has no rule set for the host | |
| `engine_error` | The engine refused the request | |
| `no_engine` | No engine on the node | |

A request a custom rule blocked never reaches the engine and is in none of these. `Timeouts` in the
node status no longer includes requests whose client left (`canceled`); older agents counted both.

**Metrics** (`/_berth/metrics`, node totals since the edge started, no service labels):
`edge_waf_outcomes_total{outcome}`, `edge_waf_uninspected_total{result="passed|refused"}`, the
histograms `edge_waf_wait_seconds`, `edge_waf_run_seconds` and `edge_waf_inspect_seconds`,
`edge_waf_bodies_total{size_le,timeout}`, `edge_waf_health_overflow_total`,
`edge_waf_queue_rejected_total{reason="full|timeout|buffering|canceled"}`, `edge_waf_in_flight`,
`edge_waf_capacity`, `edge_waf_queued`.

**By service, last hour.** `GET .../waf/health` gives requests, outcomes, timeouts, requests let
through and refused without inspection, p50/p95/p99 of wait, run and total time, body sizes with
their timeouts, and where addresses and gateway signatures came from, over all ingress nodes and per
node. The window is 12 slots of 5 minutes, held in the edge's memory (a restart forgets it) and
sent with the heartbeat. A node keeps 200 services apart and reports the 50 busiest, so on a very
busy node a quiet service can be missing. Quantiles are estimated from buckets; anything above
2.5 s reads as 2.5 s. `nodes_without_timings` lists connected ingress nodes with an older agent. The
platform view has the same summary per node (`timings`) and the engine's own account (`engine`).
Only counts are kept: no address, path, header or body.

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

## Where an address comes from

Every event and the health counters say which of six sources the client address has:

| `source` | The address is | Stands for one visitor |
|---|---|---|
| `direct` | The one that connected | yes |
| `cloudflare` | `CF-Connecting-IP` of a verified Cloudflare peer | yes |
| `forwarded` | The configured header of a trusted proxy | yes |
| `gateway` | Signed by the service's own gateway | yes |
| `shared` | One many visitors share: a Cloudflare Worker's request to another zone, or a Cloudflare or proxy range named as the visitor (such as WARP) | no |
| `proxy` | The proxy itself: it named no visitor | no |

Cloudflare sends `2a06:98c0:3600::103` as `CF-Connecting-IP` for a Worker's request to another zone,
the same for every Worker of every customer. Berth treats `2a06:98c0:3600::/48` as `shared`, also
when a gateway passes it on. Such a request is **inspected like any other** and is not exempt from
anything, but attack detection never scores or bans the address, and it cannot be IP-blocked (it is
in Cloudflare's ranges). Custom rules, including address conditions and rate limits, still see one
client: every Worker behind that address shares one count. To tell visitors apart, use a trusted
gateway.

## Trusted gateway

A proxy of the customer's own in front of a service (a Cloudflare Worker, for example) can say who
the visitor is, by signing it:

```
X-Berth-Gateway: k=<key id>,t=<unix seconds>,n=<nonce>,ip=<address>,v1=<hex HMAC-SHA256>
```

The signature covers these seven lines joined with `\n` (`core.WAFGatewayMessage`):

```
berth-gateway-v1
<t>
<nonce>
<ip, exactly as in the header>
<method>
<host, lower case, without port>
<path and query, exactly as sent>
```

so it cannot be moved to another address, request or host. The HMAC key is the text of the secret
(not hex-decoded). The nonce is 16–64 of letters, digits, `_` and `-`; the header is at most 512
bytes.

**Keys.** One per service and environment, made with `POST .../waf/gateway-keys` or
`berth waf gateway-key-create`, shown once as `<id>.<secret>` (split at the first dot), sealed with
the organization's key. Unlike event keys they never reach a container: the application could name
any visitor with one. Two can be valid at a time, for rotation: create the second, change the
gateway, delete the first.

**Verification** happens at the edge, once, before anything else: the header is taken off the request
(also on hosts without a key), so neither the WAF nor the application sees it. A verified address is
the client's for everything that follows: IP blocks, detection, custom rules, the WAF, and
`X-Berth-Client-IP` to the application. The signature must be within **1 minute** of the node's
clock and newer than the edge process.

**Anything else changes nothing.** A missing, malformed, out-of-date, wrongly signed, replayed or
unknown-key header leaves an ordinary request from the address that sent it; it is not refused for
it. Results are counted: `edge_waf_gateway_requests_total{result="verified|malformed|unknown_key|stale|bad_signature|replayed|full"}`,
and `gateway` in the health view.

**Replay.** Each node remembers the nonces it accepted in two generations of two minutes, at most
1,000,000 a node and 300,000 a key; only correctly signed requests take one. Beyond a bound (result
`full`, from about 1,250 requests a second of one key on one node) or for a signature older than the
edge process, the signature still says who the visitor is, and the address is used as such, but the
request is not scored for attack detection: it may be a repetition. The memory is the
node's own and is not shared: **another ingress node accepts the same signature once within the
minute.** Someone who can read a signed request off the wire between the gateway and Berth, which
TLS prevents, could replay that one request, for its method, host and path, once on each other node.

**Where it works.** On the domains of the key's service in the key's environment. A key puts them
behind Berth Edge, which alone can check and remove the header (detection alone does not). Ingress nodes with an older agent get no
keys and see the gateway's address.

## Rolling out API routes and gateway keys

Each step can be undone on its own. Do not go on while a step looks wrong.

| Step | Do | Check | Roll back |
|---|---|---|---|
| 1 | Upgrade the panel, then **every ingress node's agent** (agents come from the panel). Change no setting | Node status healthy; no `api_routes_warning`; `nodes_without_timings` empty; error rate and latency as before | The release rollback ([RECOVERY.md](RECOVERY.md)) |
| 2 | Leave environments in **log** with `fail_mode` **open** | Events now have `route`, `source` and `kind`; addresses are visitors, not proxies | Nothing to undo |
| 3 | Add one API route, from observed traffic, as narrow as it allows (one service, exact path); preview it first | `covered` is true; new protocol events for the route stop; attack events on it still appear | Switch the route off |
| 4 | Add a gateway key, change the gateway for previews first, then production | `verified` rises; `bad_signature`, `stale`, `unknown_key`, `replayed` and `full` stay at zero; events show `source: gateway` | Remove the header from the gateway, or delete the key: requests are served as before |
| 5 | Watch a representative period, including peaks | `timeouts` close to none and `total_ms` p95/p99 well under the budget; if not, see the outcome that dominates | Raise the plugin's CPU or lower the body limit; nothing was blocked |
| 6 | Only then, on the owner's decision, set **Block** for one environment at a time, previews first | No normal request among the blocked events | Set the mode back to log; it takes effect with the next route update |

Turn on bans only after step 6 has been quiet. A request the rules refuse counts against its address,
so text that merely looks like SQL or HTML, sent to three or more different routes from an address
many people share, can still ban all of them. Exclusions and API routes prevent it.

CRS 4.30 also refuses form bodies in a charset other than UTF-8, ISO-8859-1, ISO-8859-15,
Windows-1252 or US-ASCII (rule 200010), GBK for one. Look for it in the log before step 6.

Keeping `fail_mode: open` through step 6 means a slow or failed engine lets requests through
uninspected. Choosing `closed` is a separate decision: it turns every outcome above into a 503.

## APIs and storage

All paths below are under `/api/v1`, use normal session/CSRF or scoped API authorization,
and return `Cache-Control: no-store`. Platform operations require platform admin; project
reads require membership and writes require member/owner. Project IDs are loaded through
the org store before collaborator availability checks, preserving cross-tenant 404s.

| Method | Path | Result |
|---|---|---|
| GET/PUT | `/platform/waf` | Settings, node status/counters, Cloudflare ranges |
| POST | `/platform/waf/reinstall` | 202 accepted; retry verified installation |
| GET | `/platform/waf/events` | Platform admin: `{items,next}` across all organizations, newest first; filters action, org, request_id, before, limit (1–200); items add `org_name`, `project_name`, `service_name`, `environment_name` |
| GET/PUT | `/orgs/{org}/projects/{project}/waf` | Settings (with `rules`, `next_rule_code`, `api_compat`), platform limits, effective production/previews, `geo_available`, `rule_updates`, `rules_warning` |
| GET | `.../waf/presets` | The preset catalogue, with the rules each generates for its default parameters |
| POST | `.../waf/presets/{preset}/apply` | Copy a preset into rules (201 `{rules}`); 422 invalid parameters, 409 over 50 rules, 501 not available yet |
| POST/PATCH/DELETE | `.../waf/rules`, `.../waf/rules/{rule}` | Create, edit and delete one custom rule |
| POST | `.../waf/exclusions` | Add a validated exclusion |
| DELETE | `.../waf/exclusions/{exclusion}` | Remove exclusion |
| GET | `.../waf/events` | `{items,next}`; filters env, service, action, rule_id, request_id, before, limit (1–200) |
| GET | `.../waf/stats` | `{total,blocked,logged}` retained events, and `{blocked_requests,logged_requests}`: the requests they stand for |
| GET | `.../waf/detections` | Attack detection: `{items,next_before,nodes}` |
| POST | `.../waf/detections/{id}/release` | Lift a ban in force |
| GET/POST/DELETE | `.../waf/event-keys`, `.../waf/event-keys/{key}` | Keys of the application's security events; the value is only in the answer that creates one |
| GET/POST/DELETE | `.../waf/gateway-keys`, `.../waf/gateway-keys/{key}` | Keys of trusted gateways; the value is only in the answer that creates one |
| GET | `.../waf/health` | Inspection time and outcomes of the last hour by service |
| GET/POST | `.../waf/api-routes/observed`, `.../waf/api-routes/preview` | Candidates for API routes; try a request against the routes |

SQLite migration 0053 adds `project_waf` and `waf_events`. Custom rules are part of the `project_waf.settings` JSON (SQLite BLOB, Postgres BYTEA), so they need no migration: settings stored before them load with no rules and the first rule code. Rules are read and written only through `OrgStore.WAFSettings`, `PutWAFSettings` and `UpdateWAFSettings` (one transaction, so two writers cannot hand out the same code). Platform policy and Cloudflare
ranges use system_settings. Migration 0136 adds `waf_gateway_keys`; API routes are part of the
settings JSON. All tenant methods are org-scoped with cross-tenant tests.
Retention runs every reconciliation cycle, defaults to seven days and caps retained rows
at 100,000 per organization. Matching events contain fixed CRS IDs, action, request ID,
host, method, client IP, scoped object IDs and the fields of "Event fields". No full paths, queries,
parameter names, header or body values or macro-expanded CRS messages are stored. The node discards raw engine stderr/stdout.
The platform events list shows the same fields, read organization by organization through the org-scoped store, with the names that place each event; its cursor is the last event ID.
The panel bounds every one of those fields before it ever reaches storage (request ID and
client IP at 64 bytes, host at 253, matching Host's own DNS-length bound), not only the ones
that happened to need it for some other reason.

`edge_waf_rate_keys` and `edge_waf_rate_overflow_total` on the node's metrics page report the
rate limiter (above).

## Attack detection

Rules and CRS judge one request. Attack detection judges a **client over time**: someone who walks
through keys, routes and paid features at three requests a minute never meets a rate limit and
never sends a signature. Each ingress node scores the clients of an environment in Go
(`internal/agent/edge/detect.go`), and moves them through three levels. It needs neither the
platform WAF nor the CRS plugin, and it never edits the custom rules.

| Level | Default score | `observe` mode (the default) | `enforce` mode |
|---|---|---|---|
| observe | 30 | recorded | recorded |
| limit | 60 | recorded | the client keeps 30 requests a minute, the rest get `429` with `Retry-After` |
| ban | 100 | recorded | `403` with `Retry-After` until the ban ends |

Every environment starts in `observe`, also after an upgrade: **nothing is refused until someone
chooses `enforce`**. Programs get the edge's JSON error (`WAF_RATE_LIMITED`, `WAF_BLOCKED`), never a
browser challenge. Attack Mode stays a separate, manual setting; a banned client is refused before
its challenge, so solving it is no way around a ban.

### What counts

| Signal | Points each | At most | |
|---|---|---|---|
| `crs` | 12 | 80 | a CRS attack family matched, and the WAF blocked it or the answer was 4xx |
| `ssrf` | 12 | 80 | a parameter is a URL that points into a network ("URLs that point inside" below), **whatever the answer was** |
| `probe` | 8 | 80 | a well-known scanner path (`/.env`, `/wp-login.php`, …) that was refused. A script or admin page (`.php`, `/wp-admin`, …) counts only when it does not exist, and not in an environment that serves such pages (below) |
| `method` | 6 | 30 | a method the application answers with 405 |
| `rate_limited` | 2 | 30 | over a custom rate rule |
| `auth` | 2 | 40 | 401 or 403 from the application (weak) |
| `notfound` | 1 | 30 | 404 from the application, static assets aside (weak) |
| `app` | 2 | 80 | what the application reports itself ("Events from the application" below) |
| `routes` | 2 | 45 | each distinct refused route after the first five (weak) |
| `group` | 15 | 15 | at least `group_clients` addresses went for the same kind of thing ("Many addresses, one scan" below) |

One request gives one signal, the strongest, plus its route. The score is taken over 1, 5, 15 and
60 minutes and 24 hours; the long windows need more (110 %, 115 % and 130 % of the threshold), the
shortest less (90 %). The 24-hour window exists for a client from its first strong signal on. Weak signals count only when the window holds at least 20 requests and at least
`min_error_percent` (30) of them were refused, so a busy API client with a few errors scores
nothing. **Weak signals alone only watch**, in any amount: twenty colleagues behind one address with
an expired session look like that too. A limit or a ban needs 40 % of the limit score from the
other signals (24 points at the defaults: three probe paths, or two CRS matches; over 24 hours twice that, as
much more goes wrong behind one address in a day).

**A ban needs evidence of an attack**, since many people can share an address: `crs`, `ssrf`,
`probe` and `method` signals worth half the limit score (30 points at the defaults; 80 % of it over
24 hours), from at least four requests, and `min_signals` (2) kinds. `crs` and `ssrf` are a rule's
opinion of a text and can be wrong the same way every time, so they count, here and for a limit, only when they
were about at least three different targets (a path and what was tried there) or at least half of
everything the address sent. An application that posts the same harmless text again and again is
neither: its requests are refused one by one, and nobody else behind the address is. Failed sign-ins, missing
pages, rate limits and `app` events raise the score, but without that evidence they end at a limit,
each alone and all together. `group` points never count towards a ban. So twenty people
behind one address with two webhooks that look like an attack, 20 × 401 and 11 × 404 are not banned,
and a scan that touches scanner files or tries methods still is.

**Sites that serve scripts.** For a PHP or WordPress site `/index.php` is a page. An environment
counts as one while, within the last 24 hours, at least three clients got a 2xx answer from at least
three different script paths. Until then a client that got three answers in a directory is believed
for that directory. One odd answer changes nothing for anybody else.

Total request rate, the user agent and a single 4xx are never a reason. 5xx answers, CORS preflights,
a sleeping environment's wake page and refusals by custom rules give no points. Open SSE streams and
WebSockets are judged once, when they end.

**The client** is the address of "Visitor IP and Cloudflare" below: forged `X-Forwarded-For` and
`CF-Connecting-IP` headers change nothing. An IPv6 client is its /64. Requests whose address is
unknown, private, CGNAT, NAT64, Cloudflare's or a configured trusted proxy's are not judged, which includes the shared address of
Cloudflare Workers ("Where an address comes from").

### Settings

`production.detection` and `previews.detection` in the project's WAF settings (`PUT .../waf`; absent
fields keep their value):

| Field | Default | |
|---|---|---|
| `mode` | `observe` | `off`, `observe`, `enforce` |
| `ban_scope` | `environment` | `environment`, `project`, or `organization` (only an owner can choose it). Previews always use `environment`: anybody with a pull request decides what a preview answers, so nothing there bans a visitor of production |
| `observe_score`, `limit_score`, `ban_score` | 30, 60, 100 | rising, up to 1000 |
| `limit_rpm` | 30 | requests a minute a limited client keeps, per node |
| `ban_minutes`, `repeat_ban_minutes`, `max_ban_minutes` | 15, 60, 1440 | first ban; second within 24 hours of the end of the one before; third and later. Never over 1440: there is no permanent automatic ban |
| `min_signals`, `min_error_percent` | 2, 30 | see above |
| `group_clients` | 5 | 2–64, see below |
| `weights` | the table above | 0–50 points by signal; 0 turns one off |
| `allow_ips` | empty | up to 100 addresses or CIDRs that are never judged, limited or banned, and that blocks of an environment or project pass over ("IP blocks") |
| `app_events_off` | empty | event types of the application that do not count |
| `exempt_paths` | empty | up to 32 literal paths (a prefix when it ends with `/`) that are neither judged nor refused: health checks, webhooks |

An office, a school or a mobile carrier can share one address. Ordinary
failures do not get it banned, but one person scanning from it can. Put such addresses in
`allow_ips`, or stay in `observe`. The other side of it: a walk over unknown routes that touches no
probe path, no odd method and no CRS rule is watched and never refused by itself. Use a rate rule,
or let the application report it.

### Many addresses, one scan

A scan spread over many addresses gives each of them two or three requests. The nodes therefore
keep, for each project, which clients went for the same kind of thing in the last 24 hours:
`files` (secret files and path traversal), `panels` (admin pages and software that is not there),
`injection` (CRS) and `ssrf`. A node tells the panel about a client once (again after six hours),
the panel checks the organization, project and environment and passes it to the other ingress
nodes, and hands a node that restarts the last day.

From `group_clients` (5) on, a client **that did the same itself** gets 15 points more. That is all
a group does, and it never counts towards a ban: it is no strong signal, no second kind for `min_signals`, and it says nothing about a
client that did not probe. Nobody is limited or banned for being one of many, and nothing is ever
banned as a range. `GET .../waf/detections` lists a project's groups (`groups`: class, clients,
nodes, first and last time; numbers, no addresses). The panel keeps them in memory; after it
restarts they fill again. At most 64 clients a group are remembered, and a group nobody added to for
a day is dropped. Times are corrected by how far the node's clock is off, and a late message never
moves one back.

### Events from the application

An application knows what the edge cannot see: the third throwaway account from one address, an
invitation limit reached, a model called without the plan for it. Its server can say so:

`POST /_berth/security-events` on the application's own hostname, one event or a list of up to 50:

```json
{"id":"01J…","at":"2027-01-02T10:00:00Z","type":"signup_abuse","client_ip":"203.0.113.66","severity":"high","count":1}
```

| Field | |
|---|---|
| `id` | unique for the event, 1–64 of letters, digits and `._:-`; the same one counts once |
| `at` | at most 5 minutes off, or the event is ignored |
| `type` | `captcha_abuse`, `login_failure`, `signup_abuse`, `invite_limit`, `account_anomaly`, `plan_violation` |
| `client_ip` | the visitor: `CF-Connecting-IP` behind Cloudflare, otherwise the last address in `X-Forwarded-For` |
| `severity` | `low`, `medium`, `high`: 1, 3 or 6 times the weight of `app`, so 2, 6 or 12 points |
| `count` | 1–100, default 1 |

There is no field for an account, a mail address or text, and an unknown field is refused (`400`).

**Key.** Made per environment in the detection settings (**App events**) or with `berth waf
event-key-create`; shown once, sealed with the organization's key. Every container the environment
starts after that gets the newest one as `BERTH_SECURITY_EVENTS_KEY` (`<key id>.<secret>`), redacted
in its logs. Two can be valid at a time. To rotate: create the second, redeploy, delete the first.
A preview has its own keys and never gets production's. The nodes get the keys with the routes, over
mTLS.

**Signature.** `Berth-Signature: t=<unix>,k=<key id>,v1=<hex HMAC-SHA256(secret, "<t>.<raw body>")>`.
`reportSecurityEvents` of `@evumi/berth` does all of this.

| Answer | |
|---|---|
| `202 {accepted, ignored}` | ignored: too old, a type that is off, or an address that is never judged |
| `400 invalid`, `413 too_large` | not an event; over 16 KiB |
| `401 bad_signature`, `401 stale_signature` | wrong key, changed body or another environment's key; `t` more than 5 minutes off or before this node's agent started |
| `404` | detection is off or the environment has no key |
| `429 rate_limited` | over 20 events a second per key (100 at once); send again with the same IDs |

- **Scope.** The host names the environment and the key must be that environment's. A body cannot
  name an organization, project or environment. The event scores there and nowhere else.
- **Replay.** A node remembers the IDs of an environment (10,000) for as long as their signature is
  valid, and refuses events when it has no room, rather than count one twice. Signatures from before
  the agent started are refused, since it no longer knows their IDs.
- **All nodes.** The node that takes an event passes it through the panel to the other ingress
  nodes; each counts it once, also when it is replayed there. Without the panel, or on an older
  agent, it counts only where it arrived.
- **A stolen key** can raise the score of any address in one environment, up to 80 points. In
  `enforce` that alone limits the address to `limit_rpm`; it turns into a ban only when the edge also
  sees evidence of an attack from that address. Delete the key to end it.

A detection names the types of the events that counted, never their IDs. The call leaves the server
and comes back through the public hostname, so a CDN's bot challenge in front of it can stop it.

### Bans on several nodes

The node that detects an attack bans at once, from memory; no request ever waits for the panel or
the database. It reports the detection on the agent stream, and the panel checks it against the
organization's own data and settings, stores it (`waf_detections`), sets its length from the client's
earlier bans, and sends every ingress node the change (`SetWAFBans`).

- The store is the truth. The panel remembers what each connection was told and sends the
  difference, numbered; a node that is out of step says so and gets the full set. Each start of the
  panel opens a new **epoch** with a higher order: a node refuses a list of an older epoch, and
  ignores one it already has, a full one included. Lost, repeated and late messages, a second panel
  and restarts all end at the same bans.
- A detection has a **revision** (`rev`) that grows with every change. An older one never replaces a
  newer one, on the node, in the panel or in the store, and a confirmation names the revision: a
  late answer to "limit" does not stop the node from reporting "ban". The node repeats the
  latest state until that is confirmed. A repeat changes nothing: not the score, not the end of the
  ban.
- A ban is sent with its end as the panel knows it. The same end received again never
  makes the ban longer; only a new one does.
- The node answers with what it **holds**: epoch and number, how many entries it had no room for, and
  whether they are on disk. The panel shows a node as `ok` only for the current list, held in full.
  `partial` (something did not fit) and `unsaved` (enforced, lost with a restart) get the full set
  again every two minutes. An older agent cannot say; it is `unverified`.
- Two nodes that catch the same client make one ban that names both.
- A ban travels as the seconds it has left and every node ends it by itself. **A node without the
  panel** keeps detecting, keeps its bans until they end, and bans for `ban_minutes` only. It never
  extends a ban. After a restart it restores the bans that have not ended from its state directory.
- A ban that ended while its node was cut off is stored as history and not brought back.
- Lifting a ban, or changing the mode, the scope or the allow list, ends it on all connected nodes. A
  disconnected node learns of it when it is back. A lifted ban does not count towards the next one.
- **Older agents** (no `Hello.attack_detection`) detect and ban nothing. The WAF page and
  `detection_warning` name them as not protected.

**One client on several nodes.** Once a minute a node sends what it counted for a client that had
something refused: numbers by signal, nothing of the requests. The panel checks the organization and
passes it to the other nodes of the same environment, where it joins the client's score. It is
numbered, so a replay counts once, and it stays in its environment. It judges nobody by itself: the
client's next request does. It takes only free room (500 waiting clients a node). `app` events
travel by themselves and `routes` are not sent. It is up to two minutes late and lost when the node
restarts, so a scan over many nodes still gets a few requests further than one on a single node.

### What a restart forgets

Bans and IP blocks are on disk. Scores are not: a restart of the edge process starts every window
anew, the 24-hour one too, so right after an update a slow scan has the day before for free.

### Bounds and privacy

A node keeps at most 32,768 clients (4,096 per environment), 10,000 bans (1,000 per
organization) and 1,000 waiting reports (250 per organization). When an environment is full it
evicts its own records, lowest and oldest first, never another tenant's. An idle client is forgotten
after an hour. Requests of banned and limited clients are refused before anything is counted for
them: they are in `blocked`, not in the traffic statistics. An attacker with thousands of addresses can push out slow clients of the *same*
environment; `edge_detection_dropped_total` shows it.

A detection holds the address, the host, scoped IDs, the level and **counts** by signal. No path,
query, header, cookie, credential or body is stored or sent. Detections are deleted with the WAF
events (`retention_days`). `edge_detection_*` metrics never have an address or a tenant as a label.
Deleting the environment, service or project a ban started in deletes the ban too.

### What it cannot see

- **Requests that succeed.** Two sign-ups with throwaway mail and 200 answers on a chat endpoint look
  like a customer. Only the application knows better, and it has to say so (above).
- One refused request repeated: a client that only calls a paid model it has no plan for reaches
  observe, no more.
- Applications that answer 200 for everything, such as an SPA fallback: no status, no signal.
- gRPC routes, which bypass the edge.
- A CDN or proxy that is not in the visitor IP settings: its address stands for all its visitors and
  could be banned. Configure it before you enforce.

`internal/agent/edge/detect_test.go` and `detect_replay_test.go` replay synthetic visitors at one
request every 22 seconds: a mixed scan with scanner files is banned at request 42 (15 minutes),
without them at 77 (28 minutes); with only refused and unknown routes it is watched and never
refused.

### Turning it on

1. Upgrade the panel, then the agents of the ingress nodes. All stay in `observe`.
2. Check the visitor IP settings: **Recent detections** must show visitors, not a proxy.
3. Watch for at least a week that includes your batch jobs and webhooks. Each entry marked "Observe
   only" and "Banned" is someone `enforce` would have refused.
4. Add known senders to `allow_ips` and webhook or health paths to `exempt_paths`; adjust scores.
5. Choose `enforce` for previews first, then for one production project with `ban_scope`
   `environment` and the default 15 minutes. The `waf_ban` alert tells you when it bans.
6. Widen the scope only when that has been quiet.

To go back, choose `observe`: every ban in force ends within seconds on connected nodes. `off` also
stops the scoring.

## URLs that point inside (SSRF)

An application that fetches a URL a visitor gives it (an image, a webhook, an import) can be talked
into fetching something only it can reach. CRS has patterns for some of these (931100, 934110,
934120). Five rules of the engine's own read a parameter as a URL, the way a client library does,
so that every spelling of an address is that address:

| Rule | The URL | Counts for attack detection |
|---|---|---|
| 999911 | a cloud metadata service, or a link-local address | yes |
| 999912 | a private, shared, reserved or loopback address, `localhost` | no: a developer's own callback looks like this |
| 999913 | such an address in decimal, hexadecimal, octal, shortened or IPv4-in-IPv6 form | yes |
| 999914 | `file:`, `gopher:`, `dict:`, `ldap:`, `jar:`, `phar:`, … | yes |
| 999915 | a service made for reporting server-side callbacks (interactsh, Burp Collaborator, …) | yes |

They look at the query, form fields and JSON values, at any depth, when the **whole value** is a
URL; a prompt or a post that mentions one is not. Percent-encoding (up to twice), user names before
an `@`, backslashes, full-width characters and names that carry an address (`10.0.0.1.nip.io`) are
seen through, as are a missing `//`, look-alike letters and digits that IDNA turns into ASCII, and
padding behind the host. A value whose host has not ended after 4 KB counts as 999913.

One thing is not recorded: a command line tool signs in with `http://localhost:port/…` as its OAuth
redirect address (RFC 8252), and the visitor's own browser opens it. 999912 leaves it out on an
OAuth endpoint (`…/authorize`, `/oauth/token`, `/register`, ...), by GET or POST, in `redirect_uri` or
`redirect_uris`, and only when every address there is this computer's own in its plain form. The same field on another
path, or with another private address, is recorded; add an exclusion for that path if it is right
there. Exclusions work as for CRS rules. An event holds the
rule's number and the request ID, never the URL.

`production.ssrf` and `previews.ssrf` are `log` (the default, also for a project in block mode, so
an upgrade refuses nothing new), `block` (refuses in block mode) or `off`. A value other than the
default compiles a rule set of its own, which costs the plugin's memory once more. The rules need
the plugin and a switched-on environment.

**Recognizing is not preventing.** The edge cannot see where a name leads in DNS, a redirect the
application follows, a URL put together from parts or stored earlier, or what a third-party model
provider fetches from its own network when the application passes the URL on. The application still
has to check the URL, every address its name resolves to, and every redirect, and connect to the
address it checked. What containers can reach at all is a separate matter:
[egress policy](proposals/egress-policy.md).

## IP blocks

A list of addresses a person blocks, apart from the WAF's rules. An entry in force is refused with
403 by every ingress node from the moment it is added: whatever the CRS mode (log or block), with
attack detection off, without the plugin, and without a deployment. Custom rules that deny an
address keep their meaning: they belong to the WAF's mode and only log in `log`. Nothing turns one
into the other.

- **What**: one IPv4 or IPv6 address or a CIDR range, IPv4 up to `/16`, IPv6 up to `/32`. Private,
  shared, loopback and link-local addresses are refused. One IPv6 address is one address; a
  subscriber has a whole `/64`, which the page offers.
- **Where**: an environment, a project, or the organization (owners). Platform administrators have
  a list of their own for every domain of the platform.
- **How long**: one hour by default; any time up to 366 days, or `permanent`, which an owner has to
  say. Ended entries stay in the history for the retention of detections.
- **Refused whatever you confirm**: an address of an ingress node, Cloudflare's ranges and the
  trusted proxies of the visitor IP settings (everybody behind them would be blocked), and an
  address that is wholly in the allow list of the project, for an entry of that project or an
  environment. **Asked first** (409 `ip_block_confirm`): your
  own address, a range wider than `/24` or `/48`, a range that overlaps the allow list.
- **Who is who**: the client address of "Visitor IP and Cloudflare"; a forged forwarding header
  changes nothing.
- **Allow lists**: an address in the allow list of attack detection (a project's setting) passes over
  an entry of that project or its environments. It does not pass over the organization's or the
  platform's: only who may set such an entry can lift it. Exempt paths open nothing: a block covers
  every path.

The edge checks the list right after it knows the host: before static files, `/_berth/` endpoints,
the preview gate, attack mode and the WAF. It is a lookup in memory. With no entry for any host the
cost is one atomic read. A domain that nothing else puts behind Berth Edge goes through it while an
entry covers it. That domain is open until its new route is there, so the page and the API say
**in effect** only when every ingress node has confirmed both the list and the routes; a node that
has only the list is shown as `routes`. What a platform entry covers: every domain of every
organization, static sites and public bucket domains included, but not S3 endpoint domains, the
panel itself, or the traffic below.

Entries travel with the automatic bans, in the same numbered messages, and nodes keep them the same
way ("Bans on several nodes"): a node that was away is brought up to date when it reconnects, one
that restarts without the panel reads them from disk, and one that has lost the panel ends them on
time by itself. An agent that does not know the list (capability `waf_ip_blocks`) is never sent an
entry and is shown as not protected; its automatic bans go on. Counts of refused requests reach the
panel about once a minute.

Limits: 500 entries in force for an organization, 20,000 on a node, of which the last 500 are kept
for the platform's own. An entry that does not fit is refused (`409 ip_block_limit`), never
accepted and left out. Manual entries have a table of their own: automatic bans neither take their
room nor push one out. Should the store hold more than a node does, the platform's and then the
oldest stay, and the nodes are shown as `partial`. Open connections (WebSocket,
SSE) are not cut. Traffic that does not pass the edge is not covered: gRPC and public TCP ports.
Metrics: `edge_ip_blocks`, `edge_ip_blocks_refused_total`. Adding and lifting is in the audit log.

## Edge Proof-of-Work Attack Mode

The console calls it **Browser check** and has it on a page of its own, project settings → Browser check, which saves only `attack_mode`; the firewall page does not send it.

Projects may independently enable **Attack Mode** (`production.attack_mode` / `previews.attack_mode`: `{enabled, difficulty (14..22, default 18), ttl_minutes (5..1440, default 30), auto_trigger_rps (0 = manual only, or 10..100000 req/s per ingress node), bypass_paths (up to 32 literal prefixes starting with '/')}`) inside `WAFSettings` without requiring the platform Coraza WAF plugin to be enabled or recompiling CRS profiles:

- **Execution point**: Berth Edge evaluates Attack Mode in pure Go (`internal/agent/edge/pow.go`) after preview gate checks and before Coraza WAF, request scripts, or upstream proxying (protecting both live services and Scale-to-Zero wake pages). `/.well-known/acme-challenge/`, `/_berth/*`, and configured `bypass_paths` are always exempt. So is the service's own health check: `GET` and `HEAD` for exactly its `health.path`, query included, never anything below it and never `/`. It needs no setting, so outside monitoring does not get 429. The WAF, bans and rate limits still apply to it.
- **Automatic RPS burst trigger (`auto_trigger_rps`)**: When `auto_trigger_rps > 0` (even if manual `enabled` is false), each ingress node tracks per-host traffic in a bounded 10-second sliding ring (up to 4,096 hosts). If a host hits `>= auto_trigger_rps` in either the current 1-second bucket or the 10-second average, Attack Mode automatically engages for 10 minutes (re-armed on continued spikes) and increments `edge_pow_auto_triggered_total`.
- **Browser challenge (`/_berth/pow.wasm` + `/_berth/pow/verify`)**: Browser `GET`/`HEAD` requests accepting `text/html` without a valid clearance cookie receive `429 Too Many Requests` (`Cache-Control: no-store`, `X-Robots-Tag: noindex, nofollow`, `X-Berth-Challenge: pow`, strict CSP) with an embedded self-contained WebAssembly 1.0 SHA-256 PoW solver (~1.7 KiB served at `/_berth/pow.wasm`, generated in `internal/agent/edge/pow_module.go` with zero external dependencies) executed inside a Blob Web Worker (with automatic WebCrypto `crypto.subtle.digest` fallback). Non-browser / API requests without clearance immediately receive `429` JSON (`{"error":"proof_of_work_required"}`).
- **The page**: `internal/agent/edge/pow_page.html` and `pow_page.go`, in English, Chinese, Japanese or Spanish by `Accept-Language`. It stays blank for 0.8 s, so a quick check shows nothing, and never retries on its own. `/_berth/pow/verify` names the reasons the page explains: `challenge_expired` (older than 2 minutes), `cookies_blocked` and `attack_mode_disabled` (switched off meanwhile; the page reloads).
- **Blocked cookies**: the page sets a 10-minute probe cookie (`berth_pow_probe`, `__Host-` over HTTPS, stripped before the app) and sends `probe: true` with its answer. An answer that says so but carries neither cookie gets `cookies_blocked` instead of a clearance the browser would drop, which used to reload the page forever. Pages of older agents send no `probe` and are not checked. Three passes in a row that lead straight back to the page also stop it, for example when the client address changes with every request.
- **Graded checks** (`adaptive`: `off` (default), `observe`, `on`; `enabled`, which checks everyone, goes before it): what a visitor is asked depends on their standing in attack detection (`internal/agent/edge/pow_grade.go`), so ordinary visitors see nothing.

  | Standing | Opening a page | Other requests |
  |---|---|---|
  | none | nothing | nothing |
  | observed | light check, 14 bits | nothing |
  | limited | the configured difficulty | 429 without a clearance |
  | ban score, detection in `observe` | the configured difficulty + 2, at most 22 | 429 without a clearance |
  | banned, detection in `enforce` | 403 before any check | 403 |

  A request the check turns away never reaches the application or the WAF, so detection has no answer to judge. Requests for files with secrets and for path traversal still count by their path alone, or the check would keep a scanner from its ban; other scans stay refused at their level. This is for graded checks only, not for `enabled` or a spike.

  The level is the one detection uses: limited ends five minutes after the last request that scored enough for it, observed three hours after the last signal. Passing does not improve it and failing does not worsen it, and a clearance is only good for the difficulty it was earned with. Addresses detection does not judge (private, shared, proxies, `allow_ips`) and its `exempt_paths` have no standing. During an `auto_trigger_rps` spike everybody without a clearance is asked as if limited. An observed client that does not send `Accept: text/html` is let through on purpose: weak signs must not break an application. gRPC skips the edge, so `adaptive` does not apply to it and leaves its domains open, while `enabled` and `auto_trigger_rps` close them (`EDGE_UNAVAILABLE`). A sleeping service grades nobody either, and with `adaptive` alone callers that wake it are held as usual. `observe` asks nothing and counts what `on` would have done; since nobody gets a clearance there, it counts more than `on` would show.
- **Clearance**: bound to the host, the User-Agent and the address (IPv6: the /64). In its second half it is renewed with pages and script requests, at most until 24 hours after the check was passed. CORS preflights are never asked, because browsers send them without cookies. A client with a standing in detection gets at most 20 check pages a minute, then a short 429; a record without a standing, which one missing page makes, limits nobody.
- **Counts**: `EdgeStatus.check_deltas` reports page views and what was asked, refused, passed and failed, by environment and hour. `observed` counts the page views `observe` applied to while detection was on, so its share and its days are not mixed with those of other modes. No client data.
- **Mixed versions** (`Hello.edge_check_v2`): `adaptive`, /64 binding and renewal are used only when every connected ingress node has it (`AttackModeProfile.v2`); until then the check works as before. Updated nodes accept clearances and challenges of both kinds.
- **Several ingress nodes**: each node counts its own traffic, so an answer may arrive at a node that is not engaged. It is accepted on the challenge's signature, binding and expiry; only a host without any Attack Mode configuration answers 404.
- **Stateless clearance cookies & key rotation**: The panel generates daily-rotated 32-byte HMAC keys (`ApplyEdge.pow_key` + `prev_pow_key`) shared across all ingress nodes. Verified solutions receive an `HttpOnly`, `SameSite=Lax`, `Path=/` clearance cookie (`__Host-berth_pow` over HTTPS, `berth_pow` over HTTP, stripped before reaching upstream apps) bound to `SHA256(host | clientIP | User-Agent)` and the solved difficulty (raising `difficulty` immediately challenges weaker cookies).
- **Metrics, telemetry & capability warnings**: Agents advertise `Hello.edge_pow = true`, report `EdgeStatus.pow` (`issued`, `passed`, `failed`, `blocked_non_browser`, `auto_triggered`) on every heartbeat (surfaced as `pow_stats` on platform-admin `GET /api/v1/platform/waf`), and export `edge_pow_challenges_issued_total`, `edge_pow_challenges_passed_total`, `edge_pow_challenges_failed_total`, `edge_pow_blocked_non_browser_total`, and `edge_pow_auto_triggered_total` on `/_berth/metrics`. When Attack Mode (manual or auto-trigger) is configured while any ingress node lacks `Hello.edge_pow`, `GET /orgs/{org}/projects/{project}/waf` includes a `pow_warning`.

Node counters are agent-lifetime inspection attempts, block/log verdicts, timeouts, cancellations,
failures and dropped events. Response-header verdicts also increment verdict/error counters, so
these are not unique-request totals. Project stats count retained matching events, not all
traffic; latency is only what "Inspection time" describes, and no rule-ranking or packet-tracing
claim is made.

## Verification status

API routes, trusted gateways, event origins and inspection timings are covered by unit and engine
tests. They have not been run on real hosts, against a real Cloudflare Worker, or under production
load.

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

Real hosts (v0.2.1 candidates, [REAL-HOST-TEST-2026-11.md](REAL-HOST-TEST-2026-11.md) rounds 3
and 4): SQL injection, XSS, path traversal, sqlmap and Log4Shell requests got 403, normal pages
and REST `PUT`/`DELETE` got 200, and a login rate rule answered 429 with `Retry-After` on each
ingress node, with events merged and counted. The CRS engine first failed with "invalid
profile" because Coraza needs a writable temporary directory that the plugin's chroot lacks;
`berth-waf` is now built with `-tags no_fs_access`.

Attack detection, two real ingress nodes (2027-01-02, this branch, real certificates, synthetic
traffic between our own machines): a scan, and sign-ups reported by the application, led to 429 and
then to a ban; a ban made on one node held on the other within the second; another visitor and
another project were served all along. Bans outlived a restart of both agents, a restart of the
panel, and an agent restart while the panel was down; a release opened both nodes at once. CRS
matches in log mode gave the signal. Signed events: a replay (also at the other node) counted once,
a forged, changed or late one and one for another host were refused, a private address was ignored,
and the key was redacted in the application's log. Ordinary traffic of twenty users behind one
address (about 650 requests), an API client renewing its token, an MCP client, webhook deliveries,
an SSE stream and two WebSockets were not refused in `enforce`. The first run of that traffic
**was** banned, for 401 and 404 answers only; since then those signals alone only watch.

Not verified: production traffic and its false positive rate, a real Cloudflare in front of the
nodes, IPv6 clients on a real network, and load over a network.

IP blocks, the same two nodes, CRS in log mode: the blocked address got 403 from both, another
address and another project 200; forged `X-Forwarded-For` and `CF-Connecting-IP` changed nothing;
the block held with the plugin killed, and after an agent restart while the panel was down; it ended
by itself on time, and a lifted one at once; a permanent platform entry held for two projects. A
node cut off from the other (where the service runs) still refused by itself. With the previous
agent on one node, that node was shown as not protected and received nothing; after its upgrade it
had the entry within seconds. IPv6 is covered by tests only: the machines had no IPv6.

SSRF rules and groups, the same nodes, rules in log mode, an application that fetches nothing: the
metadata address in a query, in decimal form in JSON and a callback host in a form were recorded
and scored; a public image URL and a prompt that mentions `localhost` were not; no event held the
URL. Two addresses that probed through different nodes made one group. No metadata service and no
foreign address was contacted.
