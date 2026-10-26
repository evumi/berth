# Berth 平台原语评估：CRON / DO / Queues / Workflows / Images / KV / Alarms / D1 / Config

## 结论先行

- **不接 open-compute。** 它的 KV、Queues、DO、Alarms、Workflows、Cron 都是 Worker 绑定。不跑 Workers 就用不上它的主体能力。它也不提供实例间网络隔离，项目只有两个月。
- **自己做一个很小的"调度 + 投递"内核。** 放在 panel 里，用 Go 写，对容器只暴露 HTTP 和环境变量。Cron、Queues、Alarms 共用这一套，Config 也走同一个 API 入口。
- **有现成开源引擎的，做成数据库引擎或模板。** KV 用 Valkey，D1 用已有的 libSQL，Images 用 imgproxy，Workflows 用 Workflow SDK 的 Postgres World（TS 项目）或 Hatchet（多语言）。
- **DO 不做。** 它要的是按 key 单写者的 actor 运行时，等于半个 Workers。先给出便宜的替代写法。
- **如果"DR"指灾备：** 现在 panel 自己的 `berth.db` 和 `master.key` 没有备份，这是比以上所有原语都要紧的缺口。

## 1. open-compute 能不能直接用

| 项 | 事实 | 对 Berth 的意义 |
|---|---|---|
| 架构 | Rust 写的 `ocd` 守护进程，每个实例一个受监督的 workerd 子进程。元数据用 SQLite，对象存本地或 S3。内嵌 Caddy | 又多一个入口和一套状态库，跟 Traefik 和 panel SQLite 重复 |
| 原语实现 | KV、D1、R2、DO、Alarms、Queues、Workflows、Cron、Cache、Images 都以 Worker 绑定的形式提供，标称 99% 兼容 Cloudflare | 消费端（队列消费者、DO、Alarm、Workflow、Cron 处理函数）只能是 Worker。容器只能通过它的 Cloudflare v4 风格 REST 子集做 D1 查询和发队列消息 |
| 隔离 | 官方 SECURITY.md 原话：不提供 per-Worker 或 per-instance 的网络隔离，出站可以到私网、回环和云元数据地址，要运维自己用防火墙或容器隔离。workerd 官方 README 也写明它"不是加固的沙箱" | 多组织场景必须每个组织一个容器（gVisor + Berth 的 iptables），等于多一个常驻进程加 N 个 workerd |
| 成熟度 | 2026-08-23 创建，约 2.1k star，最新 v0.3.0（10/10）。AGENTS.md 明确允许 1.0 前破坏性改动。主要一人维护。依赖自维护的 workerd fork | 不适合作为生产依赖 |
| 许可证 | Apache-2.0。workerd 本身也是 Apache-2.0 | 许可证没问题 |
| 规模 | 单机单守护进程，官方说不做 HA 集群 | 和 Berth 的多节点调度不搭 |

**可选的折中：** 以后真要 Workers，再把 `ocd` 做成"每组织一个"的实验模板，只给自己团队用。现在不做。

来源：[open-compute](https://github.com/elliothux/open-compute)、[SECURITY.md](https://github.com/elliothux/open-compute/blob/main/SECURITY.md)、[workerd 安全警告](https://github.com/cloudflare/workerd#warning-workerd-is-not-a-hardened-sandbox)

## 2. 共用内核：调度 + 投递（P0 的地基）

Cron、Queues、Alarms 本质都是"到时间了，可靠地调一次某个服务"。做一次，三个原语共用。

- **调用方向（容器 → 平台）：** 每个环境注入 `BERTH_API_URL` 和 `BERTH_TOKEN`。令牌按（组织，环境）签发，只写不读，环境删除即失效。容器经公网入口 443 访问 panel。现有 iptables 本来就放行宿主机 80/443，不用新开口子。
- **投递方向（平台 → 容器）：** panel 通过 gRPC 发 `Invoke` 给实例所在节点的 agent，agent 直接 POST 到健康实例的后端地址。服务不需要公网域名。请求带 `Berth-Signature`（HMAC + 时间戳），密钥是注入的 `BERTH_SIGNING_SECRET`。返回 2xx 算成功，其他按退避重试。
- **存储：** 单独一个 SQLite 文件（如 `jobs.db`，WAL），不和 `berth.db` 抢写锁。消息体用组织 DEK 加密（`secrets.Box`），跟变量的安全姿态一致。
- **配额：** 每组织的队列数、每日消息数、单条消息上限（建议 256 KB）、保留期（建议 7 天）、Cron 最小间隔（建议 1 分钟）、并发数。复用 `internal/panel/quota`。
- **可观测：** 每次投递记录状态码、耗时、尝试次数。UI 显示队列深度、死信列表（可重放）、Cron 运行历史。
- **预览环境：** 状态按环境隔离，预览的队列和 Alarm 从空开始，随环境删除。预览休眠时不唤醒，消息先攒着，唤醒后再投。
- **契约改动：** `proto/agent/v1` 要加 `Invoke`，以及一次性容器（见 Cron）。按 AGENTS.md 归 integrator。
- **内存：** 只是 panel 里多几个 goroutine 和一个 SQLite 文件，不影响 30 MB 量级。

## 3. 逐项建议

| 原语 | 归类 | 方案 | 开发者怎么用 | 预览 | 工作量 |
|---|---|---|---|---|---|
| **CRON** | 平台原生 | 服务上配 cron 表达式。两种目标：① 用服务镜像起一次性容器跑命令（主推）② HTTP 调服务的某个路径 | 写个命令或一个 HTTP 接口，不用 SDK | 默认不跑，可手动开 | M（一次性容器）+ S（HTTP） |
| **Alarms / 延时任务** | 平台原生 | 队列的"带 key 的延时消息"。同一个 key 再设一次就覆盖，可取消 | `PUT $BERTH_API_URL/v1/alarms/{key}` 带时间、路径和 body | 按环境隔离 | S（在队列上加） |
| **Queues** | 平台原生 | push 队列：至少一次投递、退避重试、死信、去重 id、每队列并发上限。不保证顺序 | `POST .../v1/queues/{q}/messages` 发消息，消费端就是一个 HTTP 接口 | 按环境隔离 | M |
| **Config（类 Edge Config）** | 平台原生 | 按（项目，环境）存版本化 JSON，上限 512 KB，可回滚。不放机密（机密用变量） | `GET .../v1/config` 带 ETag，支持长轮询拿更新。注入 `BERTH_CONFIG_URL` | 创建预览时复制一份生产快照，之后各改各的（待定） | S |
| **D1** | 已有（libSQL） | 直接用现有 libSQL 引擎，补文档和 HTTP 查询示例。之后用一次性容器支持"部署前跑迁移" | 注入 `LIBSQL_URL` + `LIBSQL_AUTH_TOKEN`，任意语言 Hrana HTTP 或官方客户端 | 已是每环境独立实例和独立密钥。默认空库，"从生产复制"要显式开 | S |
| **KV** | 数据库引擎 | 把 Redis 引擎默认换成 Valkey（BSD-3） | 照旧注入 `REDIS_URL` | 每环境独立实例。预览给小内存（如 64 MB） | S |
| **Images** | 模板 | imgproxy 模板（Go + libvips，Apache-2.0）。自动生成签名 key/salt，只允许读本组织的 S3/VaultS3 | 关联后注入 `IMGPROXY_URL`、`IMGPROXY_KEY`、`IMGPROXY_SALT`，按文档拼签名 URL | 预览可共用生产的只读源，或不启用 | S |
| **Workflows** | 模板 / 文档 | TS 项目：Workflow SDK + Postgres World（Berth 已有 Postgres）。多语言：Hatchet 模板（MIT，只依赖 Postgres） | WDK：`"use workflow"` / `"use step"`，设 `WORKFLOW_TARGET_WORLD` 和 `WORKFLOW_POSTGRES_URL`。Hatchet：官方 SDK + token | 每环境独立 Postgres，自然隔离 | S（文档）/ M（Hatchet 模板） |
| **DO** | 不做 | 见下文的替代写法 | — | — | 不做（真做是 L+） |

### 补充说明

**CRON**
- 一次性容器复用部署链路：同一镜像、同一套变量、gVisor、配额、日志脱敏。agent 现在已有 `ContainerEvent` 和 `exit_code`，缺的是"不做健康检查、等退出、超时就杀"的运行模式。
- 不学 Coolify/Dokploy 的 `docker exec` 进运行中的容器。那样任务和某个实例的生命周期绑死。Dokploy 还出过定时任务越权到宿主机执行命令的漏洞（[GHSA-7wmr-57mg-h5q6](https://github.com/Dokploy/dokploy/security/advisories/GHSA-7wmr-57mg-h5q6)）。
- 语义照 Railway：上一次没跑完就跳过这一次。panel 重启后错过的最多补跑一次。时区统一 UTC。
- 同一个一次性容器能力还能顺带做"部署前命令"（数据库迁移），和"手动跑一次任务"。
- 行业参考：[Railway Cron](https://docs.railway.com/cron-jobs)（执行服务的启动命令，跑完退出）、[Render Cron Jobs](https://render.com/docs/cronjobs)、[Fly 定时 Machine](https://fly.io/docs/blueprints/task-scheduling/)（只有小时/天/周/月档）、[Coolify](https://coolify.io/docs/core/automation/scheduled-tasks/overview)。

**Queues / Alarms**
- 形态参考 [Upstash QStash](https://upstash.com/docs/qstash)：HTTP 推送、重试、延时、死信。QStash 本身不能自托管，只有本地内存版开发服务器。所以要自己做。
- Cloudflare 的 Alarm 是挂在 DO 上的"每个对象一个定时唤醒"。没有 DO 时，"带 key 的延时消息"就是等价物。
- 量级预期：单个 SQLite 每秒几百条足够团队用。以后量大了再做一个队列后端插件（Valkey Streams 或 NATS JetStream），API 不变。

**Config**
- Vercel 已把 Edge Config 改名 Global Config（[文档](https://vercel.com/docs/global-config)）。它的价值是"改配置不用重新部署，读起来快"。不能自托管。
- Berth 的做法：服务读 HTTP 并在进程内缓存，按 ETag 判断是否更新。不需要 SDK，以后可以出一个几十行的小客户端。
- 必须和变量严格分开：Config 对组织成员可读，变量只写不读。UI 上标明"不要放机密"，写入时扫描疑似密钥格式并警告。

**Workflows**
- [Workflow SDK](https://github.com/vercel/workflow)（Apache-2.0，原名 Workflow DevKit）。官方 World 有 Local、Postgres、Vercel 三个。社区还有 Turso、MongoDB、Redis、SurrealDB 等。
- Postgres World 用 graphile-worker，需要常驻进程（调用 `world.start()`）。官方自己说它是参考实现，没有鉴权、不加密，要自己挡住 `/.well-known/workflow/v1/flow`（[文档](https://workflow-sdk.dev/docs/deploying/world/postgres-world)）。
- Berth 能补的平台能力：路由层支持"内部路径"，在 Traefik 上直接拒绝外部访问 `/.well-known/workflow/*`。这是 S 级工作。
- 以后可选：写一个 "Berth World"，队列部分接第 2 节的投递内核。等内核稳定、有人在用再说。
- 引擎对比：

| 引擎 | 许可证 | 依赖 | 对 Berth |
|---|---|---|---|
| Workflow SDK + Postgres World | Apache-2.0 | Postgres | TS/Next.js 首选，平台几乎零代码 |
| [Hatchet](https://github.com/hatchet-dev/hatchet) | MIT | 只要 Postgres | 多语言首选，可做模板 |
| [Restate](https://github.com/restatedev/restate) | BSL 1.1 | 单二进制，自带存储 | 轻。Virtual Object 是最接近 DO 的东西。但许可证禁止做成"对第三方开放的 Restate 平台服务"，Berth 对外开放后不能托管给外部用户 |
| [Inngest](https://github.com/inngest/inngest) | SSPL（每个版本 3 年后转 Apache-2.0） | 单二进制 | SSPL 对"作为服务提供"有传染要求，对外开放有风险 |
| [Temporal](https://github.com/temporalio/temporal) | MIT | 重（多服务 + 数据库） | 太重 |
| [Trigger.dev](https://trigger.dev/docs/self-hosting/docker) | Apache-2.0 | Postgres + Redis + ClickHouse + 镜像仓库，Web 机建议 6 GB+ | 太重。它的 supervisor 要通过 socket proxy 操作 Docker，和硬规则 6 冲突 |

**KV**
- Berth 现在的 Redis 引擎是 `redis:7.4`。Redis 7.4 起是 RSALv2/SSPL 双许可证，禁止作为托管数据库服务提供给第三方。团队自用没事。对外开放前必须换。Valkey 是 BSD-3、协议兼容，Render 的 Key Value 也是 Valkey。
- 老实例不动，新建默认 Valkey。

**Images**
- imgproxy 强制签名 URL，防止被当成开放的图片处理代理。源只放行本组织的桶。Berth 的 iptables 已挡住内网和元数据地址，能兜住 SSRF。
- 风险：Berth 没有 HTTP 缓存层，热门图片会重复处理吃 CPU。需要前面挂 CDN，或在模板里带一个缓存。

**DO（不做）**
- DO 的核心是三件事：按 key 全局唯一的单写者、就近放置、空闲休眠。这需要 actor 放置和路由，Berth 的调度单位是容器，做不到便宜。
- 便宜的替代：
  - 单副本有状态服务 + 卷 + libSQL，按 key 在进程内串行处理。
  - 多副本时用 Postgres advisory lock 或 Valkey 锁做"每 key 单写者"。
  - 定时唤醒用上面的 Alarms。
  - 真需要 actor 语义时，自托管 Restate 的 Virtual Object（仅限团队自用，见许可证）。
- 重新考虑的条件：决定做 Workers 时，DO 跟着 Workers 一起做。

**DR（如果指灾备）**
- 现状：数据库每天备份到 S3，恢复靠手动命令。panel 自己的 `berth.db`、`master.key`、`ca/` 没有备份。普通服务的卷也没有备份。
- 建议（M）：
  - panel 每小时用 `VACUUM INTO` 做快照，加密后传 S3。
  - `master.key` 单独离线保管，不和快照放一起。
  - 写一个"新机器恢复 panel"的命令，并演练一次。
  - 之后给普通卷加按需备份。

## 4. 路线图

| 阶段 | 内容 | 理由 |
|---|---|---|
| **P0** | 调度 + 投递内核（`Invoke`、`jobs.db`、签名、平台令牌）。Cron 的 HTTP 目标。一次性容器运行模式，接上 Cron 的命令目标和"部署前命令"。Redis 默认换 Valkey。D1 文档 | 地基 + 用得最多的 Cron。一次性容器顺带解决迁移 |
| **P1** | Queues + Alarms（同一引擎）。Config 存储。imgproxy 模板。路由"内部路径"。panel 自备份（DR） | 内核稳定后叠加，都是 S～M |
| **P2** | Workflow SDK Postgres World 文档和示例。Hatchet 模板。队列后端插件（量大时）。评估 Berth World | 依赖前面的能力，需求明确后再做 |
| **不做** | Workers、DO、接入 open-compute | 见第 1 节和 DO 一节 |

## 5. 需要你拍板的问题

| # | 问题 | 推荐 |
|---|---|---|
| 1 | "DR" 是 Durable Objects 还是灾备？ | 按 DO 理解，DO 不做。灾备不管是不是你想问的，都建议 P1 做 panel 自备份 |
| 2 | Workers 是"永远不做"还是"以后做"？ | 先按"以后可能做"处理，但原语 API 用 Berth 自己的 HTTP 形式，不追 Cloudflare 兼容。兼容层以后再加 |
| 3 | Cron 主推一次性容器还是 HTTP 调用？ | 两种都支持。HTTP 先上（S），一次性容器紧跟（顺带做迁移） |
| 4 | 预览环境默认跑 Cron 吗？ | 不跑。需要时按服务手动打开 |
| 5 | Config 在预览里继承生产吗？ | 创建预览时复制一份生产快照，之后独立。前提是 Config 明确不放机密 |
| 6 | 队列消息要不要用组织 DEK 加密？ | 要。CPU 成本小，和变量的安全姿态一致 |
| 7 | 队列存 panel SQLite 还是外部后端？ | 先用单独的 SQLite 文件。API 设计成能换后端 |
| 8 | Workflow 选哪个？ | TS 项目用 Workflow SDK + Postgres World。非 TS 用 Hatchet。Restate 和 Inngest 因许可证不进默认模板 |
| 9 | 会不会对外部用户开放？什么时候？ | 这决定许可证底线：对外前必须换掉 Redis 7.4，Restate、Inngest 不能托管给外部用户 |
| 10 | 预览环境的 D1/KV 能不能从生产复制数据？ | 默认不能，从空库开始。复制要显式打开并审计，和"预览不继承生产变量"同一原则 |
