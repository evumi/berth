# Edge overview

A platform page that answers "what is every ingress node's edge doing right now". Console
sidebar entry **Edge** (platform admins), route `/o/{org}/edge`. API
`GET /platform/edge/overview` (docs/API.md "Edge overview").

The page polls the endpoint every ten seconds. Nothing on it is polled from the agents. Every
number comes from the node's Hello and its last heartbeat, or from the panel's own managers.

## Tabs

- **Overview**: the totals, the cache capacity header and one row per node (below).
- **HTTP cache**: the platform cache settings (docs/EDGE-CACHE.md) and the per-node cache
  stats. The cache is part of the edge, so this is its only settings page.
- WAF and geo routing are plugins. Their settings stay on the plugins page
  (`/plugins?plugin=waf|geo`). The overview only shows their state per node.

## Header

- **Ingress nodes**: nodes serving ingress. **Activating**: nodes being promoted
  (`ingress_phase` set and not `failed`). **Failed**: promotions that failed. **Connected**:
  listed nodes with a live control stream.
- **Cache capacity**: entries, memory bytes and disk bytes summed over the connected ingress
  nodes that report a cache (the same nodes the cache tab lists). The limits are the platform
  setting `memory_mb` / `disk_mb` times those nodes. A link opens the cache tab. Purge stays
  per service (docs/EDGE-CACHE.md).

## Rows

A row exists for every node that serves ingress or was asked to (`ingress`, or
`ingress_phase` set). Worker nodes have none.

| Row | Source | "Unknown" when |
|---|---|---|
| State badge | `ingress`, `ingress_phase`, connected, `edge.running` | never |
| agent | `Node.version` from Hello | never (empty before the first Hello) |
| Edge | `Heartbeat.edge` (`running`, `port`, `error`) | not connected, or no heartbeat yet |
| Control | `agentsrv.ControlStatus`: path from the peer address the panel sees (`mesh` inside the tailnet ranges, else `public`), `remote_addr`, the last switch error (docs/CONTROL-PLANE-OVER-MESH.md) | not connected |
| HTTP/3 | `EdgeStatus.http3`: the agent reads `--entrypoints.websecure.http3` from the `berth-traefik` container at Hello and sets it after an ingress upgrade | agent older than the field, not connected, or no Traefik container the agent can inspect |
| Compression | the panel attaches `berth-compress` to every router it renders (`routing.CompressionEnabled`), so a connected ingress node compresses | not connected, or not yet an ingress node |
| Cache | `EdgeStatus.cache` as `GET /nodes` `edge_cache`: hit rate, memory + disk bytes | not connected, or the agent has no cache |
| Firewall | the WAF view's row for the node (state, version, error as the WAF tab shows them), `profiles` and `blocked_24h` from the agent's status JSON, `dropped_profiles` from the edge | row absent without the WAF manager. `profiles` and `blocked_24h` null on an older agent |
| Geo | the geo view's row for the node (state as the geo tab classifies it), database age from `loaded_at_unix` in the agent's geo status JSON | row absent without the geo manager. Age null unless the database is ready on an agent that reports the load time |
| Requests | `agentsrv.HTTPRate`: application requests per second between the node's last two Traefik scrapes (`Heartbeat.router_http`) | fewer than two consecutive scrapes of one Traefik lifetime, or the last one older than a minute |

Unknown is a value, never zero. The API carries it as the string `"unknown"` for the
tri-states (`http3`, `compression`) and as `null` for the rest.

## What the agent reports

- `EdgeStatus.http3` (optional bool, field 5). Read once per Hello from the container's
  arguments. The ingress upgrade sets it from the mode it configured. Absent on older agents.
- WAF status JSON: `blocked_24h` (a rolling window of hourly buckets, the 24 whole hours
  before the current one plus the current one) and `profiles` (the profiles the node holds).
  Absent on older agents. `blocked` stays the cumulative count since the agent started.
- Geo status JSON: `loaded_at_unix`, when the database now serving lookups was loaded into
  the agent process. Absent on older agents. The panel's geo manager ignores it, so it never
  changes the activation key.

## Older panels and agents

A panel without the endpoint answers 404 and the console page shows an error. An agent that
predates a field leaves it unset. The panel never guesses from a version string.
