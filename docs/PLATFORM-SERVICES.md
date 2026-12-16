# 平台服务：Cron / Config / KV / Queues / Alarms

Berth 自带的几项平台能力。按项目开关，默认全关，不开不花一分钱。
Cron 和 Config 做在 panel 和 agent 里，不起容器。
KV、Queues、Alarms 共用一个平台托管的 Valkey，每个项目一个，开了才起（见 5）。
任何语言都能用：KV 用任意 Redis 客户端，其余走 HTTP，不需要运行时或 SDK。

- 一期：能力开关、项目 Valkey、KV、Cron、Queues 和 Alarms 都已实现（顺序见 8）。
- Queues 和 Alarms 的用法照 Cloudflare：SDK 的形状照 Workers 绑定和 Durable Object 的 alarm，HTTP 字段名照 CF Queues REST API。CF REST 路径的兼容层（二期）已做，见 9.2。
- 对象存储（Storage）按项目开关，另见 12：单节点、热备和读从节点、3 或 5 个成员的集群（实验性，上游 VaultS3 集群仍为 beta）、公开桶的 CDN 域名。

接口以 `docs/API.md` 为准，结构以 `docs/ARCHITECTURE.md` 为准（Cron 见 §21，Queues 和 Alarms 见 §22）。

## 0. 已定的决策

| 问题 | 结论 |
|---|---|
| 做成项目内模板还是平台内置 | 平台内置。调度和投递要知道实例地址、健康状态、预览是否休眠，只有 panel/agent 知道 |
| 怎么开 | 按项目开关：`cron`、`kv`、`queues`、`alarms`，默认全关。在项目设置里开，成员以上可改，记审计，只读成员只能看（见 5） |
| KV、Queues、Alarms 存在哪 | 每个项目一个平台托管的 Valkey，三者共用。第一个打开时创建，最后一个关掉时删除（连数据一起删，要输入项目名确认）。Cron 不需要 Valkey |
| 隔离 | 每个项目一个 Valkey 实例，内存上限按项目配额（默认 64 MB，`noeviction`，写满报错不丢数据）。实例里每个环境（生产、每个预览）一个 ACL 用户，只能碰 `e:<环境 id>:` 开头的键和频道，危险命令全禁。panel 用自己的管理员用户。预览永远看不到生产的键 |
| 容器怎么调平台 | 走节点本地的 agent（容器所在网桥的网关 IP），iptables 各开一个口子：Config 的 HTTP 端口（`/v1/config`、`/v1/kv`、`/v1/queues`、`/v1/alarms`，见 4、6、3），KV 的 Redis 连接（见 6）。令牌就是 Config 的令牌 |
| 投递在哪做 | 在 agent 上。每个 agent 只给本节点上运行的消费者投递，直接 POST 到容器的后端地址。panel 停了照常投递 |
| Cron 在预览里跑不跑 | 默认不跑，可按任务打开 |
| 预览的 Config | 创建预览时复制生产快照，之后各改各的 |
| 消费端返回 4xx 要不要重试 | 要。和 QStash 一样，避免一个 bug 直接丢消息 |
| Queues 归属 | 项目级，定义按环境。预览创建时复制生产的队列定义（不复制消息），关闭时连数据一起删 |
| 推送的形状 | 照 CF Queues：成批推送。每批最多 `max_batch_size` 条，凑不满最多等 `max_batch_timeout` 秒。消费者可以逐条确认或重试 |
| Alarms | 照 Durable Object 的 alarm：按环境、按 key，一个 key 同时只有一个，再设就覆盖，可删除。到点 POST 给环境的闹钟目标（一个服务加路径）。失败重试 6 次，从 2 秒开始翻倍 |
| 声明方式 | Cron 用 `berth.json` 配置即代码，兼容 `vercel.json` 的 `crons`。队列和闹钟目标本批在页面和管理 API 上定义，`berth.json` 声明跟 Cron 一批做 |
| Cloudflare 兼容 | 用法和字段名一期就照 CF。CF REST 路径的兼容层二期已做（9.2） |
| 预览里的队列 | 每个环境天然一套：队列数据在本环境的键前缀下，预览的消息只在预览里投递（见 3.4） |

## 1. 共用内核

### 1.1 注入的变量

开了 `queues` 或 `alarms` 的项目，每个服务的每个环境都会注入：

| 变量 | 用途 |
|---|---|
| `BERTH_CONFIG_URL`、`BERTH_CONFIG_TOKEN` | 已有的 Config 变量。队列和闹钟的接口也在这个地址上，用同一个令牌 |
| `BERTH_SIGNING_SECRET` | 验证平台发来的请求。按（项目，环境）一个，64 位十六进制，Cron、队列、闹钟共用 |

都是只写不读的平台变量，令牌和签名密钥按规则 5 在日志里脱敏。

原设计里经 panel 公网入口的 `BERTH_API_URL` 和按服务签发的 `BERTH_TOKEN` 没有做：节点本地的地址更快，panel 停了也能用。同一项目的服务都能用本环境的全部队列，不再按服务绑定。

### 1.2 容器 → 平台

- `Authorization: Bearer $BERTH_CONFIG_TOKEN`，发到 `$BERTH_CONFIG_URL`。
- agent 按请求进来的网桥认出环境，再核对令牌。别的环境的令牌一律 401。
- 和 Config、KV 共用每个环境 200 次/秒的限速。

### 1.3 平台 → 容器（投递）

- 运行着消费者容器的节点上，agent 从 Valkey 里取一批消息，直接 POST 到容器的后端地址。服务不需要公网域名，私有服务也能收。
- 多个节点上都有消费者时，各自取，取是原子的。队列的并发数是跨节点的总数。
- 请求头：
  - `Berth-Signature: t=<unix>,v1=<hex>`，`hex = HMAC-SHA256(secret, t + "." + body)`。接收方拒绝 5 分钟外的时间戳。
  - `Berth-Source`（`queue` / `alarm` / `cron`），`Berth-Queue` 或 `Berth-Alarm-Key`。
- 2xx 算成功。其他状态码、超时（默认 30 秒）、连接被重置，都按退避重试。
- 连不上（没有在跑的实例、容器正在启动或停止）不算一次尝试，5 秒后再试。
- 预览休眠时不唤醒预览，消息攒着，唤醒后再投。
- Cron 的 HTTP 目标由 panel 触发，经 gRPC `InvokeHTTP` 让 agent 发请求。agent 只发给自己管理的容器的后端地址。

### 1.4 存储

- 队列消息、死信、闹钟放在项目的 Valkey 里（见 5），每个环境在自己的前缀 `e:<环境 id>:q:` 下。不进 `berth.db`，panel 不抢写锁。
- 消息体和闹钟数据加密后再写进 Valkey：每个环境一把随机的消息密钥（AES-256-GCM），密钥用组织 DEK 封存在 `berth.db`。AAD 带组织、项目、环境、队列、消息 id。Valkey 的备份里也只有密文。agent 只拿到本环境的消息密钥，拿不到组织 DEK。
- 队列定义和闹钟目标在 `berth.db`（迁移 0023），按环境存。消息密钥是 Cron 建的 `env_platform_secrets` 里的 `QUEUE_MESSAGE_KEY`。
- Cron 的任务定义跟着部署走（`berth.json`），运行记录和日志放在 `berth.db`（写入量远小于部署日志，不单独建库；见 ARCHITECTURE §21）。
- 配额：项目 Valkey 的内存上限（默认 64 MB，写满报 507）。每个环境最多 20 个队列，每个环境每天最多 10 万条消息和闹钟（panel `--queue-messages-per-day`），单条 256 KB，最多保留 7 天。Cron 最短 1 分钟。
- 每个队列保留最近 200 条投递记录（状态码、耗时、第几次），以及最近 2 小时每分钟的计数。
- Queues / Alarms 修改状态后，在同一 Valkey 连接等待本机 AOF fsync（`WAITAOF 1 0 5000`）再确认成功。落盘确认失败返回 `durability_unknown` 和 `x-should-retry: false`：可能已经写入，不能盲目重试；发送消息应保持稳定的 `dedup_id`。直接 Redis KV 仍是 `appendfsync everysec`，没有逐次落盘保证。以上都不是跨节点复制，KV 与任务仍共用项目内存配额。

### 1.5 新的契约

- proto：`EnvConfig.queues`（队列定义、本环境的 Valkey 用户、消息密钥、签名密钥，随 Config 一起推给 agent），`ConfigStatus.queues`。都是新增字段，旧 agent 不认识时没有队列接口，也不投递。Cron 的 `InvokeHTTP`、`RunJob` 见 2。
- 已有的：能力开关、项目 Valkey、环境 ACL 用户的表（迁移 0021），Cron 的表和环境平台密钥（迁移 0022），队列定义（迁移 0023），agent 的 `ValkeyExec` 和 `SetConfig` 里的 `kv`、`queues`（见 3、5、6）。
## 2. Cron

已实现。接口见 `docs/API.md` "Cron"，结构见 `docs/ARCHITECTURE.md` §21。HTTP 目标的 POST 带 Cloudflare Cron Trigger 形状的 body（`{cron, scheduledTime, name}`），SDK 的 `scheduled(controller)` 直接用。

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
- command 运行派发前冻结原节点、部署和超时。连接中断或面板重启后进入 `recovering`，查询原 agent 保留的容器和执行记录；不会重新发起命令。恢复中仍占用活动任务名额，阻止重叠执行；取消意图也持久保存。明确找不到结果或旧 agent 不支持查询时记为 `result_unknown`，由使用者核对业务结果。
- HTTP 目标若没有可靠响应也记为 `result_unknown`，不自动重试；已拿到的非 2xx 响应按失败记录。接收端应对外部副作用做幂等。
- agent 重启后沿用原任务截止时间，但离线期间无法执行超时终止；重启后停止已经超时的容器。为了保留脱敏边界，重启后不补放原始容器日志。完成结果写入 SQLite 后才清理容器，永久 tombstone 防止同一 run ID 再次执行，需要监控其长期磁盘与启动开销。

### 2.3 一次性容器

- 和部署同一套：同一镜像、同一组变量、gVisor、资源限制、配额。
- 不挂域名，不进路由。有卷的有状态服务不允许跑 command 型任务，避免两份进程写同一个卷。
- 同一能力顺带提供：
  - 部署前命令（`berth.json` 的 `"predeploy": ["npm", "run", "migrate"]`），失败就不切流量；
  - 手动执行一次任务。

### 2.4 页面

服务下新增「定时任务」标签：任务列表、下次运行时间、最近 N 次运行（开始时间、耗时、退出码或状态码、日志）。

## 3. Queues 与 Alarms

已实现。要先在项目设置里打开 `queues`（闹钟另开 `alarms`），数据放在项目的 Valkey 里（见 5）。接口见 `docs/API.md` "Queues and alarms"，结构见 `docs/ARCHITECTURE.md` §22。

### 3.1 归属与权限

- 队列属于项目，定义按环境，在项目的「队列」页面上管理。不跨项目共享：要给别的项目用，就在那个项目里建。
- 创建、修改、删除队列，设闹钟目标，重放和清空死信，发测试消息，看消息内容，都要成员以上，记审计（不记消息内容）。只读成员能看列表、统计、投递记录、死信列表、待触发的闹钟。
- 同一环境里的服务都能发消息、拉取、设闹钟，凭的是本环境的 Config 令牌。
- `queues` 关着时队列接口返回 404 `capability_disabled`，`alarms` 关着时闹钟接口同样。

### 3.2 队列的设置

- 名字：小写字母、数字、`-`、`_`，最长 63，应用用它发消息。
- 消费方式二选一：
  - **推送**：选一个服务和路径，平台成批 POST 过去（见 1.3、3.3）。
  - **拉取**：服务自己取消息，适合没有端口的后台 worker。
- 每批最多条数（默认 10，最多 100），凑批最长等待（默认 5 秒），同时在途的批数（默认 10），最多尝试次数（默认 5），单次超时（默认 30 秒），保留时间（1 小时到 7 天，默认 7 天）。
- `berth.json` 里声明队列跟 Cron 一批做，到时候部署时生效。

### 3.3 应用怎么用

照 Cloudflare 的写法。JS（`@evumi/berth`，零依赖）：

```js
import { queue, alarm, createHandler } from '@evumi/berth'

const EMAILS = queue('emails')
await EMAILS.send({ to: 'a@example.com' }, { delaySeconds: 30, dedupId: 'order-123' })
await EMAILS.sendBatch([{ body: 1 }, { body: 2 }])

// 推送的消费者：一个 Fetch 处理函数，Next.js 里 export const POST = handler，Node/Express 用 toNodeHandler(handler)
export const handler = createHandler({
  async queue(batch) {
    for (const m of batch.messages) {
      try { await send(m.body); m.ack() } catch { m.retry({ delaySeconds: 60 }) }
    }
  },
  async alarm(info) { await expireTrial(info.key, info.data) },
})

await alarm('trial:42').setAlarm(Date.now() + 14 * 86400_000, { data: { plan: 'pro' } })
```

Go（`github.com/evumi/berth/sdk/go/berth`）：`berth.Queue("emails").Send(ctx, body, nil)`，`berth.Handler(berth.Handlers{Queue: ..., Alarm: ...})`，`berth.Alarm(key).Set(ctx, t, data)`。不用 SDK 时直接调 HTTP，自己按 1.3 验签名。

HTTP（`$BERTH_CONFIG_URL`，`Authorization: Bearer $BERTH_CONFIG_TOKEN`，字段名照 CF Queues REST API）：

```
POST   /v1/queues/{q}/messages          {"body": ..., "content_type": "json", "delay_seconds": 30, "dedup_id": "order-123"}
POST   /v1/queues/{q}/messages/batch    {"messages": [...], "delay_seconds": 0}
POST   /v1/queues/{q}/messages/pull     {"batch_size": 10, "visibility_timeout_ms": 30000}
                                        地域化的项目另有 "region"（发送、批量、拉取）和 "spill"（发送、批量），见 3.6
POST   /v1/queues/{q}/messages/ack      {"acks": [{"lease_id": ...}], "retries": [{"lease_id": ..., "delay_seconds": 60}]}

PUT    /v1/alarms/{key}                 {"scheduled_time": 1761555600000, "data": ...}
GET    /v1/alarms/{key}
DELETE /v1/alarms/{key}
```

已经在用 Cloudflare 客户端（REST、官方 SDK）的代码不用改写：把地址换成 `$BERTH_CONFIG_URL/client/v4`（平台外换成面板地址加 `/client/v4`，令牌用项目的 API 令牌），见 9.2。

推送的请求体和应答：

```
POST <路径>   Berth-Source: queue   Berth-Queue: emails   Berth-Signature: t=...,v1=...
{"queue": "emails", "messages": [{"id": "msg_…", "timestamp": 1761470000000, "body": {...}, "attempts": 1, "contentType": "json"}]}

200（空）                                 全部确认
200 {"retries": [{"id": "msg_…", "delaySeconds": 60}]}   这些重试，其余确认
200 {"retryAll": {}}                      全部重试
非 2xx / 超时                              全部按退避重试
```

闹钟到点时：`POST <闹钟路径>`，`Berth-Source: alarm`，`{"key", "scheduledTime", "data", "retryCount", "isRetry"}`，2xx 算成功。

语义：

- 至少投递一次，不保证顺序。消费者要做成幂等的。`dedup_id` 在 24 小时内去重。
- 重试间隔从 10 秒指数退避到 1 小时，默认最多 5 次，之后进死信。死信可在页面上重放或清空。
- 拉取模式下，超过可见性超时还没确认的消息重新可见，换一个新的 `lease_id`，旧的作废。
- 闹钟：同一个 key 再设就覆盖，一个 key 同时只有一个。没设闹钟目标时，到点的闹钟等着。失败重试 6 次，从 2 秒翻倍，之后进「失败的闹钟」，可重放。
- 消息内容和闹钟数据成员都能看到，不要放机密。

### 3.4 预览环境

队列的定义按环境，数据按环境分开：

- 每个环境的消息、死信、闹钟都在自己的前缀 `e:<环境 id>:q:` 下，和 KV 一样受该环境 ACL 用户的限制。
- 创建预览时复制生产的队列定义和闹钟目标（不复制消息），之后各改各的。同名队列，数据独立，随预览关闭删除。
- 消费者是同一服务在该预览里的实例。预览休眠时消息攒着（见 1.3）。
- 业务代码不用改，agent 按请求进来的网桥认出环境。

### 3.5 页面

项目下的「队列」，可切换环境：

- 列表：积压、处理中、延迟中、死信数、最近一小时的投递和失败。
- 新建和编辑：推送（选服务和路径）或拉取，批大小、等待、并发、次数、超时、保留。
- 详情：最近一小时每分钟的发送、投递、失败，最近的投递记录，死信列表（重放、清空、看内容），发测试消息。
- 闹钟：闹钟目标，待触发的闹钟（可取消），投递记录，失败的闹钟。
- 用法示例：发消息、推送消费者（含验签名，Node / Go / Python）、拉取、闹钟。

### 3.6 地域化的项目（`valkey/mode` 是 `regional`）

队列和闹钟用项目的 Valkey（见 5.4）。项目是 `regional` 时：

- **本地域发，本地域收。** 应用的发送落在**本节点所在地域的单元**，推送队列的消费者从**自己节点的单元**领取（每个 agent 只给本节点上的消费者投递）。生产者和消费者之间的网络路径在地域内。接口和变量不变，应用不用改。
- **`region` 显式发到别的地域。** 发送、批量发送、拉取都可以带 `region`（JS `send(body, { region: 'sgp' })`，Go `SendOptions{Region: "sgp"}`）。agent 只接受 panel 下发的地域名（项目的各个就绪单元），别的是 400 `invalid_region`，租户给不出任意地址。消息等在那个地域的单元里，由**该地域**里运行的消费者收到：该地域没有消费者实例时消息会一直等。队列页对每个单元显示积压、有无消费者，推送队列在某个单元没有消费者时给出警告（`warnings`）。节点用哪个单元是按节点算的（没有单元的地域落到列表里第一个就绪的单元），所以"有无消费者"也按这个算。
- **拉取 `region`。** `messages/pull` 的 `region` 从那个单元取消息；返回的 `lease_id` 带着地域（`sgp@…`），`ack` 不用再说地域，原样交回就行。本地域单元的 `lease_id` 和以前一样。
- **`spill`（默认关）。** 发送带 `spill: true` 且没写 `region` 时，本地域单元出了问题（连不上、`durability_unknown`），agent 按下发的地域顺序改发下一个单元，应答里 `region` 是实际地域、`spilled_from` 是本该去的地域。**这是发送方明确允许消息离开本地域**；写了 `region` 的发送不会 spill；每日配额用完（`quota_exceeded`）和内存满（`queue_full`）是该单元自己的答复，不 spill。因为 `durability_unknown` 时第一份可能已经存下，spill 可能让同一条消息投递两次，至少一次的语义本来就要求消费者幂等。
- **`dedup_id`、每日配额、`maxmemory`、延迟消息、死信、统计都按单元算。** 同一个 `dedup_id` 在两个单元里各存一条；每日限额（`--queue-messages-per-day`）是"每个环境每个单元每天"；延迟消息在发送的那个地域的单元里到点，由该地域的消费者收到。
- **闹钟永远在 home 单元。** `PUT /v1/alarms/{key}` 保持"一个 key 同时只有一个，再设覆盖"，靠的是单一存储，所以不随 `regional` 拆开。非 home 地域的节点设置、取消闹钟是跨地域写（低频），到点由任一地域里有闹钟目标的节点从 home 单元领取。**home 地域不可达时闹钟不可用**；给 home 单元 3 个成员并放一个灾备成员可以缓解。
- **管理接口**的队列路由都带 `?region=`（默认 home）：统计、消息、投递记录、死信、重放、清空、测试消息。队列的 GET 还带 `cells`（每个单元的统计和有无消费者）。删除队列会清掉每个单元里它的消息。预览只有 home 单元。
- **单元不可达**时，发送在本地域得到 503 `durability_unknown`（不改变），消费者停，消息在那个单元的 AOF 里，单元回来后继续；别的地域不受影响。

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
  - `BERTH_CONFIG_URL`：`http://<本环境网桥的网关 IP>:7300`（agent 的 `--config-port`）。节点不提供时优先使用管理员配置的 `--internal-url` / `BERTH_INTERNAL_URL`，未配置才退回 panel 的公网地址。内网域名的路由、监听和可信 TLS 由管理员提供；不会根据请求来源 IP 自动放行。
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

### 4.5 Feature Flags（特性开关与灰度发布）

已实现，与 Config 共用同一条节点同步链路与本地令牌（`BERTH_CONFIG_URL`、`BERTH_CONFIG_TOKEN`），详见 `docs/ARCHITECTURE.md` §18.1 与 `docs/API.md` "Feature flags (Project)" / "Platform feature flags"：

- **项目级特性开关**：按（项目，环境）存储（单环境上限 256 KB，组织合计 2 MB，保留最近 50 个版本并支持回滚；预览创建/fork PR 批准时复制生产快照），支持 0.01% 精度 SHA-256 10,000 桶稳定分桶、多变体权重分流、JSON 变体载荷、主体白名单覆盖、属性定向规则与不可逆对照组保护（`holdout_required`）。
  - 服务端可通过本地节点代理 `/v1/flags`、`/v1/flags/{key}`、`/v1/flags/evaluate` 读取，或使用 `@evumi/berth-config`（`flags` 客户端）与 `sdk/go`（`NewFlags`）在进程内零网络开销本地求值（跨语言结果由 `sdk/testdata/flag-vectors.json` 锁定一致）。
  - 标记为 `client_exposed: true` 的开关由 Berth Edge 在应用同源路径 `/_berth/flags` 直接求值并返回结果，自动签发 `HttpOnly` 粘性匿名 Cookie，绝不向浏览器暴露 `salt`、白名单或定向规则。
- **平台级特性开关**：平台管理员可在「平台设置 → 灰度开关」管理内置与自定义平台开关、按组织比例灰度、控制平台管理员内部预览（严格区分允许内部预览与仅组织契约绑定的开关）及任意组织自定义 slug；各组织生效开关随 `GET /me` 下发。

## 5. 能力开关与项目 Valkey

已实现。接口见 `docs/API.md` "Project capabilities and KV"，结构见 `docs/ARCHITECTURE.md` §20。

### 5.1 开关

- 四个能力按项目开关：`cron`、`kv`、`queues`、`alarms`，默认全关。
- 在项目设置里改。成员以上可开可关，记审计 `project.capability`。只读成员只能看状态。
- `cron` 不需要 Valkey。`kv`、`queues`、`alarms` 共用一个。
- 打开其中第一个时创建 Valkey，异步就绪：状态 `provisioning`，然后 `ready` 或 `failed`。失败后再打开一次就是重试。
- 关掉最后一个时删除 Valkey 和全部数据。接口要求带 `confirm: "<项目名>"`，否则 422 `confirm_required`。
- 删除项目时它的 Valkey 一起拆掉。

### 5.2 Valkey 实例

- 每个项目一个，镜像 `valkey/valkey:9.0.6-alpine`（BSD 许可）。
- 跑成项目里一个隐藏的平台服务：只在生产环境，单副本，有状态，数据卷钉在节点上。部署、健康检查（AUTH + PING）、备份（组织配了备份目标时每天一次）、拆除都复用数据库那一套。
- 服务列表里看不到，不能改、不能删、不能直接部署。项目设置的能力区显示状态、所在节点、内存用量。
- AOF 打开（`appendfsync everysec`），只有一个库。队列/闹钟操作另外等待本机 AOF fsync；AOF 关闭或持久化不健康时，现有 Valkey 状态会显示失败及原因。磁盘/节点丢失仍需要独立的数据备份。
- 内存：`maxmemory` 按项目配额，默认 64 MB（panel `--kv-memory-mb`），`noeviction`，写满报 `OOM`，已有数据不丢。容器内存上限再留出余量给持久化时的 fork。

### 5.3 隔离

- 每个环境（生产、每个预览）一个 ACL 用户 `env-<环境 id>`，随机密码，用组织密钥加密保存。
- 用户只能碰 `e:<环境 id>:` 开头的键和频道。预览永远看不到生产的键。
- 禁掉的命令：`@admin`、`@dangerous` 全部，以及会列出别的环境键名或频道名的 `SCAN`、`RANDOMKEY`、`DBSIZE`、`PUBSUB`，还有 `FUNCTION`、`SCRIPT FLUSH|KILL`、`MEMORY STATS|DOCTOR` 等。
- 实测 valkey 9.0.6：ACL 的键模式不过滤 `SCAN` 的结果，也没有按库授权，所以 `SCAN` 只能整体禁掉，只开一个库。
- panel 用默认用户当管理员，密码只在容器自己的环境变量里，经 agent 的 `ValkeyExec` 执行管理命令。
- 新预览在第一次部署时得到自己的用户。关闭预览时删掉用户（断开它的连接）和它前缀下的全部键。

### 5.4 按地域的 Valkey 单元

方案见 `docs/proposals/regional-platform-services.md`，接口见 API.md `PUT .../capabilities/valkey/mode`，结构见 ARCHITECTURE §20 "Regional Valkey cells"。已实现：创建、重试、拆除单元；panel 按节点把就近单元下发给 agent（应用的 `BERTH_KV_URL` 和队列接口不变）；KV 就近读 `BERTH_KV_READ_URL`；队列的 `region`、`spill`、按单元的配额和统计、闹钟固定 home。**升级顺序：先升级 agent，再把项目切到 `regional`**。agent 在 Hello 里报 `regional_cells`，没报的旧 agent 仍收到 home 单元，行为和 `single` 一样（**面板暂时不在能力页提示这样的节点**，升级前先确认节点的 agent 版本）。

- **模式。** `single`（默认，今天的行为，已有项目不变）；`regional`：`regions: ["nrt", "sgp"]`，每个地域一个独立的 Valkey，叫"单元"。项目现有的 Valkey 是 **home 单元**，保留数据，所在地域（它的节点的地域标签）必须在列表里，否则 409，**数据不搬**。其余地域各建一个新的空单元，隐藏服务的 `deployment_regions` 固定为该地域，所以每个成员都落在该地域的节点上（今天单个 Valkey 创建时不带 `deployment_regions`，按空闲内存选节点，这一点不变）。
- **单元之间不复制。** 每个单元是独立的数据集：东京写的键新加坡看不到。适合缓存、限流、会话、去重窗口；不适合"全球唯一"的状态，要这种状态用 `single`。键前缀、环境用户和密码在所有单元里一样（同一个 ACL 用户应用到每个单元）。
- **闹钟永远在 home 单元**（按 key 覆盖需要单一存储）。预览只用 home 单元：预览共用一个能力范围、一个用户，不会让单元数乘上预览数。
- **每个单元**有 1、3 或 5 个成员（`members_per_cell`，默认 1；已有单元用 `PUT .../valkey/members` 的 `region` 改），沿用今天的多成员复制、写多数派和自动提升；每个单元有自己的管理员密码、每日备份和 `used_memory`。
- **限额。** 每个项目最多 `--kv-max-regions` 个地域（默认 4，2 到 4；设成 1 关掉 regional）。隐藏服务不计租户配额，所以这个上限是唯一的约束。地域必须是节点的地域标签，且该地域要有在线的工作节点，否则 409，不创建任何东西。
- **就近靠 panel 按节点下发，不靠 DNS。** 节点所在地域有单元就用它；没有（节点没有地域标签，或地域不在列表里）就用 `regions` 列表里第一个就绪的单元；单元没就绪时同样顺延，都没就绪时该节点的 KV 和队列等着（和 Valkey 还没起来一样）。列表顺序就是回退顺序，不是测出来的延迟。**节点没有地域标签只能用 home**。节点改了地域标签，在下一次同步（至多一分钟）后推给该节点，agent 断开该环境已有的 KV 连接。同一环境的两个节点收到不同的后端；预览一律用 home。
- **就近读（`BERTH_KV_READ_URL`）。** 每个应用容器多一个只读端点 `redis://env-…:<密码>@<网关>:7302/0`（`--kv-read-port`，默认 7302，`off` 关；agent 不开时变量不注入，应用回退 `BERTH_KV_URL`）。agent 把新连接转发到本节点那个单元里最近的成员：本节点上的、本地域的、按项目地域顺序靠前的，不管角色，第一个连得上的；连不上的成员 5 秒内跳过。**它可能落后主库**（复制间隔），写入后立刻要读到的值用 `BERTH_KV_URL`。**只读靠成员本身**：副本拒绝写（`READONLY`），但最近的成员恰好是主库时写会成功，所以别拿它写。单成员单元的读端点就是它自己。多成员 Valkey 放在多个地域时（`PUT .../valkey/regions` 加 `members`），`single` 模式下也有读端点，这是把读放在本地域的办法。
- **失败只影响该单元。** 一个单元部署失败、没有健康实例或节点不可达，只把它标成 `failed`（单元列表里有原因），别的单元不受影响；再调一次同样的 `PUT .../valkey/mode`（或再打开一次能力）就是重试。
- **队列和闹钟的地域语义**见 3.6。
- **回到 `single` 或去掉地域**会删除那些单元的数据（要 `confirm: "<项目名>"`）：先把 agent 改回 home，再拆除。关掉最后一个 Valkey 类能力时所有单元一起拆除。

## 6. KV

已实现。项目打开 `kv` 后可用。

### 6.1 应用怎么连

- 每个服务容器注入两个平台变量：
  - `BERTH_KV_URL`：`redis://env-<环境 id>:<密码>@<本环境网桥的网关 IP>:7301/0`。只写不读，日志脱敏。
  - `BERTH_KV_PREFIX`：`e:<环境 id>:`。所有键都要以它开头。
  - `BERTH_KV_READ_URL`：只读端点（见 5.4），主机是网关 IP 的 7302 端口，指向本地域的成员，**可能落后**。agent 不开读端口时没有这个变量。只写不读，日志脱敏。
- 任何 Redis 客户端直接用。这是主推的方式。
- 连接走节点本地的 agent：agent 在每个环境网桥的网关上监听 KV 端口（`--kv-port`，默认 7301），按连接进来的网桥认出环境，转发到本项目的 Valkey，不管它在哪个节点。agent 不解析协议，认证和权限交给 Valkey 的 ACL。
- iptables 只多开一个口子：容器只能连自己网桥网关的这个端口，和 Config 的 7300 一样。
- 关掉 `kv`（`queues` 还开着）后不再注入变量，agent 断开该项目各环境已有的转发连接。

### 6.2 HTTP 接口

不想带 Redis 客户端时，用 Config 的令牌走同一个本地地址：

```
GET    $BERTH_CONFIG_URL/v1/kv/{key}
PUT    $BERTH_CONFIG_URL/v1/kv/{key}?ttl=60      body 是原始值，最大 1 MiB
DELETE $BERTH_CONFIG_URL/v1/kv/{key}
```

- `Authorization: Bearer $BERTH_CONFIG_TOKEN`，键自动加上环境前缀。
- 只有 agent 上有，panel 没有这个兜底接口。

### 6.3 页面和管理接口

- 项目下每个环境一个 KV 浏览器：按前缀列键（类型、大小、TTL，不带值），看值、改值、删键。
- 列表只读成员也能看。看值和改值要成员以上。
- KV 不放机密：能访问项目的成员都能看到值。

## 7. 开发体验

- **SDK**：npm `@evumi/berth`（`sdk/js-berth`，零依赖，Node 18+、Bun、Deno、边缘运行时）和 Go `sdk/go/berth`（只用标准库）。封装发消息、拉取、闹钟、推送消费者（验签名、按应答协议确认和重试），写法照 Workers。读配置仍用 `@evumi/berth-config`。KV 直接用 Redis 客户端。SDK 是可选的。
- 签名的测试向量在 `sdk/testdata/signature-vectors.json`，Go 内部实现和两个 SDK 都用它测。
- 还没做：OpenAPI（`/v1` 只有 Config 的），Python SDK，本地模拟器（`berth dev` 把消息、闹钟、Cron 投回本机服务，思路同 QStash 本地开发服务器）。

## 8. 一期范围与顺序

| 批次 | 内容 | 状态 |
|---|---|---|
| 已做 | Config：版本化 JSON、长轮询、预览快照 | 已合入 |
| 已做 | 能力开关、项目 Valkey（创建、隔离、ACL、备份、拆除）、KV（`BERTH_KV_URL`、`/v1/kv`、KV 浏览器） | 已合入 |
| 已做 | Cron：`berth.json` / `vercel.json` 解析，HTTP 目标（`InvokeHTTP`、签名），`RunJob` 一次性容器（Cron 命令、部署前命令、手动执行），定时任务页面 | 已合入 |
| 本批 | Queues：按环境的队列定义、成批推送和拉取、死信、预览按环境隔离。Alarms：按环境的命名闹钟和闹钟目标。签名密钥和 Cron 共用（`internal/panel/envsecrets`、`internal/signing`）、投递记录、SDK、页面 | 已实现 |
| 二期 | CF Queues REST API 兼容层（节点本地和面板两处，项目 API 令牌，见 9.2） | 已实现 |
| 本批 | `berth.json` 能力、队列和对象存储绑定声明 | 已实现 |
| 收尾 | OpenAPI、本地模拟器、Python SDK | 待做 |

验收：

- 每项都有跨租户测试，以及预览隔离测试。
- dind 里真实跑一遍。KV 已跑：生产读写、预览碰生产的键被拒、危险命令被拒、`/v1/kv`、KV 浏览器、写满报错、关闭和删项目后容器、卷、用户都清掉。Cron 已跑：命令任务每分钟一次（变量在日志里脱敏）、HTTP 任务验签、立即运行、取消长任务、上一次没跑完就跳过、部署前命令失败旧版本继续服务。Queues 和 Alarms 已跑：推送带签名、失败重试进死信再重放、闹钟覆盖、删除、取消和触发、拉取、预览的同名队列互不可见、panel 停了照常投递。
- 实测 panel 常驻内存仍在 40 MB 量级。KV 这批实测：panel 开 KV 前 38 MB，开了并跑完上面的流程后 42 MB；空闲的 Valkey 进程约 9 MB，写满 64 MB 时约 67 MB。Queues 和 Alarms 这批实测（dind，上面的全流程）：panel 41 MB 到 45 MB，agent 39 MB，Valkey 进程 10 MB。panel 不做投递，没有为队列常驻的循环。

### 8.1 仓库资源声明

新构建的 `berth.json` 可以声明应用需要的资源，例如：

```json
{
  "capabilities": ["kv", "queues", "storage"],
  "queues": [{"name": "images", "mode": "push", "consumer_service_id": "self", "path": "/__berth/events", "timeout_seconds": 120}],
  "buckets": [{"name": "images", "permission": "write"}]
}
```

能力名称支持 `kv`、`queues`、`alarms`、`storage`、`cron`。声明队列隐含启用 queues，声明桶隐含启用 storage。队列字段和限制沿用队列 API；push 消费者只能省略或填 `self`，指向当前部署服务，pull 不能设置消费者或路径。桶目前每个服务最多绑定一个，权限为 `read` 或 `write`（默认 write）；不支持声明 public。桶由项目对象存储提供（VaultS3，镜像钉在上游 5.0.16 的 digest `sha256:e4ff8de8…`，详见 ARCHITECTURE.md "Project object storage"）。物理桶名在逻辑名称后附加环境摘要，生产和预览不会共用桶。

新构建读取配置后，以及预览镜像晋升到生产时，都会在变量准备和 predeploy 之前应用声明。手动预览与生产分别创建资源；晋升使用已验证镜像保存的配置，仅补齐目标环境资源。普通回滚和镜像复用不重新应用声明。只创建缺失资源，不删除或改写已有定义；同名队列配置不同会记录警告，存储绑定不匹配会失败并要求检查绑定。

部署最多等待五分钟让 Valkey、环境凭据和对象存储就绪，等待时释放调度并发槽，使平台服务可以部署。超时、取消或明确失败会让应用部署失败，不能在缺少所需绑定时假报成功。失败前已经创建的资源保留，修复后重新部署可继续。

## 9. 二期

### 9.1 和 Cloudflare 的对应

一期已经照 CF 做了：按批投递（批大小、最长等待）、批内逐条确认或重试（可指定延迟）、发送延迟、最大次数、死信、保留期、拉取的可见性超时和租约、消息格式 json / text / bytes（不支持 `v8`）。SDK 的写法照 Workers 的绑定和 `queue()` 处理函数，闹钟照 DO 的 `setAlarm()` / `getAlarm()` / `deleteAlarm()`，只是按 key 而不是按对象。

### 9.2 CF Queues REST API 兼容层

已实现。接口、逐字段对照表、错误码和与 CF 的差异见 `docs/API.md` "Cloudflare Queues compatibility"，令牌见 "API tokens"，结构见 `docs/ARCHITECTURE.md` §22。

- 在 Worker 之外用 CF Queues REST API 的代码（curl、fetch、官方 `cloudflare` SDK），换地址和令牌即可：`POST /client/v4/accounts/{account_id}/queues/{queue_id}/messages`、`/messages/batch`、`/messages/pull`、`/messages/ack`，外层 `{"success", "errors", "messages", "result"}`，错误码照 CF（如 10104、10203、10000）。
- 两处提供，同一套处理代码（`internal/queues/cfcompat`）：
  - 平台内的应用：`$BERTH_CONFIG_URL/client/v4`，令牌 `BERTH_CONFIG_TOKEN`，环境按请求来的网桥认，和 `/v1/queues` 一样。
  - 平台外：`<面板地址>/client/v4`，令牌是项目的 **API 令牌**：在项目设置「API 令牌」里由成员创建，限定一个环境和权限（`queues:send` 发、`queues:consume` 拉取和确认），可设过期，只显示一次，只存哈希，可吊销，创建和吊销记审计，按令牌限流。面板经项目 Valkey 所在节点的 agent 以管理员身份执行，Valkey 不对外。
- `account_id` 填项目 id（队列页上有）；填别的项目的 id 返回 404。`queue_id` 填队列名。
- 拉取到的 json、bytes 消息体是 base64，text 原样，和 CF 拉取消费者收到的一样。`v8` 返回 400。
- 限额用 Berth 的：单条 256 KiB（CF 128 KB），延迟最长 7 天（CF 24 小时）。可见性超时后的 ack 在消息已重新可见后不生效，放在 `warnings` 里（CF 仍接受）。
- 官方 SDK `cloudflare` 7.3.0 的 push / bulkPush / pull / ack 在 `sdk/cf-compat-test` 里对真实 Valkey 跑过。
- 在 Worker 里用绑定的代码改成 `@evumi/berth` 的 `queue()` 和 `createHandler()`，业务逻辑不用改。
- DO 的 `setAlarm()` 依附 Durable Object，改成 `alarm(key)`，处理函数从 DO 挪到 `createHandler({ alarm })`。

### 9.3 以后如果做 Workers 运行时

- Worker 的 `env.QUEUE` 绑定和 `queue()` 处理函数直接接到这套队列上，Worker 代码可原样迁移。
- Durable Objects 和它的 Alarm 跟着 Workers 一起做。在那之前不做 DO，替代写法见评估报告。

## 10. 不在本文范围

评估报告里的其他建议，单独排期：

- Images：imgproxy 模板。
- Workflows：Workflow SDK + Postgres World，Hatchet 模板。

## 11. 控制面灾备（已实现）

panel 的 SQLite 快照、主密钥、CA 和必要的身份文件使用独立恢复密钥加密，支持运营者 CLI 手动备份/恢复、定期上传 S3、完整恢复验证和成功后的保留清理。SQLite 使用 `synchronous=FULL`，提升本地提交持久性，同时增加日志等写入的 fsync 成本。

配置、恢复演练和数据边界见 [RECOVERY.md](RECOVERY.md)。控制面归档不包含项目 Valkey、应用数据卷、托管数据库的数据或外部 Headscale 状态，也不代替这些数据的备份。恢复必须先停止旧 panel，避免两个控制面使用同一身份同时运行。

## 12. 对象存储

按项目开关（`storage`），默认关。开启后项目有一个由 Berth 管理的 VaultS3 源（S3 协议，桶、密钥、域名由面板管理），也可以挂接同项目里已有的 VaultS3 服务。接口见 API.md "Object storage"，结构见 ARCHITECTURE.md "Project object storage"。应用侧变量和 `berth.json` 的桶声明见 6 和 8.1。

- **热备和读从节点。** 单节点存储可选最多两个热备节点（`PUT .../storage/standbys`），主节点所在节点失联时面板提升一个热备，应用走 `BERTH_S3_INTERNAL_ENDPOINT` 时不会遇到 403。热备可以标成"读"（`read_nodes`）：校验过只读密钥后，应用得到 `BERTH_S3_READ_ENDPOINT` 和 `BERTH_S3_READ_ACCESS_KEY_ID`/`BERTH_S3_READ_SECRET_ACCESS_KEY`，读请求由读热备应答（本节点的优先，其次本地域，再其次任何读热备，最后是主节点），写请求仍到主节点。热备约落后一秒：刚写入的键从 `BERTH_S3_ENDPOINT` 读，或重试 404。已部署的应用要重新部署一次才拿到读变量。
- **节点上的 S3 网关。** agent 在每个环境网桥的网关上监听 7305（读口 7306），应用用 `http://s3.berth.invalid:7305` 访问；agent 选最近的健康成员，请求在应答前失败时换成员重放。网关会用成员自己的密钥重新签名，所以故障转移后应用不用重新部署。预签名 URL、`aws-chunked` 上传和直接写公开域名的请求不在此列。agent 没有网关时，应用仍用公开的 `BERTH_S3_ENDPOINT`。
- **集群（实验性 / 上游 Beta）。** 项目可以改用 3 或 5 个成员的 VaultS3 Raft 集群（`PUT .../storage/cluster`），每个成员固定在一个节点上，默认同时保存 `min(成员数, 3)` 份。上游 VaultS3（AGPL-3.0）5.0.16 仍称其集群模式为 beta，长时间浸泡与 5 节点扩容尚未完成真机验收（见下方已知限制）。面板拒绝让集群少于 3 个成员、少于副本数，或没有活着的多数的改动（上游不拦）。成员的节点永久丢失时要人工替换（`POST .../cluster/members/{member}/replace`），Berth 不会自动替换。
- **单节点迁入集群。** 不在原地转换：`POST .../storage/cluster/migrate`（仅 owner）在旁边建好集群，复制全部桶和对象，反复补差，最后一次补差后在一个事务里切换域名和密钥。旧存储在切换前一直在服务，失败时原样保留。切换后旧存储作为归档保留 7 天，期间可以回滚（`POST .../archive/rollback`，要输入项目名）或提前删除。已知代价：切换前签发的预签名 URL 失效；应用在重启完成前对旧密钥得到 403；复制不删除，迁移期间删掉的对象可能在另一侧重新出现。
- **没有重新部署的密钥。** 故障转移、读热备和迁移后，节点网关把应用手里的密钥翻译成它所连成员的密钥。
- **公开桶的 CDN 域名。** 公开桶可以绑自己的下载域名；入口节点的 agent 有 `edge_storage` 时，这个域名由入口的 Edge 缓存直接服务，不经面板。只允许 GET、HEAD、OPTIONS，不转发凭证，不列桶。每个桶有缓存设置：`ttl`（默认，新桶 60 秒新鲜 + 300 秒过期可用，对象最大 8 MiB）、`revalidate` 或 `off`，对象自己的 `Cache-Control` 优先。改可见性、CORS 或缓存设置会让所有入口节点丢掉该桶的缓存。可以按前缀清除缓存（`POST .../buckets/{bucket}/cache/purge`）；覆盖和删除不会自动清除，对象最长陈旧 TTL 加过期可用时间。入口节点的 agent 没有 `edge_storage`，或桶不再公开时，仍走面板的匿名代理。缓存细节见 [EDGE-CACHE.md](EDGE-CACHE.md) "Storage hosts"。
- **可观测和告警。** 存储页显示集群成员状态、容量（逻辑字节、物理占用、放大倍数）、网关计数和公开桶域名在入口的命中率；节点页给出每个节点的网关汇总。有六种组织级告警规则：`storage_member_offline`、`storage_no_quorum`、`storage_no_leader`、`storage_repair`、`storage_disk`、`storage_amplification`（默认关），见 API.md 的告警规则表。这些数据只在面板内存里，面板重启后重新测量。

已知限制（来自 [真机测试报告](REAL-HOST-TEST-2026-11.md) "Open items and known limits"）：

- 上游 VaultS3 5.0.16 仍称其集群为 beta。长时间浸泡、扩到 5 个成员和引擎升级还没有在真机上跑过。
- 真机上 3 成员集群杀掉 leader 会让 1 到 2 个写请求在选举期间得到 503，之后恢复；这类请求要由 SDK 重试。
- 单节点存储的热备约落后一秒：切换时最后一秒的写入在旧节点回来之前看不到。

