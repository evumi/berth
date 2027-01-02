---
nav: Visitor addresses
summary: How the real visitor is recognised behind a proxy, and how your Cloudflare Worker can tell Berth who is visiting with a signature
---
# Who is the visitor

Blocks, rate limits and attack detection all go by the visitor's address. When something passes the request on, Berth may see the address of the one in the middle.

- **Direct visits, or Cloudflare as a proxy:** nothing to set up.
- **Another CDN or proxy:** ask the platform administrator to set up a [custom proxy](/docs/platform/waf#visitor-ip).
- **A Cloudflare Worker of your own calling your service:** Cloudflare often gives only one address that all Workers share. Set up a gateway key, below.

## What a shared address means {#shared}

When the IP source of an event says it is not a visitor, many people are behind that address. Requests are inspected as usual, but the address is never scored or banned for it. Your rate rules still count it as one visitor.

## Let the Worker say who is visiting {#gateway}

```diagram:sequence
title: A signed visitor address
actors: Visitor | Your Worker | Berth node | Your program
Visitor -> Your Worker: Opens the site
Your Worker -> Your Worker: Reads the address and signs it
Your Worker -> Berth node: Request with signature
Berth node -> Berth node: Verifies the signature
Berth node -> Your program: X-Berth-Client-IP is the visitor
```

1. On the project's **Firewall** page find **Gateway keys** and create one for this service and environment. The key is shown once.
2. Store it as a secret of the Worker, not in the code:

```bash
npx wrangler secret put BERTH_GATEWAY_KEY
```

3. Deploy this Worker with your own domain:

```js
// The domain of your Berth service
const SERVICE_HOST = 'app.example.com'

export default {
  async fetch(request, env) {
    const url = new URL(request.url)
    url.hostname = SERVICE_HOST
    const forward = new Request(url, request)
    forward.headers.delete('X-Berth-Gateway')

    const ip = request.headers.get('CF-Connecting-IP')
    if (ip) {
      forward.headers.set('X-Berth-Gateway', await sign(env.BERTH_GATEWAY_KEY, ip, forward.method, url))
    }
    return fetch(forward, { redirect: 'manual' })
  },
}

async function sign(key, ip, method, url) {
  // <id>.<secret>
  const dot = key.indexOf('.')
  const id = key.slice(0, dot)
  const secret = key.slice(dot + 1)

  const t = Math.floor(Date.now() / 1000)
  const nonce = crypto.randomUUID()
  const pathAndQuery = url.href.slice(url.origin.length)
  const message = ['berth-gateway-v1', t, nonce, ip, method, url.hostname.toLowerCase(), pathAndQuery].join('\n')

  const encoder = new TextEncoder()
  const hmacKey = await crypto.subtle.importKey('raw', encoder.encode(secret), { name: 'HMAC', hash: 'SHA-256' }, false, ['sign'])
  const mac = await crypto.subtle.sign('HMAC', hmacKey, encoder.encode(message))
  const hex = Array.from(new Uint8Array(mac), (b) => b.toString(16).padStart(2, '0')).join('')

  return `k=${id},t=${t},n=${nonce},ip=${ip},v1=${hex}`
}
```

5. Open the site once. New events should show **Verified by your gateway** as the IP source.

Your program reads the visitor's address from the `X-Berth-Client-IP` request header.

## Change or revoke the key {#rotate}

To change it, create a second key, update the Worker secret, and delete the old one when all is well. To revoke, delete the key: requests keep coming in, and the address the Worker names is no longer believed.

## The signature has no effect {#troubleshooting}

A wrong signature **does not get a request refused**. It is treated as an ordinary request. Check:

- The key belongs to this service and this environment.
- The domain in the Worker is the one the request is really sent to.
- Nothing between the Worker and Berth rewrites the path or the query.
- The clock of the node is right.

> The key can stand in for any visitor address. Keep it in your own gateway, never in the application or the front end.

The format and limits are in the [firewall reference](/docs/platform/waf-reference#gateway).
