---
nav: 访客地址
summary: 网站前面有代理时怎么认出真正的访客；用签名让你的 Cloudflare Worker 告诉 Berth 是谁在访问
---
# 访客是谁

封禁、限速、攻击检测都按访客地址算。如果请求是经过别人转一道的，Berth 看到的可能是中间人的地址。

- **直接访问，或用 Cloudflare 代理**：不用设置。
- **用别的 CDN 或代理**：请平台管理员填好[自定义代理](/docs/platform/waf#visitor-ip)。
- **你自己写的 Cloudflare Worker 去请求你的服务**：Cloudflare 往往只给一个所有 Worker 共用的地址。设置下面的网关密钥。

## 共用地址会怎样 {#shared}

事件的 IP 来源写着“不是访客”时，这个地址背后是很多人。请求照常检查，但不会因此给它打分或封禁。你写的限速规则仍把它们当成同一个人。

## 让 Worker 说明访客是谁 {#gateway}

```diagram:sequence
title: 带签名的访客地址
actors: 访客 | 你的 Worker | Berth 节点 | 你的程序
访客 -> 你的 Worker: 打开网站
你的 Worker -> 你的 Worker: 读取访客地址并签名
你的 Worker -> Berth 节点: 转发请求和签名
Berth 节点 -> Berth 节点: 验证签名
Berth 节点 -> 你的程序: X-Berth-Client-IP 是访客
```

1. 在项目的**防火墙**页找到**网关密钥**，给这个服务和环境新建一个。密钥只显示一次。
2. 存进 Worker 的机密，不要写进代码：

```bash
npx wrangler secret put BERTH_GATEWAY_KEY
```

3. 部署下面的 Worker，把域名改成你的：

```js
// 你的 Berth 服务域名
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

5. 访问一次网站。之后的事件里IP 来源应是“网关签名验证过”，也可以在事件详情里核对地址。

你的程序从请求头 `X-Berth-Client-IP` 读访客地址。

## 换密钥或撤销 {#rotate}

换密钥：新建第二个，更新 Worker 的机密，确认正常后删掉旧的。撤销：删掉密钥，请求照常进来，只是不再相信 Worker 说的地址。

## 签名没生效 {#troubleshooting}

签名不对时请求**不会被拒绝**，只是按普通请求处理。检查：

- 密钥是不是这个服务、这个环境的。
- Worker 里的域名是不是请求真正发往的那个。
- Worker 和 Berth 之间有没有别的东西改写了路径或参数。
- 节点时间是否准确。

> 密钥能冒充任何访客地址，只放在你自己的网关里，不要交给应用程序或前端。

格式和上限在[防火墙参数](/docs/platform/waf-reference#gateway)里。
