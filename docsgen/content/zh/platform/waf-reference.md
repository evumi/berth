---
nav: 防火墙参数
summary: 防火墙的分数、默认值、规则编号、上限和命令，需要调整或排查时查阅
---
# 防火墙参数

平时用不到这一页。想调整数值，或者看不懂某条记录时再来查。

## 每种行为加多少分 {#scores}

| 行为 | 每次加分 | 最多 |
|---|---|---|
| 请求里带攻击特征 | 12 | 80 |
| 链接指向内网 | 12 | 80 |
| 探测扫描路径 | 8 | 80 |
| 不支持的请求方法 | 6 | 30 |
| 应用上报（轻 / 中 / 重） | 2 / 6 / 12 | 80 |
| 超过限速规则 | 2 | 30 |
| 401、403（轻行为） | 2 | 40 |
| 换着地址试被拒的页面（轻行为） | 2 | 45 |
| 404（轻行为） | 1 | 30 |
| 很多地址在做同样的探测 | 15 | 15 |

- 轻行为只在 20 个以上请求里有 30% 被拒时才计分，而且只会让访客被记录。
- 限速和封禁还要求至少 24 分来自其他行为。
- 分数按 1、5、15、60 分钟和 24 小时分别计算。时间越长，要求的分数越高（90%、100%、110%、115%、130%），所以 1 分钟内 94 分就被封是正常的。

## 可以改的数值 {#defaults}

点环境旁的设置按钮修改。

| 设置 | 默认 | 范围 |
|---|---|---|
| 记录 / 限速 / 封禁分数 | 30 / 60 / 100 | 最高 1000 |
| 限速后每分钟请求数 | 30 | 每台入口服务器分别计算 |
| 第一次 / 第二次 / 之后封禁多久 | 15 / 60 / 1440 分钟 | 最长 1440 |
| 封禁需要几种行为 | 2 | |
| 多少个地址算一起扫描 | 5 | 2 到 64 |
| 白名单 IP | 空 | 最多 100 个 |
| 免检路径 | 空 | 最多 32 条 |
| 封禁范围 | 当前环境 | 可改成项目；团队范围只有所有者能选 |

24 小时内再犯才算第二次。手动解除的不算。IPv6 按 `/64` 网段算一个访客。

## 内网链接的规则编号 {#ssrf-rules}

| 编号 | 链接指向 |
|---|---|
| `999911` | 云服务器的元数据地址 |
| `999912` | 内网、本机和保留地址。只记录，不加分 |
| `999913` | 换了写法的内网地址，例如写成一个整数 |
| `999914` | `file:`、`gopher:` 等危险协议 |
| `999915` | 专门探测服务器回连的网站 |

## 防护设置里的其他开关 {#switches}

| 开关 | 意思 |
|---|---|
| 防护等级 | 1 到 4，越高越严，误报也越多 |
| 检查不可用时 | 防火墙自己出故障时放行还是拒绝。平台默认放行 |
| 检查响应状态和响应头 | 连网站返回的状态和响应头一起检查，不看内容 |
| 允许 berth.json 配置 | 代码仓库里的配置可以让规则更严，不能放松 |

## 上限 {#limits}

- 请求内容只检查前 128 KB。超过 4000 个参数的请求会被拒绝。
- 命中事件保留 7 天，不保存完整路径、参数和内容，只留一个抹掉编号的路径轮廓。
- 每个项目最多 50 条自定义规则。
- 手动封禁最长 366 天或永久，网段最大 IPv4 `/16`、IPv6 `/32`。
- 上报一次最多 50 个事件、16 KB，每个密钥每秒 20 个。
- 检测不包括 gRPC。

## API 路由 {#api-routes}

- 每个项目最多 50 条，每条最多 10 种内容类型。方法限 `GET HEAD POST PUT PATCH DELETE OPTIONS`。
- 只放宽两条规则：`911100`（请求方法）和 `920420`（内容类型）。其他规则不变，包括 `921150`。
- 路径按“完全一致”或“包括下级路径”比较。表单、multipart、XML 类型不能按 JSON 检查。
- 指定了服务的路由会让防火墙插件多占一份内存（每台节点最多 32 份规则）。

## 网关密钥 {#gateway}

请求头格式：

```text
X-Berth-Gateway: k=<密钥 ID>,t=<秒级时间戳>,n=<随机串>,ip=<访客地址>,v1=<十六进制 HMAC-SHA256>
```

签名内容依次是 `berth-gateway-v1`、`t`、`n`、`ip`、请求方法、小写域名（不带端口）、路径和参数，用换行连接。密钥值是 `<id>.<secret>`，HMAC 密钥就是 `secret` 这段文字本身。

- 时间偏差不超过 1 分钟。随机串 16 到 64 个字母、数字、`_` 或 `-`，只能用一次。
- 每个服务在每个环境最多 2 个密钥。
- 每台节点最多记住 400000 个随机串，每个密钥 120000 个。单个密钥在一台节点上持续超过每秒约 500 个请求时，超出的按未签名处理。
- 防重放只在单台节点内：另一台入口节点在这一分钟内仍会接受同一个签名一次。

## 访客地址来源 {#sources}

| 代号 | 意思 | 能代表一个访客 |
|---|---|---|
| `direct` | 直接访问 | 是 |
| `cloudflare` | 经 Cloudflare | 是 |
| `forwarded` | 经你配置的代理 | 是 |
| `gateway` | 网关签名 | 是 |
| `shared` | 共享出口 | 否 |
| `proxy` | 代理没说访客是谁 | 否 |

Cloudflare Worker 跨域请求的公共地址是 `2a06:98c0:3600::103`。

## 检查超时 {#timeouts}

- 时间上限：平台的检查超时（默认 50 毫秒）加每 KB 请求内容 20 毫秒。
- 同时检查的请求数是插件 CPU 数加 1。4 KB 及以上的请求内容最多占用其中减一个。
- 边缘排队最多 256 个。请求内容接收最长 5 秒。
- 检查耗时覆盖最近一小时；每台节点最多统计 200 个服务，上报最忙的 50 个。节点重启后清零。
- 事件里新增：来源、连接地址、路径轮廓、内容类型、请求编号。

| 代号 | 原因 | 算超时 |
|---|---|---|
| `ok` | 已检查 | |
| `partial` | 请求内容超过上限，只检查了前面的部分，随后放行 | |
| `client_canceled` | 客户端提前断开 | |
| `buffer_full` | 同时接收的请求体太多 | |
| `body_timeout` | 客户端请求体发送超时 | |
| `queue_full` | 排队已满 | |
| `queue_timeout` | 排队时超时，或轮到时剩余时间已不够检查 | 是 |
| `engine_wait` | 在引擎里等待时超时 | 是 |
| `engine_run` | 执行规则时超时 | 是 |
| `reload` | 加载新规则时超时 | 是 |
| `rpc` | 引擎进程没有响应 | |
| `profile` | 节点没有这个域名的规则 | |
| `engine_error` | 引擎拒绝了请求 | |
| `no_engine` | 节点没有安装引擎 | |

## 能承受多少访问 {#capacity}

在一台 6 核（vCPU）的入口节点上实测，其中 4 核给防火墙：

| 请求 | 每秒 |
|---|---|
| 来自已封禁的地址 | 约 9,100 |
| 一分钟内见过的同样请求 | 约 5,200 |
| 新的页面请求，完整检查 | 约 2,400 |
| 1 KB 的 JSON，完整检查 | 约 1,190 |
| 3 KB 的 JSON，完整检查 | 约 640 |

不够时，先给插件加 CPU，再加入口节点。每秒十万次以上的攻击，应该先由 CDN 或机房的防护挡掉。

## 命令行 {#cli}

[waf get](/docs/commands/waf-get)、[waf set](/docs/commands/waf-set)、[waf events](/docs/commands/waf-events)、[waf rule-add](/docs/commands/waf-rule-add)、[waf presets](/docs/commands/waf-presets)、[waf detections](/docs/commands/waf-detections)、[waf release](/docs/commands/waf-release)、[waf ip-blocks](/docs/commands/waf-ip-blocks)、[waf ip-block](/docs/commands/waf-ip-block)、[waf ip-unblock](/docs/commands/waf-ip-unblock)、[waf event-key-create](/docs/commands/waf-event-key-create)、[waf routes-observed](/docs/commands/waf-routes-observed)、[waf routes-preview](/docs/commands/waf-routes-preview)、[waf gateway-keys](/docs/commands/waf-gateway-keys)、[waf gateway-key-create](/docs/commands/waf-gateway-key-create)、[waf gateway-key-remove](/docs/commands/waf-gateway-key-remove)、[waf health](/docs/commands/waf-health)。API 路由本身用 `waf set --api-routes` 保存。平台开关是 [platform waf-set](/docs/commands/platform-waf-set)。
