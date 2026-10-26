# 平台服务：Cron / Config / Queues / Alarms

Berth 自带的几项平台能力。它们做在 panel 和 agent 里，不在项目里起容器，不用时零开销。
任何语言都通过 HTTP 使用，不需要运行时或 SDK。

- 一期：Cron、Config、Queues、Alarms，加上 `berth.json` 和对 `vercel.json` crons 的兼容。
- 二期：按 Cloudflare Queues 的语义补齐，提供 CF Queues REST API 兼容层。
- 选型背景见 [berth-platform-primitives-evaluation.md](berth-platform-primitives-evaluation.md)，整体评估见 [lite-paas-evaluation.md](lite-paas-evaluation.md)。

实现前，本文件里的接口和数据结构要先并入 `docs/API.md` 和 `docs/ARCHITECTURE.md`（integrator 负责）。

## 0. 已定的决策

| 问题 | 结论 |
|---|---|
| 做成项目内模板还是平台内置 | 平台内置。调度和投递要知道实例地址、健康状态、预览是否休眠，只有 panel/agent 知道 |
| 容器怎么调平台 | HTTP，走公网 443 入口。唯一例外是 Config 的读：走节点本地的 agent（容器所在网桥的网关 IP），iptables 只为它开一个口子（见 4） |
| Cron 在预览里跑不跑 | 默认不跑，可按任务打开 |
| 预览的 Config | 创建预览时复制生产快照，之后各改各的 |
| 消费端返回 4xx 要不要重试 | 要。和 QStash 一样，避免一个 bug 直接丢消息 |
| Queues 归属 | 组织级（平台级），不属于某个项目，通过绑定给服务使用 |
| Alarms | 挂在队列上，是"带 key、可覆盖、可取消的延时消息" |
| 声明方式 | `berth.json` 配置即代码。兼容 `vercel.json` 的 `crons` |
| Cloudflare 兼容 | 二期 |
| 预览里的队列 | 待确认。建议用影子队列（见 3.4） |

## 1. 共用内核

### 1.1 注入的变量

每个服务的每个环境都会注入：

| 变量 | 用途 |
|---|---|
| `BERTH_API_URL` | 平台接口地址（panel 的公网地址 + `/v1`） |
| `BERTH_TOKEN` | 调用令牌。按（组织，环境，服务）签发，只能操作该服务被授权的资源。环境删除即失效 |
| `BERTH_SIGNING_SECRET` | 验证平台发来的请求 |

三者都是只写不读的平台变量，按规则 5 在日志里脱敏。令牌可在服务设置里轮换。

### 1.2 容器 → 平台

- `Authorization: Bearer $BERTH_TOKEN`。
- panel 校验令牌，再用令牌里的组织 id 走 `store.Org(orgID)`（规则 2）。
- 每个令牌有速率限制。

### 1.3 平台 → 容器（投递）

- panel 选一个健康实例，经 gRPC `Invoke` 交给该实例所在节点的 agent。
- agent 直接 POST 到实例的后端地址。服务不需要公网域名，私有服务也能收。
- 请求头：
  - `Berth-Signature: t=<unix>,v1=<hex>`，`hex = HMAC-SHA256(secret, t + "." + body)`。接收方拒绝 5 分钟外的时间戳。
  - `Berth-Message-Id`、`Berth-Attempt`、`Berth-Source`（`cron` / `queue` / `alarm`）。
- 2xx 算成功。其他状态码或超时（默认 30 秒）都按退避重试。
- 实例全部不健康时，消息留在库里等待，不算一次尝试。
- 预览休眠时不唤醒预览，消息攒着，唤醒后再投。

### 1.4 存储

- 单独的 `jobs.db`（SQLite，WAL），不和 `berth.db` 抢写锁。
- 消息体和闹钟 body 用组织 DEK 加密（`secrets.Box`，AAD 带组织、队列、消息 id）。
- 每组织配额：队列数、每天消息数、单条 256 KB、保留 7 天、Cron 最短 1 分钟、并发数。复用 `internal/panel/quota`。
- 每次投递记录状态码、耗时、尝试次数，保留规则和部署日志一致。

### 1.5 新的契约

- proto：agent 的 `Invoke`（HTTP 投递）和 `RunJob`（一次性容器：不做健康检查，等退出，超时就杀，日志脱敏后流式回传）。都是新增字段，旧 agent 不认识时 panel 报"节点版本过旧"。
- store：`jobs.db` 的 schema 和对应的 org 作用域接口，每个方法都要有跨租户测试。

## 2. Cron

### 2.1 声明

仓库根目录的 `berth.json`：

```json
{
  "crons": [
    { "name": "cleanup", "schedule": "0 3 * * *", "command": ["node", "scripts/cleanup.js"], "timeout": "1h" },
    { "name": "digest",  "schedule": "*/15 * * * *", "path": "/api/cron/digest" }
  ]
}
```

- `command`：用服务当前线上的镜像和变量起一次性容器跑命令（主推）。argv 数组，不经过 shell（规则 1）。
- `path`：按 1.3 投递一个 HTTP 请求。
- 时区统一 UTC。`previews: true` 才在预览里跑。

仓库里有 `vercel.json` 的 `crons` 而没有 `berth.json` 时，直接读它，按 Vercel 的方式调用：

- GET 该路径；
- 带 `Authorization: Bearer $CRON_SECRET`，`CRON_SECRET` 由平台生成并注入。

从 Vercel 迁过来的项目不用改代码。

镜像部署的服务没有仓库，在服务页面上配置，效果相同。

### 2.2 语义

- 上一次还没跑完，这一次就跳过，并记一条"已跳过"。
- panel 停机期间错过的，最多补跑一次。
- 页面上可以"立即运行一次"。
- `berth.json` 在每次部署时读取并生效，任务跟着部署版本走。回滚也回滚任务定义。

### 2.3 一次性容器

- 和部署同一套：同一镜像、同一组变量、gVisor、资源限制、配额。
- 不挂域名，不进路由。有卷的有状态服务不允许跑 command 型任务，避免两份进程写同一个卷。
- 同一能力顺带提供：
  - 部署前命令（`berth.json` 的 `"predeploy": ["npm", "run", "migrate"]`），失败就不切流量；
  - 手动执行一次任务。

### 2.4 页面

服务下新增「定时任务」标签：任务列表、下次运行时间、最近 N 次运行（开始时间、耗时、退出码或状态码、日志）。

## 3. Queues 与 Alarms

### 3.1 归属与权限

- 队列是组织下的资源，侧边栏和「项目」并列。
- 创建、删除、改绑定需要成员以上权限，记审计。跨项目绑定在审计里写明哪个项目在用哪个队列。
- 没被绑定的服务碰不到队列。令牌只带被授权队列的权限：生产者可以发，消费者可以拉取和确认。

### 3.2 绑定

在队列页面上配置，或在 `berth.json` 里声明（部署时自动申请，需要成员以上权限确认一次）：

```json
{
  "queues": {
    "produce": ["emails"],
    "consume": [{ "queue": "emails", "path": "/jobs/send-email", "concurrency": 10 }]
  }
}
```

消费方式二选一：

- **推送**：平台按 1.3 POST 到服务的路径。
- **拉取**：服务自己取消息，适合没有端口的后台 worker。

### 3.3 接口

```
POST   /v1/queues/{q}/messages          {"body": ..., "delay": "30s", "dedup_id": "order-123"}
POST   /v1/queues/{q}/messages/batch    {"messages": [...]}
POST   /v1/queues/{q}/pull              {"max": 10, "visibility": "60s"}
POST   /v1/queues/{q}/ack               {"ids": [...]}            拉取模式确认
POST   /v1/queues/{q}/retry             {"ids": [...], "delay": "5m"}

PUT    /v1/queues/{q}/alarms/{key}      {"at": "2026-10-27T09:00:00Z", "body": ...}
GET    /v1/queues/{q}/alarms/{key}
DELETE /v1/queues/{q}/alarms/{key}
```

语义：

- 至少投递一次，不保证顺序。`dedup_id` 在 24 小时内去重。
- 重试间隔从 10 秒指数退避到 1 小时，默认 5 次，之后进死信。死信可在页面上重放或清空。
- 拉取模式下，超过可见性超时还没确认的消息重新可见。
- 闹钟：同一个 key 再设就覆盖，一个 key 同时只有一个。到点后作为一条消息交给该队列的消费者，重试和死信同上。

### 3.4 预览环境（待确认）

建议用影子队列：

- 生产环境用组织里的正式队列。
- 预览环境里，被绑定的服务拿到同名的影子队列：配置相同，数据独立，随预览删除。
- 消费者是同一服务在该预览里的实例。
- 业务代码不用改，平台按令牌所在环境路由。

另一种选择是预览里不能用队列（调用返回错误）。

### 3.5 页面

组织级「队列」：

- 列表：积压、处理中、每分钟吞吐、死信数。
- 详情：生产者和消费者绑定、最近投递记录、死信列表、待触发的闹钟。

## 4. Config

已实现。接口见 `docs/API.md` "Config"，结构见 `docs/ARCHITECTURE.md` §18，读接口的 OpenAPI 在
`docs/openapi/config.yaml`，SDK 见 `docs/sdk-config.md`。

### 4.1 归属与限额

- 属于项目：每个（项目，环境）一份 JSON 文档，顶层必须是对象，顶层键 `^[A-Za-z0-9_.-]{1,256}$`。
- 单份最大 512 KB（按规范化后的字节算）。每个组织所有当前文档合计最大 5 MB（历史版本不算）。
- 每次保存一个版本，每份保留最近 50 个。可回滚：回滚生成一个新版本，内容等于旧版本。
- 生产环境一份。预览创建时复制生产当前的文档（fork 预览在批准时复制），之后各改各的。
- 删除环境、项目，或关闭预览，文档、版本和令牌一起删除。

### 4.2 读：走节点本地的 agent

- 每个服务容器注入两个平台变量（只写，不在 API 里显示，令牌在日志里脱敏）：
  - `BERTH_CONFIG_URL`：`http://<本环境网桥的网关 IP>:7300`（agent 的 `--config-port`）。节点不提供时退回 panel 的公网地址。
  - `BERTH_CONFIG_TOKEN`：`bcfg_` + 32 字节随机数的 base64url。按（组织，项目，环境）一个。
- agent 在每个环境网桥的网关 IP 上监听，文档放在内存里。panel 停了也能读。
- 身份 = 请求从哪个网桥进来（连接的本地地址只对应一个环境网络），再加令牌校验。用别的环境的令牌一律 401。
- panel 只把文档推给有该环境实例的节点：保存时、实例启动前、agent 连上时（全量同步），每分钟对账一次。
- 隔离规则只多开一个口子：容器只能用 TCP 连到**自己网桥**的网关 IP 的这个端口；宿主机的其他地址和端口照旧丢弃。IPv6 网络同理。agent 不是 root 时规则装不上，和现在一样告警，监听照常工作。
- 每个环境每个 agent 限速 200 次/秒（突发 200）。长轮询 `?wait=` 最多 60 秒。
- panel 上同样的接口 `<panel>/v1/config` 给本地开发用，此时只凭令牌找环境。

### 4.3 写：只在页面和管理 API

- 页面编辑，先看差异（键级 + 行级）再保存，成员以上。乐观并发：带 `base_version`，过期返回 409。
- 没有容器侧的写接口（原设计里的 `PUT /v1/config` 不做）。
- 令牌可在项目设置里轮换：轮换后旧令牌还能用 10 分钟，重新部署时注入新令牌。

### 4.4 不放机密

- 组织成员（只读成员也算）都能看。页面一直标明这一点。
- 保存时扫描像密钥的值并警告，不拦截：`sk_live_`、`AKIA…`、`ghp_`、`-----BEGIN`、`xoxb-` 等，以及键名像 `*secret*` / `*token*` / `*password*` / `*key*` 的高熵长字符串。警告只给路径，不给值。
- 审计 `config.update` / `config.rollback` 只记增删改的顶层键名，不记值。

## 5. 开发体验

- **OpenAPI**：`/v1` 的完整描述，可生成客户端。
- **薄 SDK**：Node、Python、Go，各几十行。封装发消息、拉取、设闹钟、读配置（带缓存和长轮询）、验签名中间件。SDK 是可选的。
- **本地模拟器**：`berth dev` 起一个本地 `BERTH_API_URL`，把消息、闹钟、Cron 投回本机服务。思路同 QStash 本地开发服务器。

## 6. 一期范围与顺序

| 步骤 | 内容 | 工作量 |
|---|---|---|
| 1 | 共用内核：令牌、`jobs.db`、`Invoke` 投递、签名、配额、投递记录 | M |
| 2 | Cron：`berth.json` / `vercel.json` 解析，HTTP 目标 | S |
| 3 | `RunJob` 一次性容器：Cron 命令、部署前命令、手动执行 | M |
| 4 | Queues：组织级资源、绑定、推送和拉取、死信、预览处理 | M |
| 5 | Alarms：队列上的命名延时消息 | S |
| 6 | Config：版本化 JSON、长轮询、预览快照 | S |
| 7 | SDK、OpenAPI、本地模拟器、页面、文档 | M |

验收：

- 每项都有跨租户测试，以及预览隔离测试。
- dind 里真实跑一遍：Cron 两种目标；推送和拉取消费；重试进死信再重放；闹钟覆盖和取消；Config 长轮询。
- 实测 panel 常驻内存仍在 40 MB 量级（现在约 38 MB）。

## 7. 二期

### 7.1 对齐 Cloudflare Queues 语义

概念一一对应，迁移时只改调用方式，不改业务逻辑：

- 按批投递：每批最多条数、最长等待时间。
- 批内每条消息单独确认或重试，重试可指定延迟。
- 发送延迟、最大重试、死信队列、保留期、拉取的可见性超时。
- 消息格式：json、text、bytes。CF 的 `v8` 格式只在 Worker 之间有意义，不支持。

### 7.2 CF Queues REST API 兼容层

- 覆盖发消息、批量发、拉取、确认。路径和请求格式照 CF，实现前逐个对照 CF 文档核对。
- 目标：在 Worker 之外用 CF Queues REST API 的代码，换地址和令牌即可。
- 在 Worker 里用绑定（`env.QUEUE.send()`、`queue()` 处理函数）的代码不能直接迁，消费逻辑要改成 HTTP 接口或拉取。
- DO 的 `setAlarm()` 依附 Durable Object，迁不了。Berth 的命名闹钟可以实现同类需求，但要改代码。

### 7.3 以后如果做 Workers 运行时

- Worker 的 `env.QUEUE` 绑定和 `queue()` 处理函数直接接到这套队列上，Worker 代码可原样迁移。
- Durable Objects 和它的 Alarm 跟着 Workers 一起做。在那之前不做 DO，替代写法见评估报告。

## 8. 不在本文范围

评估报告里的其他建议，单独排期：

- KV：Redis 引擎默认改 Valkey（许可证）。
- Images：imgproxy 模板。
- Workflows：Workflow SDK + Postgres World，Hatchet 模板。
- 平台自身灾备：panel 的 `berth.db`、`master.key`、`ca/` 加密快照到 S3，以及恢复演练。
