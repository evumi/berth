---
nav: X-Berth headers
summary: The X-Berth-* headers on responses, on requests to your app, and on webhook notifications
---
# X-Berth headers

Berth reads and writes `X-Berth-*` headers in four places. The edge removes every `X-Berth-*` header a client sends (also spelled `X_Berth_*`, which CGI, WSGI and Rack servers read as the same name), so the request headers below can be trusted when your app is reached only through Berth.

## Response headers visitors see {#responses}

| Header | Value | Present |
|---|---|---|
| `X-Berth-Id` | `<node tag>::<deployment id>::<request id>` | every response Berth answers or forwards |
| `X-Berth-Error` | platform error code | only on pages Berth answers itself |
| `X-Berth-Cache` | `HIT`, `MISS`, `STALE`, `REVALIDATED` or `BYPASS` | when the edge cache is on |

`X-Berth-Id` names the ingress node and the deployment that answered. Quote it when you report a problem. The node tag is the first 8 hex characters of the SHA-256 of the node id, so no node name or address is exposed. The request id is the one your app receives in `X-Berth-Request-Id`. The deployment id is empty when unknown, and routes Traefik serves without the edge end after the deployment id (no request id).

`X-Berth-Error` is set only when Berth answers instead of your app. Your app's own 502 or 504 never carries it. Platform error pages are HTML; with `Accept: application/json` the body is `{"error":{"code","message","id"}}`.

| Code | Status | Meaning |
|---|---|---|
| `NOT_FOUND` | 404 | no application at this address |
| `DEPLOYMENT_NOT_READY` | 503 | no healthy instance yet |
| `SERVICE_PAUSED` | 503 | the service is paused |
| `PREVIEW_SLEEPING` | 503 | the preview is paused or starting |
| `PREVIEW_PROTECTED` | 401 | the preview needs a sign-in or a share link |
| `EDGE_UNAVAILABLE` | 503 | this ingress node cannot check a protected application yet |
| `UPSTREAM_ERROR` | 502 | the application did not answer |
| `UPSTREAM_TIMEOUT` | 504 | the application took too long |
| `WAF_BLOCKED` | 403 | the request was blocked by the firewall |
| `WAF_RATE_LIMITED` | 429 | a firewall rate rule refused the request; `Retry-After` says when to retry |
| `WAF_UNAVAILABLE` | 503 | a required firewall check is unavailable |
| `REQUEST_RULES_UNAVAILABLE` | 503 | required request rules are unavailable |

`X-Berth-Cache` says what the edge cache did:

| Value | Meaning |
|---|---|
| `HIT` | served from a fresh entry |
| `MISS` | cacheable, but there was no entry: fetched from the app |
| `STALE` | served from an expired entry while it is refreshed or the app fails |
| `REVALIDATED` | the app confirmed the stored entry is still valid |
| `BYPASS` | not cacheable, passed through |

The header is absent when the cache is off. Behind Cloudflare, a Cloudflare cache hit never reaches Berth, so the `X-Berth-Cache` and `X-Berth-Id` you see come from the request that filled Cloudflare's cache. Read `cf-cache-status` first.

## Request headers your app receives {#requests}

| Header | Value | Present |
|---|---|---|
| `X-Berth-Request-Id` | the request id, the last part of `X-Berth-Id` | always, through the edge |
| `X-Berth-Client-IP` | the visitor's IP address | when the edge can resolve it |
| `X-Berth-Client-Country` | two-letter country code such as `SG` | when it can be established |
| `X-Berth-Client-City`, `X-Berth-Client-Region` | the visitor's city and first-level region, percent-encoded UTF-8 (`Z%C3%BCrich`) | only when a platform admin turned on city headers, and the location is known |
| `X-Berth-Client-Latitude`, `X-Berth-Client-Longitude` | decimal degrees with at most 4 decimals | same as above, both or neither |
| `X-Berth-User` | the signed-in visitor's email | only when the project opts in |

- The country comes from a verified Cloudflare request or the node's GeoIP database. When it is unknown the header is absent, never an empty value or `XX`. Client IP is absent in the same way.
- City, region and coordinates are off by default. They are city-level estimates: mobile networks often resolve to the carrier's city, VPN users to the exit's, and the coordinates are the city's centre. Decode the names (`decodeURIComponent`). The data is DB-IP City Lite (CC BY 4.0): credit DB-IP if you show it to visitors.
- `X-Berth-User` is sent for hostnames behind Berth sign-in (project settings, Protection), when "Pass the signed-in user's email to the app" is on (`protection.forward_user` in the API). Visitors who arrive with a share link get no `X-Berth-User`.
- These headers are trustworthy only when requests reach your app through Berth. A direct connection to the container does not carry them.
- A response whose `Vary` lists `X-Berth-Client-IP` or `X-Berth-Client-Country` skips the edge cache and is marked `private`; so does one that lists a city header (`X-Berth-Client-City`, `-Region`, `-Latitude`, `-Longitude`). If you personalize a response with these headers, send that `Vary`, or `Cache-Control: no-store`, so a shared response is not served to other visitors.

```js
// Node.js
const ip = req.headers['x-berth-client-ip']
const country = req.headers['x-berth-client-country'] // undefined when unknown
```

## Headers your app may send back {#app}

| Header | Effect |
|---|---|
| `X-Berth-Analytics: off` | the edge does not inject the analytics script into this response |

The edge strips every `X-Berth-*` header from your app's response before it reaches the visitor, so an app cannot fake `X-Berth-Error` or `X-Berth-Id`. `X-Berth-Analytics` is read first and then removed.

## Webhook notifications {#webhooks}

A webhook notification channel sends `POST` with a JSON body and these headers:

| Header | Value |
|---|---|
| `X-Berth-Event` | event kind, such as `deployment.failed` or `deployment.live` (also the `event` field of the body) |
| `X-Berth-Timestamp` | Unix time in seconds when it was sent |
| `X-Berth-Signature` | `sha256=` followed by the hex HMAC-SHA256 of `<timestamp>.<body>`, keyed with the channel's signing secret |
| `X-Berth-Test` | `1` on a test send only; the body also has `"test": true`. Do not act on it |

Sign the raw body bytes, exactly as received, before parsing JSON. Compare in constant time and reject timestamps outside a tolerance (5 minutes is a good default). A `429` or `5xx` answer is retried; other failures are not.

:::tabs Verify a delivery
### Node.js

```js
import { createHmac, timingSafeEqual } from 'node:crypto'

export function verify(secret, headers, rawBody) {
  const ts = headers['x-berth-timestamp']
  if (!/^\d+$/.test(ts ?? '') || Math.abs(Date.now() / 1000 - Number(ts)) > 300) return false
  const want = 'sha256=' + createHmac('sha256', secret).update(`${ts}.`).update(rawBody).digest('hex')
  const got = headers['x-berth-signature'] ?? ''
  return got.length === want.length && timingSafeEqual(Buffer.from(got), Buffer.from(want))
}
```

### Go

```go
import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"time"
)

func verify(secret []byte, h http.Header, body []byte) bool {
	ts := h.Get("X-Berth-Timestamp")
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || time.Since(time.Unix(sec, 0)).Abs() > 5*time.Minute {
		return false
	}
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(ts + "."))
	m.Write(body)
	want := "sha256=" + hex.EncodeToString(m.Sum(nil))
	return hmac.Equal([]byte(h.Get("X-Berth-Signature")), []byte(want))
}
```
:::

Berth's own script webhooks (a signed `POST` to `/script-webhooks/{org}/{webhook}` that triggers a deploy) use the same `X-Berth-Timestamp` and `X-Berth-Signature` format, in the other direction: you sign, Berth verifies. The timestamp must be at most 5 minutes old and at most 1 minute ahead.
