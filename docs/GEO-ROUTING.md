# Geographic routing plugin

[中文](GEO-ROUTING.zh-CN.md)

Geographic routing selects application replicas **after a request reaches Berth ingress**.
Operators configure DNS/CDN entry points themselves. This does not provide GeoDNS, Anycast,
CDN caching, automatic replica placement, or automatic scaling.

## Multi-region request path

The panel is control plane for application traffic: a request to a running, ready service is
never sent to, redirected by or proxied through the panel. The geo plugin decides inside the
ingress that received the request, with a local database, and its replica fallback never
targets the panel. The panel's machine is still on a request's path in these cases:

1. **DNS sends the visitor to it.** The control node is an ingress in the default install, and
   a hostname that resolves to every ingress (the organization wildcard, or a custom domain
   with A records for every ingress address) sends part of the traffic there.
2. **The mesh hop is relayed.** DERP runs on the control node (embedded in Headscale), so an
   ingress → backend hop that falls back to DERP goes through it.
3. **The service has a replica on the panel's machine** and the routing picks it: an ordinary
   pool spreads over every replica with no locality, and a geo rule or an explicit default node
   can name it.
4. **Pages the panel serves.** The ingress forwards these to the panel (through its local relay,
   which may also hold standby origins):
   - the wake page of a sleeping environment (`routing/render.go`, wake router);
   - "deployment not ready" while no instance is live;
   - every 502/504 error page (the `berth-errors` middleware).
   In practice a sleeping Singapore service is served from US East until it wakes, and a
   failing backend's error page costs a trip to the panel's region.

Every other hop is direct: a backend address is the instance node's own mesh IP, so an
ingress reaches a backend on another node over WireGuard between those two nodes, never
through a third node or another ingress.

### Example: nodes in US West, Singapore and EU, panel in US East, service only in Singapore

A visitor in China. The round-trip times are typical public-internet figures for orientation,
not measurements by Berth; the edge itself adds microseconds (see the benchmarks below).

| Setup | Path | Network RTT per request |
|---|---|---|
| Singapore node is an ingress, generated hostname with `--placement-dns` | China → SG ingress → local replica | China↔SG, ~40–80 ms |
| Custom domain `CNAME` to that generated hostname | same as above | ~40–80 ms |
| Service on a Singapore worker, another Singapore node is ingress | China → SG ingress → mesh (in region) → SG worker | ~40–80 ms + ~1 ms |
| Wildcard DNS (placement DNS off) or custom domain on every ingress | China → any ingress (US East, US West, EU or SG, DNS round robin) → mesh → SG | up to China↔US East + US East↔SG, ~200 + ~220 ms |
| No ingress in Singapore | China → some far ingress → mesh → SG; placement DNS publishes no record of its own, the wildcard answers | ~150–450 ms |
| Mesh hop relayed (UDP 41641 blocked) | … → ingress → DERP on the panel host (US East) → SG | adds a US East round trip |

So for the issue's scenario: with the Singapore node an ingress and placement-aware DNS on, a
visitor in China goes straight to Singapore. Without that, DNS picks any ingress and the
request crosses regions over the mesh, through the panel's machine when it is one of the
ingress nodes DNS hands out or the mesh is relayed. A running service is never redirected
through the panel. A sleeping one, or one with no ready instance, is answered by the panel.

Placement-aware DNS (`internal/panel/hostdns`) lists, for each generated hostname, only the
online ingress nodes that run a healthy routed instance, else the ingress nodes in the
instances' regions. Records are recomputed every 15 s and 2 s after every route push, TTL 60.
A dead ingress leaves the answer only once the panel sees it offline and the next pass runs:
detection + up to 15 s + the 60 s TTL. Until then, a name whose only answer is that ingress
fails, and a name with several A records fails for clients that do not retry another address.
Moving a healthy service is only slower while stale, since every ingress routes every hostname.
Nothing waits on the panel per request.

Limits: Berth publishes plain A record sets, not GeoDNS. A service with replicas in several
regions gets every near ingress in its record; a visitor may land on the farther one, and the
geo plugin then picks the replica by its rules and fallback order (below).
Nearest-entry for multi-region services needs a GeoDNS/latency-based DNS product, a global
load balancer or Anycast in front of the ingress nodes; Berth does not provide those.

### What the operator configures

1. An ingress node in every region a service runs in (Nodes → promote to ingress), with its
   region label (Nodes → Configure region). A worker-only region always costs a cross-region hop.
2. A base domain, a platform default DNS provider (Cloudflare, AliDNS or DNSPod) and
   `--placement-dns '*'` (or a list of org slugs/ids) on the panel, so generated hostnames
   resolve to the ingress nodes near the service.
3. Custom subdomains: a `CNAME` to the service's generated hostname instead of A records for
   every ingress (the domain check follows the chain and accepts it). For an apex, use the
   provider's ALIAS/flattening to that name, or A records of the near ingress nodes only.
4. UDP 41641 open between all nodes, so mesh hops are direct (see "Spotting relayed ingress
   nodes" below).
5. Only when a service runs in several regions: this plugin with country rules (e.g.
   `CN → sg`), or GeoDNS at the DNS provider.
6. The panel node can stay an ingress. With placement DNS it is in a service's record only when
   the service runs on it or in its region.
7. Expect sleeping previews, not-ready pages and 502/504 pages to come from the panel's
   region. Keep latency-sensitive production environments awake.

### Spotting relayed ingress nodes

A relayed hop works, but it goes through DERP on the control node, adding a round trip to the
panel's region on every request.

- The nodes page warns "mesh traffic relayed". The flag is node-wide: it means at least one
  peer that matters to the node answered only through DERP, not that every path is relayed.
- On the ingress, `tailscale ping <mesh IP of the backend's node>` answers `via DERP(...)`
  for a relayed path, and `via <ip>:<port>` for a direct one. `tailscale netcheck` shows
  whether UDP works and what NAT the node is behind.
- `Server-Timing: berth-upstream;dur=…` on responses (docs/ARCHITECTURE.md "Response
  headers") is unusually high for an in-region backend.
- Fix: allow inbound UDP 41641 on both nodes (cloud security group and host firewall). On a
  node behind a NAT that cannot hold a mapping, give it a public IP or a port forward. Then
  ping again until the path shows a direct address.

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
`Vary` or prohibit shared caching; see [EDGE-CACHE.md](EDGE-CACHE.md). City-level headers
(off by default) are described in [City headers](#city-headers).
A custom header of X-Forwarded-For or X-Real-IP needs each ingress node's own Traefik to
trust the configured CIDRs before it will forward the header at all; the agent derives and
persists that trust and recreates Traefik once (seconds of downtime on that node) when it
changes (WAF.md "Visitor IP and Cloudflare"). CF-Connecting-IP, True-Client-IP and
Fastly-Client-IP need no such restart.

The local country lookup selects the first configured region with healthy replicas, then
uses existing smooth weighted round-robin inside that region. No match, private/invalid IP,
missing database, or exhausted regions falls back to the default node's **same
service/environment** backend, then any remaining healthy backend. When the default node was
picked automatically (left empty, so the platform saved the control node;
`default_node_auto`), a healthy replica on **the ingress node that received the request**
comes before it. DNS already brought the visitor there, and the control node's region may be
far away. An explicit default node, for example one chosen for data residency, keeps
winning; selecting any node in **Default fallback node**, the control node included, makes it
explicit. The dropdown shows **Select the current control node automatically** only when the
default really is automatic. Existing installs saved before this release show their stored
node, which counts as explicit: choose the automatic option and save to opt in. Side effect: with an automatic default, unmatched visitors on an ingress that
runs a replica always get that local replica (weighted only among the replicas on that node),
so a canary split across nodes does not apply to them. The control-plane HTTP
process is never an application fallback. If none are healthy, Edge returns 503. Existing
retries remain restricted to pre-send dial failures with replayable request bodies.

Regional selection uses each host's existing backend pool, active health results and passive
failure state; it does not create a second set of regional health probes. Active checks use the
service health path and the existing bounded concurrency. Without a health path, Edge only
has passive dial-failure detection (plus the panel's healthy-instance eligibility). No regional
configuration automatically repairs a failed database or establishes cross-region data replication.

### City headers {#city-headers}

City-level location is **off by default** and switched on by a platform admin
(`city: true` in `PUT /platform/geo`, or the "City-level location headers" switch on the geographic
routing plugin page). It does not need geographic routing to be on (without it, only the city
headers are set, not the country one). While it is on, a request
that reaches an application through Edge can also carry:

| Header | Value |
|---|---|
| `X-Berth-Client-City` | the city name, percent-encoded UTF-8 |
| `X-Berth-Client-Region` | the first subdivision's name (state, province, ...), percent-encoded UTF-8 |
| `X-Berth-Client-Latitude` | decimal degrees, −90 to 90, at most 4 decimals (`47.3769`) |
| `X-Berth-Client-Longitude` | decimal degrees, −180 to 180, at most 4 decimals (`8.5417`) |

- Names are percent-encoded: everything outside the RFC 3986 unreserved set (`A-Z a-z 0-9 - . _ ~`)
  becomes `%XX` per UTF-8 byte, so `Zürich` arrives as `Z%C3%BCrich` and a header never carries a
  raw non-ASCII or control byte. Decode it (`decodeURIComponent`, `urllib.parse.unquote`).
- A header is set only when its value is known and valid; it is otherwise absent, never empty.
  A name is at most 128 bytes before encoding and has no control characters; latitude and
  longitude are set together or not at all.
- Source: behind Cloudflare, with its "Add visitor location headers" managed transform on, Edge
  trusts `cf-ipcity`, `cf-region`, `cf-iplatitude` and `cf-iplongitude` on exactly the terms of
  `CF-IPCountry` (the request came from a verified Cloudflare peer, and each header appears
  once). When Cloudflare supplies none of them, or the request did not come from Cloudflare, Edge
  looks the visitor IP up in the node's City Lite database. Client-sent `X-Berth-Client-*` headers
  are always stripped first, and a setting that is off sets none of the four, Cloudflare's
  included.
- Responses that `Vary` on one of these headers skip the edge cache, like the country header
  ([EDGE-CACHE.md](EDGE-CACHE.md)).
- **Accuracy:** city level at best. IP geolocation is an estimate; a mobile network often
  resolves to the carrier's gateway city, VPN and proxy users to the exit's, and coordinates are
  the city's centre, not the visitor's. Do not use them for anything that needs a street, a
  jurisdiction or a verified location.

With the setting on, an ingress node loads **DB-IP City Lite** in addition to the country
database (`dbip-city-lite-YYYY-MM.mmdb.gz` under `https://download.db-ip.com/free/`, about
130 MB unpacked, an extra download on top of the country database's 4 MiB). The two are
independent databases:

- **The country never changes with this setting.** `X-Berth-Client-Country` and geographic routing
  always come from the country database (Cloudflare's `CF-IPCountry` keeps its precedence and
  trust rule); City Lite is read only for city, region, latitude and longitude, and its own country
  field is ignored. The country header appears exactly when it did before city support: while
  geographic routing is on and the country database is loaded. With geographic routing off, a
  node loads City Lite alone and sets the city headers but no country header.
- Each database has its own download, verification, monthly refresh, backoff, restart and
  temp-file rules (the country database's, below), so one failing never holds up the other.
- A request does one country lookup and, with the setting on, at most one City Lite lookup for
  the one parsed client address; with the setting off there is no City Lite lookup at all. An
  address City Lite does not know, or an empty or invalid field, leaves that header out.

City Lite differs from the country database in these ways:

- there is **no pinned checksum** for City Lite. A month is accepted only from the same fixed
  HTTPS host, without redirects, when it is a valid MaxMind DB (`Verify`), built no earlier than
  the pinned month and not in the future, and answers a country **and coordinates** for a
  well-known public address (a country-only database cannot pass for it);
- the archive and the expanded file are each capped at 256 MiB (32 MiB for the country database);
- while City Lite downloads, or when it cannot be had, the country database keeps serving
  untouched. The node then reports `GeoIP city database download failed (<class>)` and the panel's
  next resend retries after a backoff (1 minute doubling to 1 hour);
- turning the setting off closes and removes only the City Lite files from
  `<agent-data>/geoip/`; the country database keeps answering without a gap;
- a node's geo status keeps `database` (the country database, `dbip-country-lite-...`) and `bytes`
  and adds `city` (City Lite is loaded), `city_database` (`dbip-city-lite-2026-12`) and
  `city_bytes`, so both databases show when both are loaded; the plugin page shows them per node.
  With geographic routing off and city on, `database` names City Lite, the only database loaded.
  Agents without `Hello.geo_city` are never asked for City Lite.

Flipping the setting does not change the geographic-routing revision, so routing stays active
while nodes switch database. Berth does not store or log the city names or coordinates.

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
pages that display/use its results. The plugin page includes the attribution ("IP geolocation by
DB-IP (CC BY 4.0)", linking to db-ip.com); it covers the City Lite database as well, which is
published under the same licence. If you show a visitor's city or region in your own pages from
`X-Berth-Client-City`/`-Region`, add the same attribution there.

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
- When one ingress does not confirm a route push, the route refresher retries it with its own
  backoff; the manager asks for another full push of the same state no sooner than a minute
  later (a changed setting goes out at once). Databases are unloaded only after the routes that
  used them were confirmed; loading them never waits for that, city headers included.
- Every opted-in host carries the full rule list in its route entry (up to 48 KiB), and one
  push must stay under the 16 MiB limit of the control stream. The geo profiles of one push
  therefore share a 4 MiB budget: when more domains are opted in than fit (about 350 with 249
  countries and 3 regions each; thousands with a short list), the rest, by domain id, are served
  without geographic routing and the panel logs a warning. The wire format is unchanged.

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
