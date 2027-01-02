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
- Events are kept for 7 days, without paths or content.
- A project holds up to 50 custom rules.
- A manual block lasts up to 366 days or for good. The widest range is `/16` for IPv4 and `/32` for IPv6.
- One report holds up to 50 events and 16 KB. Each key may send 20 a second.
- gRPC is not covered by detection.

## Command line {#cli}

[waf get](/docs/commands/waf-get), [waf set](/docs/commands/waf-set), [waf events](/docs/commands/waf-events), [waf rule-add](/docs/commands/waf-rule-add), [waf presets](/docs/commands/waf-presets), [waf detections](/docs/commands/waf-detections), [waf release](/docs/commands/waf-release), [waf ip-blocks](/docs/commands/waf-ip-blocks), [waf ip-block](/docs/commands/waf-ip-block), [waf ip-unblock](/docs/commands/waf-ip-unblock), [waf event-key-create](/docs/commands/waf-event-key-create). The platform switch is [platform waf-set](/docs/commands/platform-waf-set).
