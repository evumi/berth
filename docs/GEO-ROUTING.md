# Geographic routing plugin

[中文](GEO-ROUTING.zh-CN.md)

Geographic routing selects application replicas **after a request reaches Berth ingress**.
Operators configure DNS/CDN entry points themselves. This does not provide GeoDNS, Anycast,
CDN caching, automatic replica placement, or automatic scaling.

## Operator steps

1. Upgrade the panel and all serving ingress agents to a release containing this feature.
   Worker-only agents do not need the country database. Keep the plugin disabled during upgrades.
2. In **Nodes → node actions → Configure region**, assign lowercase deployment labels such as
   `hk`, `sg`, `us-west`. Use the actual deployment location; node IP addresses are not an
   authoritative region and are not queried through a remote geolocation service.
3. Ensure the public, stateless HTTP service already has healthy instances on the intended
   nodes. Node labels alone do not create or move replicas. Databases, platform services,
   private services, stateful services and services with volumes do not opt in.
4. Open **Plugins → Geographic routing**. Select a default fallback node
   (empty selects and saves the current control node), and add country/territory rules such as
   `US → us-west, sg` and `SG → sg, hk`. These are explicit preferences, not measured latency.
   A country code maps to deployment region labels; these are different namespaces.
5. Enable and save. Wait for **Active**. Preparing, failed, offline or old-agent nodes are not
   success. Every in-service ingress must report a matching data version and activation revision
   on its current connection; routing must also be acknowledged. During preparation, existing
   ordinary routing remains available. A newly added ingress also requires preparation; the
   platform can temporarily return opted-in services to ordinary routing until all targets are ready.
6. In the public service's **Settings → Prefer regional replicas**, independently opt production
   and previews in. This saves a routing preference, not a deployment. Fork-preview isolation
   and existing environment scoping remain in force.
7. Verify requests with direct and trusted-proxy clients, stop one regional backend, and verify
   fallback without restarting healthy applications. To disable, turn the platform switch off;
   routes are removed before unload commands. Per-service preferences remain saved.

## Request behavior

Traefik → the same node's Berth Edge → one application backend over the existing network.
The plugin adds no remote GeoIP request, control-plane request, separate proxy service, or
per-request Unix-socket lookup. A route that previously bypassed Edge does acquire the local
Edge proxy step when opting in.

Edge shares the firewall's visitor-IP policy even when firewall inspection is disabled.
Direct and Cloudflare traffic coexist by default: only official Cloudflare peers can supply
CF-Connecting-IP. Custom proxies use separately configured trusted CIDRs and a permitted header.
Only node-local Traefik can supply the original peer chain; do not enable
`forwardedHeaders.insecure`. User-supplied country headers are never used for routing.

Applications receiving requests through a trusted Edge can read `X-Berth-Client-IP` and
`X-Berth-Client-Country` (a two-letter country code). Edge uses the platform trusted-proxy
policy even when WAF and geographic routing are disabled. A verified Cloudflare peer takes
precedence, including its valid country header; otherwise Edge uses the configured policy and
local GeoIP lookup. Cloudflare ranges come from the panel's refreshed list. Unlike WAF, request
scripts and routing, these headers prefer a verified Cloudflare peer even under a custom policy.
Edge removes client-supplied variants; it omits the country when neither
source can resolve it, and omits the IP if
the source cannot be established. Applications can trust these headers only when requests
cannot bypass Edge; direct backend connections, old agents and dedicated S3 routes do not
provide this guarantee. Responses personalized using these headers must declare the relevant
`Vary` or prohibit shared caching; see [EDGE-CACHE.md](EDGE-CACHE.md).
A custom header of X-Forwarded-For or X-Real-IP needs each ingress node's own Traefik to
trust the configured CIDRs before it will forward the header at all; the agent derives and
persists that trust and recreates Traefik once (seconds of downtime on that node) when it
changes (WAF.md "Visitor IP and Cloudflare"). CF-Connecting-IP, True-Client-IP and
Fastly-Client-IP need no such restart.

The local country lookup selects the first configured region with healthy replicas, then
uses existing smooth weighted round-robin inside that region. No match, private/invalid IP,
missing database, or exhausted regions falls back to the selected default node's **same
service/environment** backend, then any remaining healthy backend. The control-plane HTTP
process is never an application fallback. If none are healthy, Edge returns 503. Existing
retries remain restricted to pre-send dial failures with replayable request bodies.

Regional selection uses each host's existing backend pool, active health results and passive
failure state; it does not create a second set of regional health probes. Active checks use the
service health path and the existing bounded concurrency. Without a health path, Edge only
has passive dial-failure detection (plus the panel's healthy-instance eligibility). No regional
configuration automatically repairs a failed database or establishes cross-region data replication.

## Data and resources

DB-IP Country Lite is published monthly, as `dbip-country-lite-YYYY-MM.mmdb.gz` under
`https://download.db-ip.com/free/`. An ingress node serves the newest month it could fetch:

- it asks for the current month (UTC), then the month before (a month's file appears some
  days into it), and only for months newer than the database it already has;
- a node with no database at all ends with the pinned month, **2026-11**
  (`core.GeoDatabaseVersion`), which is never passed over for an older one;
- a node serving a month before the current one asks again once a day. When nothing newer can
  be had it **keeps the database it has** and keeps answering lookups; the agent logs a
  warning, and once the node is two or more months behind its status carries
  `GeoIP database update failed (<class>); still serving dbip-country-lite-YYYY-MM` while
  staying `ready`. One month behind because the current month is not published yet is not
  reported;
- a restarted node loads the newest file on disk first and looks for a newer month afterwards,
  so lookups do not wait for the download host.

Integrity differs by month, because the publisher offers no checksums:

- the pinned month's archive and expanded file are each checked against the SHA-256 built
  into the release, as before;
- any later month is accepted only from that fixed HTTPS host, without redirects, when it is
  a structurally valid MaxMind DB (`Verify`), was built no earlier than the pinned month and
  not in the future, and answers a two-letter country for a well-known public address. It is
  **not** checked against a checksum. The file is data, mapped read-only; a wrong one can
  misroute between a service's own regions and mislabel `X-Berth-Client-Country`, nothing
  else.

Both compressed and expanded streams have a 32 MiB cap and HTTP has a two-minute limit. No
caller-supplied URL, executable, account, API key or additional inbound port is needed.
The official dataset is licensed CC BY 4.0; retain [DB-IP attribution](https://db-ip.com) in
pages that display/use its results. The plugin page includes the attribution.

The reader is a small compiled Edge module; the optional plugin payload is **data**, unlike
the WAF/JavaScript executable plugins. Disabled nodes do not download or map a database.
Enabled ingress nodes share one read-only mmap across all services. Queries do not retain raw
IPs or build an unbounded visitor cache. Mapped pages still consume resident/cgroup memory.
Application replicas have independent CPU, memory and database-connection costs.

The current expanded database is 8,515,063 bytes (8.12 MiB), and its compressed archive is about
4 MiB. Cold preparation temporarily also needs download/decompression files. Files live under
`<agent-data>/geoip/`; disable unloads the reader and stops pending work but retains verified
cached data. Re-enable verifies and reuses it; restart restores locally saved desired state.
Incomplete downloads never replace the active file. Generation checks prevent cancelled work
from re-enabling a disabled plugin; reader swaps/unmapping are synchronized with lookups.

`Version` in the node's status and in `SetGeoIP` stays `core.GeoDatabaseVersion`: it names
the dataset the panel and the agents agree on, not the month a node serves. The month is the
`database` field of the heartbeat's geo status (`dbip-country-lite-2026-12`; older agents omit
it), next to `loaded_at_unix`. Moving the pinned month still means updating
`internal/core/geo.go` and the reader's expanded checksum and shipping compatible agents; it
is no longer needed for nodes to get newer data. The publisher must include DB-IP
attribution. During a version upgrade that changes the pinned month, keep the plugin off until
all ingress agents support the panel's version; normal service routing remains available.
Files of months older than the one serving are removed once the newer one is in place.

On an Apple M4 Max, three warm microbenchmark runs measured country lookup at approximately
0.51–0.80 µs (24 B / 2 allocations per query), and selection among 24 backends at approximately
0.11 µs (0 allocations). A standalone test-process peak RSS was 11.4 MiB without loading the
plugin and 24.8 MiB after download verification, mapping and 100,000 varied lookups. This is
about 13.4 MiB additional **peak RSS**, not a steady-state/Linux/production guarantee; it includes
preparation allocations. End-to-end latency and service QPS were not measured by these tests.

Reproduce with the pinned official archive (not checked into Git):

```sh
BERTH_GEO_TEST_DB_GZ=/path/to/dbip-country-lite-2026-11.mmdb.gz GOTOOLCHAIN=auto \
  go test ./internal/agent/geoplugin -run TestGeo -bench BenchmarkGeoCountry -benchmem
GOTOOLCHAIN=auto go test ./internal/agent/edge -run TestGeo -bench BenchmarkGeoPool -benchmem
```

## Control-plane contracts

- `GET/PUT /api/v1/platform/geo`: platform administrator; settings `{enabled, default_node,
  rules:[{country,regions}]}`. The server owns `revision`. GET includes observed `state`, data
  version and named per-node results. Saving desired enabled does not report activation success.
  A save mints a new `revision` only when `enabled` flips or on the very first save; a
  rules-only or default-node-only edit reuses the current one. That is an eventual-consistency
  tradeoff, not a bug: an already-ready ingress may keep serving the previous rules for a few
  seconds until its next route push picks up the edit, rather than every node dropping to
  ordinary routing fleet-wide while a fresh activation generation confirms.
- An ingress reports GeoIP readiness on its current gRPC connection only. A single ingress
  reconnecting (deploy, restart, network blip) drops geographic routing for every opted-in
  service until that one node re-reports ready, not just for that node.
- `PATCH /api/v1/nodes/{node}`: administrator-owned `region`, blank or up to 32 lowercase
  letters/digits/hyphens starting with a letter. Agent Hello/heartbeat cannot overwrite it.
- `GET/PUT /api/v1/orgs/{org}/services/{service}/geo`: normal membership for reads and
  member/owner for writes; `{production,previews}`. Every lookup is org scoped; cross-tenant
  identifiers return 404. Writes require normal CSRF/session or explicit OAuth scopes.
- Migration `0057_geo_routing.sql` adds node region and per-service preferences; defaults leave
  existing services opted out. GeoIP databases and visitor addresses are not stored in SQLite.
- Older ingress agents cannot pass the explicit `Hello.geo_routing` capability gate. A previous
  connection's ready report cannot activate a reconnected node. Route application is confirmed
  per ingress, not a claim of a simultaneous atomic switch across all machines.

## View Edge runtime logs in the panel

Upgrade the panel and ingress agents, then open **Nodes → node actions → Edge logs** as a
platform administrator. Pause/resume, filter severity, copy the displayed page, browse older
pages and return to the latest 200 entries. The latest page refreshes every two seconds;
closing it stops only UI reads. Background collection continues every five seconds.
Saved history survives Agent/panel restarts and remains readable while nodes are offline.

Reuse **Settings → System → Maintenance** log retention and size settings (30 days/30 MB by
default), with a separate size budget for each node. Expiry starts at first receipt by the panel.
Cleanup runs once a minute and on policy changes, even with scheduled node cleanup disabled;
reads immediately filter expired entries. The payload budget includes 128 metadata bytes per
record, excludes SQLite index/page overhead, and may be exceeded briefly between sweeps.
Deleting a node removes its history and checkpoint.

Fixed runtime messages cover listener lifecycle, route application, configuration warnings
and backend failures, excluding raw error attributes, request contents, tokens and per-request
geographic choices. GeoIP readiness remains on the plugin page. The Agent ring holds only
200 pending events: outages, bursts and Agent exits can lose uncollected events. Detectable
sequence gaps become warning records. This is not a durable offline Agent spool.
