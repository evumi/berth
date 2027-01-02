---
nav: Firewall reference
summary: Scores, defaults, rule numbers, limits and commands of the firewall, for tuning and troubleshooting
---
# Firewall reference

You do not need this page day to day. Come here to change a number or to understand an entry.

## Points for each behaviour {#scores}

| Behaviour | Points each | At most |
|---|---|---|
| A request carries an attack pattern | 12 | 80 |
| A link points inside | 12 | 80 |
| Probing a scanner path | 8 | 80 |
| An unsupported method | 6 | 30 |
| App event (low / medium / high) | 2 / 6 / 12 | 80 |
| Over a rate rule | 2 | 30 |
| 401, 403 (weak) | 2 | 40 |
| One refused page after another (weak) | 2 | 45 |
| 404 (weak) | 1 | 30 |
| Many addresses probe for the same thing | 15 | 15 |

- Weak behaviour counts only when at least 30% of 20 or more requests are refused, and it only ever records.
- A limit or a ban also needs at least 24 points from other behaviour.
- The score is taken over 1, 5, 15 and 60 minutes and 24 hours. Longer windows ask for more (90%, 100%, 110%, 115%, 130%), so a ban at 94 points within a minute is normal.

## Numbers you can change {#defaults}

Use the settings button beside the environment.

| Setting | Default | Range |
|---|---|---|
| Record / rate limit / ban scores | 30 / 60 / 100 | Up to 1000 |
| Requests a minute when limited | 30 | Counted by each ingress server |
| First / second / later bans | 15 / 60 / 1440 minutes | Up to 1440 |
| Kinds of behaviour needed to ban | 2 | |
| Addresses that count as scanning together | 5 | 2 to 64 |
| Allowed IPs | Empty | Up to 100 |
| Exempt paths | Empty | Up to 32 |
| Ban covers | This environment | Or the project; only an owner can choose the organization |

A repeat counts as one within 24 hours. A ban you released does not count. An IPv6 visitor is its `/64` network.

## Rule numbers for internal links {#ssrf-rules}

| Number | The link points to |
|---|---|
| `999911` | The metadata address of a cloud server |
| `999912` | A private, local or reserved address. Recorded, no points |
| `999913` | An internal address in disguise, such as one written as a whole number |
| `999914` | A dangerous protocol such as `file:` or `gopher:` |
| `999915` | A site made for detecting calls back from servers |

## Other switches under Protection {#switches}

| Switch | Meaning |
|---|---|
| Paranoia level | 1 to 4. Higher is stricter, with more false alarms |
| When inspection is unavailable | Let requests in or refuse them when the firewall itself fails. The platform default lets them in |
| Inspect response status and headers | Also checks what your site answers, never the content |
| Allow berth.json configuration | The configuration in your repository can make rules stricter, never looser |

## Limits {#limits}

- Only the first 128 KB of a request body is checked. A request with more than 4000 parameters is refused.
- Events are kept for 7 days, without full paths, queries or content, only the shape of a path with IDs removed.
- A project holds up to 50 custom rules.
- A manual block lasts up to 366 days or for good. The widest range is `/16` for IPv4 and `/32` for IPv6.
- One report holds up to 50 events and 16 KB. Each key may send 20 a second.
- gRPC is not covered by detection.

## API routes {#api-routes}

- Up to 50 per project, each with up to 10 content types. Methods are limited to `GET HEAD POST PUT PATCH DELETE OPTIONS`.
- A route widens two rules only: `911100` (method) and `920420` (content type). All others stay, including `921150`.
- A path is compared exactly, or with everything under it. Form, multipart and XML types cannot be inspected as JSON.
- A route for one service costs the firewall plugin memory for one more rule set (a node holds up to 32).

## Gateway keys {#gateway}

The request header:

```text
X-Berth-Gateway: k=<key id>,t=<unix seconds>,n=<nonce>,ip=<visitor address>,v1=<hex HMAC-SHA256>
```

The signed text is `berth-gateway-v1`, `t`, `n`, `ip`, the method, the host in lower case without port, and the path with query, joined by newlines. The key value is `<id>.<secret>`, and the HMAC key is the text of `secret` itself.

- The time may differ by 1 minute. A nonce is 16 to 64 letters, digits, `_` or `-`, and works once.
- Up to 2 keys per service and environment.
- A node remembers up to 400,000 nonces, 120,000 for one key. A key sustaining more than about 500 requests a second on one node has the excess treated as unsigned.
- Replay protection is per node: another ingress node still accepts the same signature once within that minute.

## Where an address comes from {#sources}

| Code | Meaning | Stands for one visitor |
|---|---|---|
| `direct` | Direct visit | Yes |
| `cloudflare` | Through Cloudflare | Yes |
| `forwarded` | Through a proxy you configured | Yes |
| `gateway` | Signed by your gateway | Yes |
| `shared` | Shared exit | No |
| `proxy` | The proxy named no visitor | No |

The shared address of Cloudflare Workers calling another zone is `2a06:98c0:3600::103`.

## Inspection timeouts {#timeouts}

- Time limit: the platform's inspection timeout (50 ms by default) plus 20 ms for each KB of body.
- As many requests are inspected at once as the plugin has CPUs, plus one. Bodies of 4 KB or more take at most one fewer than that.
- Up to 256 wait at the edge. A body has 5 seconds to arrive.
- Inspection time covers the last hour. A node counts up to 200 services and reports the 50 busiest. A restart clears it.
- Events also carry the source, the connecting address, the shape of the path, the content type and request IDs.

| Code | Reason | Counts as timeout |
|---|---|---|
| `ok` | Inspected | |
| `partial` | The body is over the limit: its start was inspected, then it was let through | |
| `client_canceled` | Client left first | |
| `buffer_full` | Too many bodies being received at once | |
| `body_timeout` | Client sent its body too slowly | |
| `queue_full` | Queue full | |
| `queue_timeout` | Timed out in the queue, or too little time was left when its turn came | Yes |
| `engine_wait` | Timed out waiting inside the engine | Yes |
| `engine_run` | Timed out while rules ran | Yes |
| `reload` | Timed out while new rules loaded | Yes |
| `rpc` | The engine process did not answer | |
| `profile` | The node has no rules for this host | |
| `engine_error` | The engine refused the request | |
| `no_engine` | No engine installed on the node | |

## How much traffic it takes {#capacity}

Measured on one ingress node with 6 vCPUs, 4 of them for the firewall:

| Requests | A second |
|---|---|
| From a banned address | about 9,100 |
| The same as one in the last minute | about 5,200 |
| New page requests, fully inspected | about 2,400 |
| 1 KB of JSON, fully inspected | about 1,190 |
| 3 KB of JSON, fully inspected | about 640 |

If that is not enough, give the plugin more CPU first, then add ingress nodes. An attack of 100,000 requests a second belongs at a CDN or your provider's filter.

## Command line {#cli}

[waf get](/docs/commands/waf-get), [waf set](/docs/commands/waf-set), [waf events](/docs/commands/waf-events), [waf rule-add](/docs/commands/waf-rule-add), [waf presets](/docs/commands/waf-presets), [waf detections](/docs/commands/waf-detections), [waf release](/docs/commands/waf-release), [waf ip-blocks](/docs/commands/waf-ip-blocks), [waf ip-block](/docs/commands/waf-ip-block), [waf ip-unblock](/docs/commands/waf-ip-unblock), [waf event-key-create](/docs/commands/waf-event-key-create), [waf routes-observed](/docs/commands/waf-routes-observed), [waf routes-preview](/docs/commands/waf-routes-preview), [waf gateway-keys](/docs/commands/waf-gateway-keys), [waf gateway-key-create](/docs/commands/waf-gateway-key-create), [waf gateway-key-remove](/docs/commands/waf-gateway-key-remove), [waf health](/docs/commands/waf-health). Routes themselves are saved with `waf set --api-routes`. The platform switch is [platform waf-set](/docs/commands/platform-waf-set).
