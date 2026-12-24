# Edge HTTP response cache

A per-ingress-node response cache inside the edge proxy (`internal/agent/edge/cache*.go`).
Each node stores responses the backend explicitly allows it to cache. Public bucket download
domains can also use the bucket's cache settings (see "Storage hosts"). Every ordinary
application hostname goes through the edge (ARCHITECTURE "Application error provenance"),
so every public HTTP service can use it.

## What is cached

All of these must hold, else the response passes through with `X-Berth-Cache: BYPASS`:

- request `GET` or `HEAD`, no `Authorization`, no `Range`, no `Upgrade`, no request
  `Cache-Control: no-store`;
- host not protected (gate), not asleep (wake page), not `cache_off` (service setting);
- not an HTML page on a toolbar host (injection happens after the cache; injected output is
  never stored);
- status 200, 203, 204, 301, 308, 404 or 410; no `Set-Cookie`; no `Content-Range`;
- response `Cache-Control` has `public` or a positive `s-maxage`/`max-age`, and none of
  `private`, `no-store`, `no-cache`; `Vary` is not `*`;
- a freshness lifetime > 0 or a validator (`ETag` / `Last-Modified`);
- body ≤ `max_object_mb` (8 MiB default).

A backend opts out entirely with `Cache-Control: no-store`. Only `GET` responses are stored;
a `HEAD` is answered from the `GET` entry when there is one, else proxied and not stored.
Responses varying on `X-Berth-Client-IP`, `X-Berth-Client-Country` or one of the city headers
(`X-Berth-Client-City`, `-Region`, `-Latitude`, `-Longitude`) bypass this cache; old
entries with any of these fields in `Vary` are not reused. Edge also marks such responses `private` to
prevent downstream shared caches from reusing them. Applications that personalize a response
using these headers must declare the corresponding `Vary` or prevent shared caching. Without that
declaration a shared response may be served to other visitors.

## Key

`host + deployment_id + GET + canonical path?query` is the primary key. Query pairs are sorted by
name only: `?a=1&b=2` and `?b=2&a=1` share an entry, while pairs of the same name keep their order
(`?sort=name&sort=date` and `?sort=date&sort=name` can mean different things).
The response's `Vary` names (minus `Accept-Encoding`: most applications answer with plain
bodies, see "Compressed copies") select the stored variant by the request's header values. An entry
whose body carries a `Content-Encoding` is served only to requests whose `Accept-Encoding`
lists it. `deployment_id` in the key makes a new deployment an automatic invalidation; old
entries age out by LRU.

## Storage

In-memory LRU (`memory_mb`, 256 MiB default) for bodies ≤ 512 KiB; larger objects go to disk
only (`<agent data>/edge-cache/`, `disk_mb`, 2 GiB default; 0 disables the disk tier). An
entry carries status, headers, body, stored-at, initial age, freshness lifetime,
`stale-while-revalidate`, `stale-if-error` and validators. Disk entries are `<hash>.meta`
(JSON) + `<hash>.body`, written temp+rename, 0600 in a 0700 directory. On agent restart the
disk index is rebuilt from the metadata; a corrupt or truncated entry is removed. When the
edge stops (an agent restart, so every upgrade) the memory tier is saved to the same directory
and the next process puts those entries back into memory and removes their files; only a crash
or a kill loses the memory tier. The request counters (totals and per host) are kept in
`counters.json` there, saved every minute and at stop, so the hit rate on the node page
continues across restarts. The purges in the saved edge table count as already run when the
table is loaded at start: a purge runs once, when the panel first sends it. The analytics
injection counters (pages that got the snippet, pages left without it by reason, per host)
are kept the same way in `edge-analytics.json` next to the saved edge table; a host that left
the table is dropped from it.

The memory limit counts what an entry really holds: body, headers, keys and bookkeeping (a
redirect without a body is over a kilobyte), so many small responses cannot outgrow it.

Responses still being received or sent count too. The edge reads the origin at the origin's own
pace into a buffer and sends the client from it, so a slow client delays neither the entry nor the
requests waiting for it. These buffers together take at most half of `memory_mb` (one is always
admitted, whatever its size), and stored entries make room for them. A response that finds no room
is proxied without being stored, at its client's pace. A response whose body breaks off is never stored.

The
agent raises its own soft memory limit (128 MiB) by the cache's `memory_mb` and the static hot
cache's 128 MiB when it applies the table, unless the operator set `GOMEMLIMIT`: a live heap over
the limit keeps the garbage collector running and slows every request on the node.

### Compressed copies

The edge can keep a Brotli (`br`) copy of an uncompressed 200 response between 1 KiB and 8 MiB
for compressible types such as text, JSON, JavaScript, XML, SVG and WASM. The first eligible
hit starts background compression. Only one compression runs at a time per node. A busy node
can try again on a later hit. The edge keeps the copy if it saves at least 10% and fits within
512 KiB. Later hits can use it directly, so Traefik avoids compressing the same bytes on every
request. Other clients get the stored representation from the edge. Traefik can still apply
its own `zstd`, `br` or `gzip` compression.

The client must explicitly accept `br` without preferring `identity` or another coding (such as
`zstd` or `gzip`) via RFC 9110 q-values. The edge skips this
transformation if the request or response says `Cache-Control: no-transform` or if the
response carries a digest. It sends a weak ETag for the compressed copy and includes
`Vary: Accept-Encoding` on cacheable compressible responses, including misses and conditional
304 responses.
If the origin changes these restrictions during revalidation, the edge checks the new
headers before reusing a copy.

Compressed copies count toward `memory_mb` (and are reported in `edge_cache_bytes{tier="memory"}`).
Copies of disk entries can use up to a quarter of that budget. Exceeding or reducing the budget
drops the least recently used copies as needed while
keeping the original bodies on disk. A restart discards the compressed copies.

### Measuring compression cost

Run this benchmark from the repository root to compare compressing every memory hit with
serving a warmed Brotli copy of the same 256 KiB JavaScript payload.

```sh
GOTOOLCHAIN=auto go test ./internal/agent/edge -run '^$' -bench '^BenchmarkEdgeCacheBrotliHit$' -benchmem -count=3
```

Both cases use the same Brotli level and verify the decoded body before timing. The benchmark
excludes the initial compression of the cached copy, Traefik, TLS and network I/O. To measure
the effect on a running ingress, warm the URL with a client that accepts Brotli, then check
for `X-Berth-Cache: HIT` and `Content-Encoding: br`. Compare the combined CPU time of Traefik
and the agent per completed request at the same concurrency. Measure a `no-store` response
separately as a control.

## Freshness

Age is RFC 9111 §4.2.3: `max(now − Date, Age) + resident time`, sent as `Age` on every served
entry.

- fresh → `HIT`;
- stale within `stale-while-revalidate` → `STALE`, revalidated in the background (one per
  key, at most 32 per node at once; past that the next request for the key tries again). If the
  origin breaks off mid-body, the stored entry stays. On a host with WAF response inspection the
  request that finds the stale entry revalidates it itself and waits for the origin, because the
  inspection belongs to a client request; the other requests get `STALE` meanwhile;
- stale beyond that → revalidated synchronously with `If-None-Match` / `If-Modified-Since`
  from the stored validators; a 304 refreshes the entry and answers `REVALIDATED`, a new
  response is stored and answers `MISS`;
- origin 5xx, timeout or connect failure within `stale-if-error` (60 s platform default when
  the header is absent) → `STALE`; `must-revalidate` / `proxy-revalidate` disable both stale
  cases, the default included;
- miss → `MISS`; concurrent misses for one key make one origin request (singleflight), the
  others wait and are served from the stored entry. If that response turns out not to be
  cacheable they fetch on their own.

A conditional request (`If-None-Match` / `If-Modified-Since`) matching a fresh entry gets a
304 from the edge without touching the origin. When an origin 304 changes the fields used
to select the stored variant, the edge discards the old entry. A foreground request goes
back to the origin, and a background refresh leaves the cache empty until the next request.

## Purge

- automatic: a new deployment (key), a host leaving the table, its environment sleeping or
  being deleted, or `cache_off` drops that host's entries; disabling the cache drops all;
- manual: `POST /orgs/{org}/services/{service}/cache/purge` `{prefix?}` (member) records a
  purge per hostname of the service and refreshes routes. Purges travel in
  `ApplyRoutes.edge.purge` (`{id, host, prefix}`) for ten minutes; every ingress node executes
  each id once (the ids it ran are kept with the table). A newer purge of a host drops the
  older ones it covers (same prefix, a longer one, or all of them when it has no prefix). A host
  has at most 64 prefixes in the list; the next one becomes a purge of the whole host. Beyond
  2048 entries in all the oldest go first, never those of the request itself. A `PURGE` method
  from backends is out of scope.

A purge also covers the origin requests in flight when it runs: their clients get the response,
but it is not stored.

## Pipeline

`serve.go`: gate → WAF → **cache** → backend pool (geo only picks the backend of a miss) →
toolbar injection (after the cache, never stored). WAF request inspection runs on hits too;
WAF response inspection and script rules only see origin responses.

## Headers

A stored entry keeps the origin's headers including `Date`, minus hop-by-hop headers, `Age`,
`Server` and every `X-Berth-*` header (the `stripBerthHeaders` rule: `X-Berth-Id`,
`X-Berth-Error`, `X-Berth-Cache`, ... are never stored). Every response served from an entry
(HIT, STALE, REVALIDATED and the edge's 304) carries `Age` computed for that serve, a fresh
`X-Berth-Id` for that request (`<node tag>::<deployment id>::<request id>`; the entry's
deployment id is the host's current one by key construction) and `X-Berth-Cache`. The edge's
own `Server-Timing` values (`berth-*`) are not stored either; a served entry carries a fresh
`berth-ingress` and no `berth-upstream` (no origin was asked).

## Observability

- `X-Berth-Cache: HIT | MISS | STALE | REVALIDATED | BYPASS` (absent when the cache is off);
  `MISS` means a storable answer the edge had no entry for (or a 304 to the client's own
  validators); an answer that may not be stored is `BYPASS`, so the hit rate (`HIT`, `STALE`
  and `REVALIDATED` over those plus `MISS`) covers only traffic the cache could have served;
- Prometheus text on the edge's loopback listener, `GET http://127.0.0.1:<edge port>/_berth/metrics`
  with a loopback `Host` (Traefik never routes one there): `edge_cache_requests_total{result}`,
  `edge_cache_bytes{tier}`, `edge_cache_entries{tier}`, `edge_cache_evictions_total`;
  the same page carries the edge's other counters: `edge_analytics_events_refused_total{limit}`
  counts analytics beacons (`POST /_berth/a/event`) answered 503 because the edge was already
  forwarding as many as it may, 16 per hostname (`limit="host"`) and 64 in all (`limit="edge"`).
  A beacon never waits for a slot, and page requests do not use these slots.
  `edge_waf_in_flight`, `edge_waf_capacity`, `edge_waf_queued` and
  `edge_waf_queue_rejected_total{reason="full|timeout|buffering"}` are the WAF request-phase admission
  queue (WAF.md); `edge_waf_response_transactions`, `edge_waf_response_capacity` and
  `edge_waf_response_overflow_total` are the WAF response-inspection admission (WAF.md);
  `edge_waf_rate_keys` and `edge_waf_rate_overflow_total` are the clients the custom-rule rate
  limiter counts and the ones it had no room for (WAF.md "Rate limiting");
  `edge_otel_spans_emitted_total` and `edge_otel_spans_dropped_total{reason="rate_limit|in_flight"}`
  count Berth Edge root spans emitted to `berth-otel` or dropped by edge rate/concurrency caps
  (OTEL.md);
- `EdgeStatus.cache` in Hello and Heartbeat (totals, bytes, per-host hit/miss); `GET /nodes`
  shows it as `edge_cache` so the node page can show hit rate and bytes.

## Behind Cloudflare (or any upstream CDN)

- Two shared caches stack. Cloudflare caches by the same `Cache-Control` (`s-maxage` over
  `max-age`). The edge sends a correct `Age`, so a downstream that honours `Age` shortens its
  own lifetime. Worst case total staleness is edge TTL + CF TTL. Operators who need tighter
  freshness lower `s-maxage` or set the CF edge TTL.
- A CF HIT never reaches the edge. The `X-Berth-Cache`, `X-Berth-Id` and `Age` a client sees
  are the ones CF stored from the request that filled its cache. Read `cf-cache-status` first;
  `X-Berth-Cache` only says what the edge did on a CF MISS, EXPIRED, DYNAMIC or REVALIDATED.
- A Berth purge (deploy, `cache_off`, manual) does not purge CF. Operators purge CF separately
  or keep the CF TTL short, as before this cache existed.
- The key ignores the client IP and the CF headers (`CF-Connecting-IP`, `CF-Ray`,
  `CF-IPCountry`). Entries are shared across CF PoPs: the edge is an origin shield for CF
  cache misses.
- CF sends `Accept-Encoding: gzip, br` to the origin, so encoded entries are served to it as
  usual. Range requests from CF bypass the cache.
- A 304 from the edge refreshes CF's entry.

## Storage hosts

A public bucket's download domain is the one place the cache fills in a lifetime the backend did
not state (the "no forced-caching rules" above is for application hosts). The panel sends such a
domain as an `EdgeHost` with `storage {bucket, prefix, cache{mode, ttl_seconds, swr_seconds,
max_object_mb}, disk_share_mb}` to ingress agents that advertise `Hello.edge_storage`; other
nodes keep routing it to the panel's anonymous proxy. The host is anonymous and read-only. It
ignores every other host control (gate, toolbar, WAF, scripts, geo routing, analytics,
`cache_off`), serves no `/_berth/` endpoint (a bucket may hold such a key), and the S3 service
never sees a visitor's credential.

- **Allow-list.** Only `GET`, `HEAD` and `OPTIONS` (a preflight for anything but `GET`/`HEAD` is
  refused); a non-empty key; no `.` or `..` segment, backslash, NUL or ambiguous escape; query
  parameters only the six `response-*` S3 overrides. Anything else (a presigned URL's signature
  among it, `?uploads`, `?acl`, `?versionId`) is answered 404 and never reaches the service. An
  `Authorization` header is dropped and the request is served as an anonymous one, but never from
  or into the cache (`BYPASS`). Only `Accept`, `Accept-Encoding`, `User-Agent`, `Origin`,
  `Range`, `If-*` and the two CORS preflight headers travel on; `Set-Cookie` never comes back.
- **Rewrite.** `/<key>` becomes `/<bucket>/<prefix><key>` (the host serves nothing outside its
  prefix), keys keep their encoding, and the service is sent its own address as `Host`.
- **Lifetime.** An object's own `Cache-Control` (`public`, `private`, `no-store`, `no-cache`,
  `max-age`, `s-maxage`) wins entirely, and `Expires` is its freshness (the object is only made
  shared-cacheable). Otherwise the bucket's mode fills in: `ttl` adds
  `public, max-age=<ttl>, stale-while-revalidate=<swr>` (default 60 s + 300 s), `revalidate`
  adds `public, max-age=0` (the stored copy is checked with its ETag on every request), `off`
  proxies without a cache. The header is added to what the visitor sees too. The cache key's
  deployment is the host's pseudo id (`stor-<generation>`, see ARCHITECTURE "Project object
  storage"): changing visibility, CORS or the cache setting drops the host's entries.
- **Never stored.** 404, 403 and 410 (a key read before it is written must not be pinned; the
  entry of an object deleted since is dropped at the next revalidation), 206 and any response
  with `Range`, a request with query parameters, a request with credentials, objects larger than
  the bucket's `max_object_mb` (8 by default, up to 256 MiB; they stream through).
  **Range is a pass-through in this version**: video and resumable downloads are not served from
  the cache.
- **Variants.** `Vary: Origin` is added to every cacheable response (the service answers CORS per
  origin, and a copy stored without it would serve its absence). At most 8 variants are kept per
  key, and a response whose `Vary` values exceed 256 bytes is not stored: past the cap the
  response is served from the service every time.
- **Disk share.** Storage hosts together hold at most half of the disk tier, and a host at most
  its `disk_share_mb` (0: no cap beyond that half), evicting their own least recently used
  entries first, so a busy bucket cannot push the applications' pages out.
- **Purge.** `POST /orgs/{org}/projects/{project}/storage/buckets/{bucket}/cache/purge`
  `{prefix?}` (member) records a purge per download domain of the bucket, in the same
  `ApplyRoutes.edge.purge` list as above; the prefix is a path as the visitor requests it.
  Writes to the bucket do not pass through the edge, so an overwrite or delete is not purged by
  itself: the longest an object is served stale is TTL plus stale-while-revalidate; use a
  content-addressed key, `revalidate` mode or a purge when that is too long. A bucket that turns
  private leaves the table with the next push; objects cached before it reached a node can be
  served until then (seconds).
- **Settings.** `GET/PUT /orgs/{org}/projects/{project}/storage/buckets/{bucket}/cache`
  (API.md "Object storage"); a bucket that never saved one has `ttl`, 60 s, 300 s, 8 MiB.

## Configuration

Platform setting `edge_cache` (`GET/PUT /platform/edge-cache`, system settings like WAF):
`{enabled, memory_mb, disk_mb, max_object_mb}`, defaults `true, 256, 2048, 8`. Delivered in
`ApplyRoutes.edge.cache`; an absent message means defaults, so a panel without the field
leaves agents on defaults and an agent without it ignores the field. Per service:
`GET/PUT /orgs/{org}/services/{service}/cache` `{off}` delivered as `EdgeHost.cache_off`.

Console: Edge page "HTTP cache" tab (`/o/{org}/edge?tab=cache`); service settings "Cache" switch and "Purge
cache" button; node page hit rate and bytes for ingress nodes.
