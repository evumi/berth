---
nav: X-Berth 请求头
summary: 响应、发给应用的请求和 Webhook 通知上的 X-Berth-* 头
---
# X-Berth 请求头

Berth 在四个地方读写 `X-Berth-*` 头。边缘会删掉客户端发来的所有 `X-Berth-*` 头（包括写成 `X_Berth_*` 的，CGI、WSGI、Rack 服务器会把它们当成同一个名字），所以只要你的应用只通过 Berth 访问，下面的请求头就可以信任。

## 访客看到的响应头 {#responses}

| 头 | 值 | 出现时机 |
|---|---|---|
| `X-Berth-Id` | `<节点标记>::<部署 ID>::<请求 ID>` | Berth 应答或转发的每个响应 |
| `X-Berth-Error` | 平台错误码 | 仅在 Berth 自己应答的页面上 |
| `X-Berth-Cache` | `HIT`、`MISS`、`STALE`、`REVALIDATED` 或 `BYPASS` | 边缘缓存开启时 |

`X-Berth-Id` 指明应答的入口节点和部署，报告问题时请附上。节点标记是节点 ID 的 SHA-256 前 8 个十六进制字符，不会暴露节点名称或地址。请求 ID 就是应用在 `X-Berth-Request-Id` 中收到的那个。部署 ID 未知时为空；不经过边缘、由 Traefik 直接应答的路由只有前两段（没有请求 ID）。

`X-Berth-Error` 只在 Berth 代替应用应答时出现，应用自己返回的 502 或 504 不会带它。平台错误页默认是 HTML；请求带 `Accept: application/json` 时，响应体是 `{"error":{"code","message","id"}}`。

| 错误码 | 状态码 | 含义 |
|---|---|---|
| `NOT_FOUND` | 404 | 此地址没有对应的应用 |
| `DEPLOYMENT_NOT_READY` | 503 | 还没有健康的实例 |
| `SERVICE_PAUSED` | 503 | 服务已暂停 |
| `PREVIEW_SLEEPING` | 503 | 预览已暂停或正在启动 |
| `PREVIEW_PROTECTED` | 401 | 预览需要登录或分享链接 |
| `EDGE_UNAVAILABLE` | 503 | 该入口节点暂时无法校验受保护的应用 |
| `UPSTREAM_ERROR` | 502 | 应用没有响应 |
| `UPSTREAM_TIMEOUT` | 504 | 应用响应超时 |
| `WAF_BLOCKED` | 403 | 请求被防火墙拦截 |
| `WAF_RATE_LIMITED` | 429 | 请求被防火墙的限速规则拒绝，`Retry-After` 给出重试时间 |
| `WAF_UNAVAILABLE` | 503 | 要求的防火墙检查暂不可用 |
| `REQUEST_RULES_UNAVAILABLE` | 503 | 要求的请求规则暂不可用 |

`X-Berth-Cache` 表示边缘缓存做了什么：

| 值 | 含义 |
|---|---|
| `HIT` | 由未过期的缓存条目返回 |
| `MISS` | 可缓存，但没有条目：已从应用取回 |
| `STALE` | 由过期条目返回，同时在刷新，或应用出错 |
| `REVALIDATED` | 应用确认已存的条目仍然有效 |
| `BYPASS` | 不可缓存，直接放行 |

缓存关闭时没有这个头。前面有 Cloudflare 时，Cloudflare 命中缓存的请求不会到达 Berth，你看到的 `X-Berth-Cache` 和 `X-Berth-Id` 来自当初填充 Cloudflare 缓存的那次请求，请先看 `cf-cache-status`。

## 应用收到的请求头 {#requests}

| 头 | 值 | 出现时机 |
|---|---|---|
| `X-Berth-Request-Id` | 请求 ID，即 `X-Berth-Id` 的最后一段 | 经过边缘时总是有 |
| `X-Berth-Client-IP` | 访客的 IP 地址 | 边缘能确定时 |
| `X-Berth-Client-Country` | 两位国家代码，如 `SG` | 能确定时 |
| `X-Berth-Client-City`、`X-Berth-Client-Region` | 访客所在城市和一级行政区，UTF-8 百分号编码（`Z%C3%BCrich`） | 平台管理员开启城市级请求头且位置已知时 |
| `X-Berth-Client-Latitude`、`X-Berth-Client-Longitude` | 十进制度数，最多 4 位小数 | 同上，成对出现或都不出现 |
| `X-Berth-User` | 已登录访客的邮箱 | 仅在项目开启后 |

- 国家来自经过验证的 Cloudflare 请求或节点的 GeoIP 库。未知时这个头不会出现，不会是空值或 `XX`；客户端 IP 同理。
- 城市、地区和坐标默认关闭。它们只是城市级估算：移动网络常被定位到运营商所在城市，VPN 用户定位到出口，坐标是城市中心。名称需要自行解码（`decodeURIComponent`）。数据来自 DB-IP City Lite（CC BY 4.0），向访客展示时请标注 DB-IP。
- `X-Berth-User` 用于启用了 Berth 登录保护的域名（项目设置的“保护”），并且开启了“把登录用户的邮箱传给应用”（API 中的 `protection.forward_user`）。通过分享链接进入的访客没有 `X-Berth-User`。
- 只有请求经过 Berth 时，这些头才可信。直接连到容器的请求不带它们。
- 响应的 `Vary` 列出 `X-Berth-Client-IP` 或 `X-Berth-Client-Country` 时，边缘不会缓存它，并标记为 `private`；列出城市类头（`X-Berth-Client-City`、`-Region`、`-Latitude`、`-Longitude`）的响应同样如此。如果你用这些头做个性化，请带上对应的 `Vary` 或 `Cache-Control: no-store`，避免共享缓存把响应给到其他访客。

```js
// Node.js
const ip = req.headers['x-berth-client-ip']
const country = req.headers['x-berth-client-country'] // 未知时为 undefined
```

## 应用可以回传的头 {#app}

| 头 | 作用 |
|---|---|
| `X-Berth-Analytics: off` | 边缘不会向这个响应注入统计脚本 |

应用响应里的所有 `X-Berth-*` 头在到达访客前都会被边缘删除，所以应用无法伪造 `X-Berth-Error` 或 `X-Berth-Id`。`X-Berth-Analytics` 会先被读取，再被删除。

## Webhook 通知 {#webhooks}

Webhook 通知渠道会发送带 JSON 正文的 `POST`，并附带这些头：

| 头 | 值 |
|---|---|
| `X-Berth-Event` | 事件类型，如 `deployment.failed`、`deployment.live`（与正文的 `event` 字段相同） |
| `X-Berth-Timestamp` | 发送时的 Unix 时间，单位秒 |
| `X-Berth-Signature` | `sha256=` 加上十六进制的 HMAC-SHA256，对 `<timestamp>.<body>` 计算，密钥是渠道的签名密钥 |
| `X-Berth-Test` | 仅测试发送时为 `1`，正文同时有 `"test": true`，不要据此执行操作 |

请对收到的原始正文字节签名，不要先解析 JSON 再序列化。用常量时间比较，并拒绝超出容差的时间戳（建议 5 分钟）。应答 `429` 或 `5xx` 会重试，其他失败不会。

:::tabs 校验一次投递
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

Berth 自己的脚本 Webhook（向 `/script-webhooks/{org}/{webhook}` 发送带签名的 `POST` 来触发部署）使用相同的 `X-Berth-Timestamp` 和 `X-Berth-Signature` 格式，方向相反：由你签名，Berth 校验。时间戳不能早于 5 分钟，也不能比当前时间晚超过 1 分钟。
