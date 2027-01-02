# Security events from applications

Status: **built** (items 1–3 below); how it works now is in [WAF.md](../WAF.md) "Events from the
application". Item 4, the Cloudflare IP list, is not built.

Attack detection ([WAF.md](../WAF.md) "Attack detection") sees statuses, methods and paths. It cannot
know that a request answered with 200 was the third throwaway account from one address. The
application knows. This lets it say so, as one more signal, without giving it power over other
projects or over the firewall itself.

## What an application reports

`POST /_berth/security-events` on the application's own hostname, from its server:

```json
{"id":"01J…","at":"2027-01-02T10:00:00Z","type":"signup_abuse","client_ip":"203.0.113.66","severity":"medium","count":1}
```

| Field | |
|---|---|
| `id` | unique for the event, up to 64 characters; the same one again is accepted and ignored |
| `type` | `captcha_abuse`, `login_failure`, `signup_abuse`, `invite_limit`, `account_anomaly`, `plan_violation` |
| `client_ip` | the visitor's address as the edge gave it to the application |
| `severity` | `low`, `medium`, `high`: 2, 6, 12 points |
| `count` | 1–100 |

No account name, mail address, key, path or free text: an unknown field is refused. Berth does not
infer identities.

## Authentication, scope and replay

- **Key.** A per-environment key, made on the WAF page, shown once and injected as a secret
  variable (`BERTH_SECURITY_EVENTS_KEY`). Two can be valid during a rotation. The edge gets only
  what it needs to verify, over the mTLS stream.
- **Signature.** `Berth-Signature: t=<unix>,k=<key id>,v1=<HMAC-SHA256(key, t + "." + body)>`, compared
  in constant time. Visitors cannot sign, so the public path is harmless to them.
- **Scope.** The environment comes from the key and must be the hostname's. A body cannot name an
  organization, project or environment. An event scores only in its own environment; the ban scope
  stays the one in the settings.
- **Replay.** `t` may be at most 5 minutes off. Each node keeps the IDs of that time per environment,
  up to 10,000. Event IDs travel with the panel's stream, so a replay to another node counts once.
- **Limits.** 20 events a second per key, 16 KiB a body, at most 50 events in one. Over that: `429`.

## How it counts

A signal `app` with a cap of 80, below the ban score: an application's report alone never bans, at
least one observation of the edge must agree. Addresses that attack detection never bans (private,
Cloudflare, trusted proxies, `allow_ips`) are ignored. A wrong or stolen key can therefore at worst
push a client of one environment to the limit level, unless the edge itself sees refused requests from it.

Every type can be turned off per environment. Detections show `app` with its count and type.

## Order of work

1. Key, verification and the `app` signal in observe mode, with tests for forged, late, repeated and
   cross-environment events.
2. Helper in the JavaScript SDK; examples for sign-up and invitation limits.
3. Counting an event once over all nodes through the panel.
4. Separately, and optional: passing bans to a Cloudflare IP list with a token the owner provides.
