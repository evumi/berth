# 方案：多地域部署下的平台服务和数据库

> 状态：方案。**WP0（KV、队列、数据库部分的契约）、WP1（panel 里的按地域 Valkey 单元）、WP2（按节点下发、agent 读端口）、WP3（队列和闹钟的地域语义）、WP4b（对象存储只读副本）和 WP4c（成员密钥不靠重新部署）已实现**，见下方"实现记录"；其余工作包未实现。事实截至 2026-11-24，代码引用对应 `main` 的 b7116ff6。
> 【待验证】表示只从代码和文档推出、没有在真机上跑过；本文所有延迟数字都是公网典型值，不是 Berth 的实测（东京 nrt ↔ 新加坡 sgp 取 70 ms 往返，§6 要测）。
> 上一次真机测试（`docs/REAL-HOST-TEST-2026-11.md`）所有节点都在 Vultr nrt 一个地域，"地域"只是节点标签，所以**跨地域的真实行为没有测过**。

## 结论先行

**一个应用同时跑在东京和新加坡时，今天的状况是：** KV、队列、闹钟（延迟消息）、对象存储各只有一份，钉在一个节点上，另一个地域的应用靠网格跨地域访问。能连上，但每次访问都付一次跨地域往返，而且那一个节点所在的地域出事，两边都不可用。数据库的多地域成员已经能用，但"主库在哪个地域"没有人管，而且读写都只去主库。

**代码里读出来的问题（今天就存在）：**

1. **Valkey 的放置不看应用在哪。** 隐藏服务创建时没有 `deployment_regions`（`capabilities/valkey.go:100`），按空闲内存选节点，之后卷钉死。应用在东京、Valkey 在新加坡是默认结果。
2. **主库会在地域之间来回跑。** 每次部署多副本数据库，主库都切到"该版本里序号最小的副本"，不看地域（`deploy/cluster.go:1537` `switchTarget`；`TestClusterRollingSwitchover` 断言新主库就是 1 号）。两个地域各有成员的 PostgreSQL，部署一次主库在 m0，再部署一次在 m1，如此往返。`deployment_regions` 的顺序只管创建时的铺开，不管主库。
3. **对象存储的域名不走"就近 DNS"。** `hostdns.Wanted` 明确跳过 `StorageEndpoint` 域名（`hostdns/hostdns.go:458`），`BERTH_S3_ENDPOINT` 是公网 `https://s3.<org>.<base>`（`objectstorage/bindings.go:274`）。东京的应用解析到哪个入口取决于通配符 DNS，请求先走公网到某个入口，再走网格到存储节点；大对象也走公网。
4. **单成员 Valkey 的节点丢了没有任何自动恢复。** `queueFailover` 跳过带卷的服务（`deploy/failover.go:304`），KV、队列、闹钟三者同时不可用，直到那个节点回来。多成员（1/3/5）才会自动提升，且只有 Redis/Valkey 和 libSQL 如此。
5. **PostgreSQL 和 MySQL 的主库节点丢了，没有任何自动或手动的提升路径**（ARCHITECTURE §16b "Not in this version"）。跨地域副本今天只是只读的灾备副本，不是故障转移。
6. **远端消费者的吞吐有上限。** 推送队列的 `pump` 逐个 `Claim`，每次一次 `EVAL` 加 `WAITAOF`（`configsrv/dispatch.go:204`）。消费者在东京、Valkey 在新加坡时，每个队列每个节点最多约 1/RTT 次领取，70 ms 往返就是每秒十几次，批大小 10 时约 140 条/秒的上限（推算，【待验证】）。
7. **KV 的新连接是三次往返。** agent 的 KV 代理每接一个客户端连接，先向后端建一条新 TCP（`configsrv/kv.go:152` `proxyKV`），客户端再 AUTH，再发命令。不复用连接的客户端（函数计算式的运行时）每次操作约 3 个往返，70 ms 往返就是 210 ms。

**推荐设计（"每个地域一个单元"）：**

- **项目 Valkey 变成按地域的"单元"（cell）。** 新增模式 `regional`：每个选定地域一个独立的 Valkey 隐藏服务（今天的实现整体复用，每单元 1 或 3 个成员，都在本地域），**单元之间不复制**。现有的 Valkey 保留为"home 单元"，闹钟永远在它上面。默认仍是 `single`，今天的行为不变。
- **就近靠 panel 按节点下发，不靠 DNS。** config Syncer 本来就是按（节点，环境）推送，只是 `entry()` 不带节点（`config/sync.go:251`）。让它按节点所在地域选单元，`BERTH_KV_URL`、队列接口原样不变，应用不用改。
- **队列按单元走：** 本地域发、本地域收；可以用 `region` 参数显式发到别的地域；本地域单元不可达时，只有显式打开 `spill` 才发往下一个地域（默认关，因为数据可能不能出地域）。延迟消息和队列的延迟一致；**闹钟（按 key 覆盖）保持全局语义，永远在 home 单元**。
- **KV 在 `single` 模式下加"就近读"：** 多成员 Valkey 本来就能跨地域放成员，新增 `BERTH_KV_READ_URL`（agent 另开一个端口，连本地域的成员，只读，可能落后）。
- **对象存储：一个主、地域内只读副本、agent 本地网关。** 主库写，已有的 standby 机制加上"只读副本"角色，应用得到 `BERTH_S3_READ_ENDPOINT`；传输走 agent 在网桥网关上的 S3 转发端口（和 KV 一样），不再绕公网入口和 TLS，也不依赖 DNS。公网域名保留给预签名 URL 和外部访问。
- **数据库：** 把 `deployment_regions` 的第一项定义为"首选主库地域"，部署切换时优先切到该地域的副本；PgBouncer、ProxySQL、forwarder 各开一个"就近只读"入口（`POSTGRES_READ_URL` 等），写仍然去主库；PostgreSQL/MySQL 的"无主库自动恢复"另列为最后一期，由运营者确认后触发，不做自动。
- **先测再做：** 第 0 期只做真机基线测量（§6），把本文的推算换成实测，再决定第 2、3 期的优先级。

## 1. 平台服务现状

### 1.1 共同的访问路径

一个容器访问平台服务，不管服务在哪个节点，都走**本节点的 agent**：

```
 东京应用容器 (env E)                东京节点 agent                          新加坡节点
   redis://…@<网桥网关>:7301 ──▶ configsrv KV 代理 ── 新建 TCP ── 网格 WireGuard ──▶ Valkey (卷钉在这里)
   POST $BERTH_CONFIG_URL/v1/queues/… ─▶ configsrv /v1/queues ── EVAL+WAITAOF ──────▶ 同一个 Valkey
   队列推送消费者 ◀── dispatcher: Claim/Settle (跨地域) ────────────────────────────▶ 同一个 Valkey
   https://s3.<org>.<base> ──公网──▶ 某个入口 ──网格──▶ VaultS3 (主)
```

- 后端地址是实例所在节点自己的网格 IP 加发布端口（`ARCHITECTURE.md` §11）；agent 是宿主机进程，直接拨过去，没有第三个节点参与。网格不通 UDP 41641 时才绕 DERP（在 panel 所在地域），多一次往返（`GEO-ROUTING.md` "Spotting relayed ingress nodes"）。
- panel 不在数据路径上，panel 停了 KV 和队列照常（agent 缓存了环境配置）。
- 没有任何东西按地域选后端。`EnvKV`、`EnvQueues`、`EnvD2` 都是"每个环境一份"，同一环境的所有节点收到同样的后端。

### 1.2 逐项现状

| 服务 | 怎么开 | 放在哪 | 应用怎么到 | 地域相关配置 | 地域或节点故障 |
|---|---|---|---|---|---|
| **KV**（Valkey） | 项目开关 `kv`（`PLATFORM-SERVICES.md` §5、§6），三个能力共用一个 Valkey | 隐藏数据库服务，单副本，卷钉在创建时选的节点；`Replicas` 1/3/5 可选（`capabilities/valkey.go:164`）；创建时不带 `deployment_regions`（`:100`） | `BERTH_KV_URL` 指向本节点 agent 的 7301 端口，agent 不解析协议，转发到 `EnvKV.backend`（`configsrv/kv.go:152`）；多成员且无 HAProxy 时 agent 用 ROLE 探测跟随主库（`configsrv/masters.go`） | 有：`PUT .../capabilities/valkey/regions` 给隐藏服务设 `deployment_regions`（`capabilities/valkey.go:225`），成员按地域铺开（§10 "Deployment regions"）。没有任何"用户在哪个地域"的概念 | 单成员：节点丢了不恢复（`failover.go:304`）。多成员：`--offline-grace`（默认 2 分钟）后提升最先进的副本，且只在副本也都失联主库时才提升（`ARCHITECTURE.md` §16b "Redis primary failover"） |
| **队列** | `queues` | 同一个 Valkey，键前缀 `e:<env>:q:`，消息体加密 | `/v1/queues` 在本节点 agent；**每个 agent 只给本节点上运行的消费者投递**，但领取、确认都对同一个 Valkey 做，是跨地域写（`dispatch.go:204`、`queues.go:273`）；没有消费者的 agent 每 5 秒 `Tick` 一次 | 无 | 同 KV。Valkey 不可达时发送 503，消费者停；消息在 AOF 里，节点回来后继续 |
| **延迟消息** | 队列的 `delay_seconds` | 同队列：`delayed` zset，到点由任一 agent 的 `Tick`/`Claim` 搬到 `ready` | 同队列 | 无 | 同队列。到点后要有消费者所在节点的 agent 领取 |
| **闹钟** | `alarms` | 内部队列 `_alarms`，同一个 Valkey | `PUT /v1/alarms/{key}`；按 key 覆盖靠的是"只有一个 Valkey" | 无 | 同队列 |
| **对象存储** | 项目开关 `storage`（`internal/panel/objectstorage`） | VaultS3 托管源，节点在启用时指定或自动选，卷钉死（`objectstorage/manager.go:409`）；最多两个 standby，各自一个节点，由主库原生推送复制，约晚 1 秒（`standby.go:54`） | `BERTH_S3_ENDPOINT = https://s3.<org>.<base>`（`bindings.go:274`），经入口路由到主库；`localClient` 和所有路由只到主库；standby 没有对外域名 | 无地域概念，standby 选的是节点；另有"节点副本"和 S3 目标副本，是异步全量扫描，应用不读它们 | 主库节点离线超过宽限期：`PromoteStorage` 在同一事务里把主库换成 standby，端点域名随之移动（`deploy/failover.go:241`）；**已绑定的应用拿到 403 直到重新部署**（`ARCHITECTURE.md` "Standbys"） |
| **Cron / Config** | `cron`（不需要 Valkey）、Config | 不是存储：Cron 由 panel 调度、在节点上起容器；Config 缓存在每个 agent 的内存里 | 本节点 agent | 不涉及 | Config 在每个节点本地，本来就是"每地域一份" |

### 1.3 东京 + 新加坡应用的具体问题

假设 Valkey、对象存储主库在新加坡，应用两边各有实例，东京节点 → 新加坡节点往返 70 ms（【待验证】）。

| 操作 | 新加坡实例 | 东京实例 | 依据 |
|---|---|---|---|
| KV 一次命令（长连接） | < 1 ms | ≈ 70 ms | 经 agent 转发，一个往返 |
| KV 新连接加 AUTH 加一次命令 | 几 ms | ≈ 210 ms | 建连、AUTH、命令各一个往返（`proxyKV` 先拨后端） |
| 发队列消息 | 几 ms 加 fsync | ≈ 70 ms 加 fsync | `EVAL` 和 `WAITAOF` 在同一连接同一 pipeline（`internal/queues/durability.go`）。有副本时 `WAITAOF 1 <n>` 再等 n 个副本落盘，副本在本地域则很快 |
| 东京消费者每秒领取次数 | 数百到数千 | ≈ 14 | `pump` 逐个 `Claim`，每个 70 ms |
| 对象 GET 的首字节（新连接） | 几十 ms 加 TLS | ≈ 3 个往返，约 210 ms | 解析到哪个入口取决于通配符 DNS（存储端点被 `hostdns.Wanted` 跳过）；也可能是第三个地域的入口，再多一跳 |
| 大对象吞吐 | 内网 | 公网、单流、70 ms 往返 | 对象不走网格路径，出口流量计费也在这条路径上 |

**单点故障：** 新加坡整个地域不可达时，东京的应用没有 KV、不能发队列消息、拿不到闹钟、读不到对象，即使东京自己的节点全部健康。单成员 Valkey 还没有恢复路径。

**数据位置：** 想让某地域的数据留在该地域（合规或成本），今天做不到：项目的 Valkey 只有一份。

**不是问题的部分（别误诊）：** 东京应用"能不能连上"没有问题，网格路径是通的，隔离规则也允许（agent 在每个网桥网关上监听，iptables 已经开口）。panel 不在数据路径上。

## 2. 推荐设计：平台服务

### 2.1 原则和被否决的方案

**原则：** 应用代码和环境变量不变；就近由 panel 按节点选定；一致性语义写进接口；默认行为不变，地域化是显式开关；每个地域独立可用，一个地域出事不拖垮别的地域。

| 方案 | 结论 |
|---|---|
| **A. 每地域一个独立单元（推荐）** | 复用今天整套 Valkey 实现，单元内可多成员，单元间不通信。语义简单：本地域的数据留在本地域，故障隔离在地域内 |
| B. 一个全局主库加各地域只读副本 | 对 KV 读有用（作为 `BERTH_KV_READ_URL` 保留），对队列没用：领取、确认、重试都是写，副本不能领取 |
| C. 跨地域双主或 CRDT | Valkey 没有，自己做是一个数据库项目。否决 |
| D. 所有数据按 key 哈希分到各地域 | 一个地域故障丢一部分 key，应用无法理解；队列顺序和闹钟覆盖语义坏掉。否决 |
| E. 只改文档，让用户自己建多个项目 | 应用要自己选实例，凭据、预览、配额全要自己管。否决 |

### 2.2 KV

**模式：**

- `single`（默认，现状）。可选：给 Valkey 设 `deployment_regions` 和 `members`，主库落在首选地域，其他地域的成员做灾备和就近读。
- `regional`：`regions: ["nrt", "sgp"]`，每个地域一个单元。现有 Valkey 是 home 单元（它所在的地域必须在列表里，否则 409，不搬数据）。其余地域各创建一个新的隐藏服务，`deployment_regions` 固定为该地域，`Replicas` 为 1 或 3（地域内多成员沿用今天的复制、写入多数派和自动提升）。

**语义（写进文档和界面）：**

- 每个单元是独立的数据集。东京写的键新加坡看不到。适合缓存、限流、会话（按地域粘性）、去重窗口；不适合"全球唯一"的状态。要全局状态用 `single`，或者自己选一个地域写。
- 同一环境在各单元里是同一个 ACL 用户和同一个密码（`valkey_users` 是按环境一行，一个密码，应用到每个单元；ACL 本来就要应用到每个成员，`capabilities/valkey.go:528`）。键前缀不变。
- 预览环境只用 home 单元（预览共用一个能力范围，`CAPABILITY-SCOPES.md`；没有跨地域的需求，也避免预览把单元数乘上去）。

**就近读（`single` 模式、多成员）：** `BERTH_KV_READ_URL=redis://env-…@<网关>:7302/0`。agent 在网关上多开一个端口，连接转发到"本地域内的成员，没有就最近一个在列表里的地域的成员"，不管角色。Valkey 副本本身拒绝写（`READONLY`），ACL 在每个成员上都有。读可能落后；文档要求"写后立即要读到的值用 `BERTH_KV_URL`"。agent 已经为每个成员保持 ROLE 探测连接（`masters.go`），选成员不增加新的探测。

### 2.3 队列、延迟消息、闹钟

**队列（`regional` 模式）：**

- 队列定义（`queues` 表）仍是按环境一份，在每个单元里都存在；`SetConfig` 给每个节点推它所在地域单元的后端。生产者发消息到本地域单元；本地域的消费者从本地域单元领取。生产者和消费者之间的网络路径完全在地域内。
- **跨地域发送是显式的：** `POST /v1/queues/{q}/messages` 加 `region`（SDK 的 `send(body, {region: "sgp"})`），agent 用同一个环境用户直接拨那个单元（panel 把所有单元的后端下发给每个节点，agent 只接受列表里的地域名，租户给不出任意地址）。
- **消费者所在地域：** 推送队列的消费者是同一环境里一个服务；如果它在地域 R 没有运行实例，R 的单元里没人投递，消息会等。界面按队列显示"每个地域的积压和有无消费者"，并在保存、部署时警告。第二期再做"生产者发送时选最近的、有消费者的单元"（panel 知道消费者实例在哪，可以按节点预先算好）。
- **`spill`（默认关）：** 开启后，本地域单元不可达（连接失败、503）时，agent 按下发的地域顺序改发下一个单元，并在消息头记 `spilled_from`。至少一次的语义本来就要求消费者幂等，所以不增加新的重复风险；默认关是因为消息可能不能离开本地域。
- **去重（`dedup_id`）、每天消息数、`maxmemory`：** 都是按单元算。每天配额变成"每个环境每个单元每天"，文档写明；`--queue-messages-per-day` 不改含义。
- **死信、重放、统计、测试消息：** 管理接口加 `?region=`，默认 home；队列页汇总各单元，行内显示地域。
- 消息密钥（`QUEUE_MESSAGE_KEY`）按环境，所有单元共用，不需要迁移。

**延迟消息：** 就是队列消息带 `delay_seconds`，随队列走，在发送地域的单元里到点，由该地域的消费者收到。

**闹钟：** `PUT /v1/alarms/{key}` 保持"一个 key 同时只有一个、再设覆盖"。这靠单一存储，所以闹钟**永远在 home 单元**，不随 `regional` 拆开。非 home 地域的 agent 设置、取消闹钟是跨地域写（低频，可接受），到点由任一地域里有闹钟目标的节点领取（和今天一样）。这是一个明确写入文档的例外：闹钟是全局的，不是地域化的。home 地域不可达时闹钟不可用；给 home 单元 3 个成员且 `deployment_regions` 含灾备地域可以缓解（见 2.8）。

### 2.4 对象存储

对象数据通常需要全局可见（东京上传、新加坡读取），所以**不做每地域独立的桶**，做"一个主、地域内只读副本"：

- **写入永远去主库。** 主库的地域由所有者选定（今天是选节点，`EnableInput.NodeID`）。东京写要付一个往返；大对象建议用预签名 URL 直传主库（语义和今天一样）。
- **只读副本是 standby 的新角色。** `PUT .../storage/standbys` 的每个 standby 加 `read: true`（默认 false，向后兼容）。已有的机制不变：原生推送复制、standby 单独的管理员密钥、按成员的绑定密钥（`bindingRecord.Members`）。新增：绑定给每个有 `read` standby 的地域发一个**只读**的绑定密钥（IAM 只给 `GetObject`、`ListBucket`，在 VaultS3 的 policy-only 模式下，和今天按桶授权的方式一致）。
- **应用拿到两组变量：** `BERTH_S3_ENDPOINT`（写，主库，不变）和 `BERTH_S3_READ_ENDPOINT`、`BERTH_S3_READ_ACCESS_KEY_ID`、`BERTH_S3_READ_SECRET_ACCESS_KEY`（读，本地域副本；本地域没有则等于写端点）。panel 在 `RunContainer` 下发时按目标节点的地域填，`capabilities.Agents.Send` 已经带着 `nodeID`（`capabilities/agents.go:44`），只需把它传给 `prepareRun`。变量只写不读、日志脱敏，和今天的 `BERTH_S3_*` 一样（规则 3、5）。
- **本地网关替代公网入口：** agent 在每个环境网桥的网关上再开两个 TCP 转发端口（和 KV 的 7301 同一机制，iptables 只多开一个口子）：写端口转发到主库，读端口转发到本地域成员。内部端点是 `http://<网关>:<端口>`（路径式、SigV4 签名，签名里的 Host 就是网关地址，不依赖 DNS 和证书）。这样解决现状里的三个问题：公网绕行、TLS 握手、通配符 DNS 随机落到远端入口。公网端点保留，用于预签名 URL 和外部客户端。
- **读后写一致性：** 副本约晚 1 秒。刚写入的对象从本地域副本读可能 404。文档约定：404 时回源主库重试一次（SDK 没有 S3 客户端，写进使用示例）。
- **故障：** 主库地域丢了，`PromoteStorage` 提升 standby（今天已有，跨地域 standby 本身可用，【待验证】）；提升后**应用拿到 403 直到重新部署**是已知窗口，建议单独做一个小工作包：成员密钥改为通过 agent 配置下发，不依赖重新部署（见 WP4c）。

### 2.5 客户端怎么找到最近的实例

- **不新增 DNS。** KV、队列、对象存储的就近全部由 panel 在每个节点的配置里决定：`config.Syncer.entry()` 增加节点参数，`pushEnv`/`SyncNode` 本来就是按节点调用，指纹加上地域，节点迁地域或单元换后端时自然触发一次推送，agent 已有"配置变了就关闭该环境的代理连接"的处理（`kv.go`、`closeKVConnsLocked`）。
- **选择规则：** 节点所在地域有单元就用它；没有（地域没有标签，或不在列表里）就用 `regions` 列表里第一个在线的单元；列表顺序就是回退顺序（和地理路由的规则同一风格，不是测出来的延迟）。
- **节点没有地域标签**时只能用 home，并在节点页和能力页提示。
- **应用环境变量不变**：`BERTH_KV_URL` 里的主机名本来就是 `kv.berth.invalid`，agent 改写成网关地址（`ARCHITECTURE.md` §20 "Apps"）。

### 2.6 API 和界面

- `GET /orgs/{org}/projects/{project}/capabilities`：`valkey` 增加 `mode`（`single|regional`）、`home_region`、`cells: [{region, status, members, member_status, node_ids, used_memory, error}]`。`single` 时 `cells` 只有 home 一项。
- `PUT .../capabilities/valkey/mode`（所有者）：`{mode: "regional", regions: ["nrt","sgp"], members_per_cell: 1|3}`，异步创建单元，单元 `provisioning → ready/failed`，失败重试沿用今天的"再开一次"。回到 `single` 要 `confirm: "<项目名>"`，删除非 home 单元的数据。
- 队列和 KV 浏览器接口加 `?region=`；`/v1/queues/.../messages` 加 `region`（和可选的 `spill`）。
- 对象存储：`PUT .../storage/standbys` 加 `read: bool`；视图里 standby 带 `region` 和 `read`；绑定视图列出读端点所在地域。
- 界面：项目设置的能力区，Valkey 一行下增加"地域"分段：模式切换、单元列表（地域、状态、成员、内存）；队列页的地域筛选和"本地域有无消费者"；存储页的 standby 加"只读副本"开关；节点页保留现有的地域标签。设计上沿用现有组件。
- 所有端点按现有规则：成员以上可改、所有者改模式、审计不记值，新表走 `store.Org(orgID)`，每个方法有跨租户测试。

### 2.7 迁移

- 迁移 0097（SQLite 和 PostgreSQL 各一份）：`project_valkey_cells(project_id, region, service_id, status, error, memory_limit_mb, used_bytes, …)`，主键 `(project_id, region)`；`project_valkeys` 增加 `mode`、`home_region`。**现有行不变**，home 单元就是它。没有新行就等于 `single`，回滚到旧二进制安全（旧二进制忽略新表和新列，只是看不到 `regional`）。
- `single → regional`：新增的地域各起一个空单元；队列定义、环境用户、消息密钥同步过去；**不搬数据**，已有的键和消息留在 home。应用重新部署不需要（变量不变），agent 在单元就绪后收到新的后端。
- `regional → single`：要求确认；先停用非 home 单元的路由（agent 改回 home 后端），再拆除，数据丢弃。拆除沿用 `Teardown.DeleteService` 的持久清理。
- 升级顺序：agent 先于 panel（新字段对旧 agent 无害：旧 agent 忽略 `region`、`read_url` 等新字段，行为退回 home 单元；panel 在检测到节点不支持时在能力页警告）。

### 2.8 失效情况

| 情况 | `single`（现状） | `regional` |
|---|---|---|
| 一个地域的某个单成员节点丢了 | 整个项目 KV、队列、闹钟不可用，无恢复 | 只该地域的 KV 和队列不可用；别的地域不受影响。单元用 3 个成员则节点丢失自动提升 |
| 整个地域丢了 | 同上 | 该地域的应用本来也丢了；其他地域照常。home 地域丢了：闹钟不可用，其他地域的 KV 和队列照常 |
| 单元不可达，应用在发消息 | — | 503（`durability_unknown` 规则不变）；开启 `spill` 才改发别处 |
| 单元不可达，应用在读 KV | 连接被关 | 连接被关，**不自动改读别的单元**（会读到空或旧数据，比报错更糟） |
| 单元的 3 个成员跨了两个地域（2+1），2 个那边丢了 | 主库失联，剩余成员无写入多数派，只读 | 同左；建议单元的成员都在本地域，灾备成员最多 1 个且另一个地域 |
| 灾备成员 | `deployment_regions` 设成 `[主地域, 灾备地域]`、`members: 3`，成员先按地域铺开 | 对每个单元同样可设；依赖 §3 的 WP5，不然部署一次主库就会漂到灾备地域 |
| 每个单元的备份 | 每天一次，沿用今天的 Redis 备份路径 | 每个单元各自备份，备份对象键含地域 |

### 2.9 限制

- 每个项目的 `regional` 单元最多 4 个地域（可配置），每个单元最多 5 个成员；单元内存上限、容器内存预留同今天（默认 64 MB、容器约 128 MB）。隐藏服务不计租户配额（今天也是），所以单元数要由这个上限和一个平台开关控制，避免用地域数乘出无上限的资源。
- 地域标签是管理员拥有的节点属性（`PATCH /nodes/{node}`），单元地域必须是已有标签；单元所在地域没有可调度的工作节点时，创建失败并写明原因（沿用 `scheduler.ErrRegionUnavailable`）。
- 单元之间没有复制、没有跨单元事务、没有全局 `SCAN`；键只在单元内可见。
- 每个环境每个 agent 的 KV 连接上限 512（`maxKVConnsPerEnv`）和 200 次/秒限速不变。
- 预览只用 home。

### 2.10 遵守的硬规则

- **规则 1：** 单元就是数据库服务，沿用常量启动脚本和 `RunContainer`，没有拼 shell；agent 新增的是 TCP 转发，不起进程。
- **规则 2：** 新表和新方法都在 `OrgStore`；地域参数用面板下发的单元列表校验，别的组织的项目、单元是 404；跨租户测试覆盖。
- **规则 3、4、5：** `BERTH_KV_READ_URL`、`BERTH_S3_READ_*` 都是只写不读、日志脱敏的平台变量，值不出现在日志、错误、事件里；读密钥是只读授权；构建密钥不受影响。
- **规则 6：** 不引入宿主机挂载、特权或引擎套接字；每个单元和只读副本都是 gVisor（有 `runsc` 的节点）下的普通托管服务。agent 新开的网关端口按现有方式在 `BERTH-ISO-IN` 里各开一个口子，仅对自己的网桥。
- **规则 7：** 预览不继承生产变量，只用 home 单元和预览自己的 ACL 用户；复制变量仍是显式操作。

## 3. 数据库跨地域

### 3.1 今天已经能用的（按代码逐项推演）

| 项 | 结论 | 依据 |
|---|---|---|
| 成员放在两个地域 | **可以。** `deployment_regions: [nrt, sgp]`，`replicas` ≥ 2：每个副本按"副本数最少的地域，平手取列表靠前的"放，地域内再选副本最少、空闲内存最多的节点 | `scheduler/scheduler.go:403` `spreadRegions`；`TestClusterRegionsSpreadMembersRegionFirst`（2 成员一边一个，3 成员 2+1）。我在本机跑了 `go test ./internal/panel/deploy -run 'Region\|Cluster\|Promote\|Failover'`，全部通过，用的是假 agent，不是真机 |
| 复制走网格 | **可以。** 副本通过成员别名 `<slug>--m<k>` 经东西向代理拨主库，PostgreSQL 流复制、MySQL GTID、Redis、libSQL 的 gRPC 复制（5001 作为额外端口发布）都走这条路 | `ARCHITECTURE.md` §11、§16b、"D2 replicas"；`d2_replication_docker_test.go` 是同网络 dind，不是跨地域 |
| 客户端到主库 | **可以。** 代理（PgBouncer、ProxySQL）跑在每个成员的节点上，应用所在节点有本地代理就连本地代理，由它转发到主库；没有本地代理则 east-west 对其他节点的代理轮询 | `ARCHITECTURE.md` §16b "Entry point"；`eastwest/compute.go:260`（本地有实例就不加代理别名） |
| Redis/Valkey 客户端 | **可以。** agent forwarder 对每个成员保持 ROLE 探测，跟随主库，主库换了会关连接让客户端重连 | `ARCHITECTURE.md` "Agent forwarder"，`configsrv/masters.go` |
| Redis/Valkey、libSQL 主库节点丢失 | **自动提升。** 离线超过 `--offline-grace`（默认 2 分钟），且所有可达副本都失联主库时提升复制偏移最大的副本（libSQL 还要探测）；地域只在平手时参考 | `deploy/failover.go:220` `failoverNow`；`cluster_promote*.go`；TestRedisFailover*、TestD2Failover* |
| MongoDB | **复制和选举是原生的。** 副本集成员互相选举，驱动跟随；`MONGO_REPLICA_KEY` 认证。多地域的前提是投票成员数 ≥ 3 | `ARCHITECTURE.md` §16b "MongoDB elections" |
| 把成员迁进选定地域 | **可以**（PostgreSQL、MySQL、Redis）：先加地域内成员，再把主库切过来，再删地域外成员；MongoDB 和 libSQL 不行，要求数据迁移 | `ARCHITECTURE.md` §10 "Replicated databases"；`TestClusterRegionsEvacuate*` |
| 计划内切换 | **可以，无数据丢失。** PgBouncer 暂停、旧主库 fence 并干净停机、目标追平后提升；MySQL 用 GTID | `ARCHITECTURE.md` §16b "Switchover" |
| 复制滞后可见 | `GET .../members` 给每个成员 `lag`（Postgres 字节、MySQL 和 Mongo 秒） | `docs/API.md` "Replicated database members" |

### 3.2 今天不行或有问题的

1. **主库在哪个地域没有人管，且每次部署都会换。** 见结论 2。表现：两个地域的 PostgreSQL，部署前主库在新加坡（m0），部署后在东京（m1），再部署回新加坡。应用跨地域的次数随之反转，没有任何提示。`placement` 计划也不报告主库在哪个地域（`placement/placement.go` 只记录实例和角色，不汇总）。
2. **读写都去主库。** 没有只读入口：全仓库没有 `*_READ_URL`；PgBouncer 只有一个指向主库的 `[databases]` 条目；ProxySQL 虽然配了读主机组 20（所有成员都在里面，`databases/cluster.go:616`、`:638`），但用户的默认主机组是写组 10 且没有查询规则（`:640`），读不会进 20；Redis forwarder 只到主库。远端地域的每条语句付一个往返，PgBouncer 事务池下事务里的 N 条语句就是 N 个往返。
3. **PostgreSQL 和 MySQL 的主库节点丢了没有恢复路径。** `queueFailover` 跳过 `databases.Replicated(svc)`（`failover.go:304`）；主库角色只在部署里变（`ARCHITECTURE.md` §16b "Not in this version"）。主库的节点不回来，写入就一直停着；副本只能读（经只读的 `Members`/备份）。没有"运营者确认后强制提升"的操作。
4. **复制是异步的**（没有 `synchronous_standby_names`，没有半同步，`databases/cluster.go:348`），跨地域的副本落后约一个往返加应用时间，丢主库节点会丢最后这一段。Redis 的 `min-replicas-to-write` 在 3 个成员时是 1，在副本和主库跨地域时会让主库在副本失联时拒写，这是对的但要知道。
5. **没有地域优先的后端排序。** 应用所在节点没有本地代理时，east-west 对所有远端代理轮询，不分地域（`ARCHITECTURE.md` "Agent forwarder"："Ordinary services forward round robin over the listed backends"）。
6. **MongoDB 没有给主库偏置地域**（没有成员优先级），选举可以把主库选到任一地域；驱动用 `readPreference=nearest` 理论上能就近读（成员别名在本节点的 Docker 网络别名或 east-west 代理上都能解析），【待验证】。
7. **libSQL（D2）的就近读没被用上。** sqld 副本本来就读本地、写转发到主库，但 `EnvD2` 给所有节点同一个"主库优先"的后端（`d2/agents.go:14`），副本只在主库不健康时才被用。

### 3.3 推荐设计

**(1) 首选主库地域 = `deployment_regions` 的第一项。** 不加字段。`switchTarget` 改为：只在"该版本、流复制正常"的副本里，先选第一首选地域内的，再按序号。主库本来就在首选地域内、且是当前版本时不动。计划接口 `placement` 增加 `primary: {member, region, in_preferred}`，界面在主库不在首选地域时提示。MongoDB 的成员优先级按地域设置（首选地域的成员优先级高一档，`rs.reconfig`），选举偏向首选地域。改变首选地域 = 调整列表顺序后部署一次，走计划内切换，不丢数据。这一条不改任何协议，是整个多地域数据库最小、价值最高的一个改动，也是 §2.8 里"单元带灾备成员"的前提。

**(2) 就近只读入口，写仍去主库：**

| 引擎 | 只读入口 | 实现要点 |
|---|---|---|
| PostgreSQL | `POSTGRES_READ_URL`，同一个代理的另一个库名或端口 | PgBouncer 的 `[databases]` 增加 `<db>_ro` 指向本节点上的副本成员（没有则本地域内最近的副本，再没有就主库）。配置版本哈希已有（`ProxyConfigVersion`），沿用 |
| MySQL | `MYSQL_READ_URL` | ProxySQL 的读主机组 20 已经有；增加一个只读用户（默认主机组 20）并按成员地域设 `weight`，本地域成员权重最高、远端成员只在本地域全部不可用时才取（ProxySQL 的 `mysql_servers.weight` 是按比例，不是严格优先，需要验证；不行就按节点生成只含本地域成员的读主机组）。读主机组为空时回落到写组 |
| Redis/Valkey | `REDIS_READ_URL` | forwarder 增加只读路由，跟随"本地域成员，不管角色" |
| MongoDB | 不新增；文档建议 `readPreference=nearest` | 先验证再决定要不要写进示例 |
| libSQL/D2 | 无新变量 | `EnvD2` 按节点选择：本节点或本地域成员优先，写由 sqld 自己转发到主库；这是少数已经具备"本地读、转发写"能力的引擎 |

**延迟和一致性（写进文档，不隐藏）：**

- 写（和默认的 `*_URL`）：应用在非主库地域，每次提交至少一个往返；事务内每条语句各一个往返（代理是逐语句转发）。建议写多的服务放在主库所在地域，或把多条语句合成一个事务块或存储过程。
- 读（`*_READ_URL`）：本地域，约一个本地往返，但**可能落后**主库一个复制间隔（一个往返加应用，正常几十到几百毫秒；写入突发时可能更长）。没有读己之所写的保证；刚写入后要读到的数据用主库入口。PostgreSQL 可以按需查 `pg_last_wal_replay_lsn()` 自行等待，MySQL 可以 `WAIT_FOR_EXECUTED_GTID_SET`；这些由应用决定，Berth 不做会话级一致性。
- 复制滞后超过阈值（默认 30 秒，可配置）时，只读入口自动回落到主库并记事件，避免长期读到陈旧数据。阈值读自 `GET .../members` 已有的 `lag`。

**(3) 跨地域故障转移，分三类处理：**

- Redis/Valkey、libSQL：已有，保持。把"自动提升后的主库地域"在界面上标出来，下次部署时 (1) 会把主库切回首选地域。
- MongoDB：原生选举。两个地域放 3 个投票成员（2+1）时，丢掉含 2 个的地域就失去多数；文档建议 3 地域各 1 个，或只在一个地域放投票成员、另一地域放 `votes: 0` 的只读成员。
- PostgreSQL、MySQL：**不做自动提升**（跨地域脑裂的代价高于一次人为确认）。最后一期提供"运营者确认的强制提升"：`POST .../services/{service}/promote {member, accept_data_loss: true, confirm}`，所有者，要求旧主库的节点已离线超过宽限期且 panel 确认其不可达；写入 `pending promotion` 标记（沿用现有标记）；旧主库回来时在 `OnHello` 里 fence 并重新做副本（和 libSQL 的 `fenceLibSQLPrimaries` 同一思路）。这是整个提案里最大也最危险的一块，放最后，且独立于其他工作包。

**(4) 就近后端排序（小）：** east-west 路由给每个后端带地域，转发器优先同地域后端，只有同地域全部失败才用远端（不是加权轮询）。panel 的 `Compute` 已经知道每个后端的节点，只需附上地域（需要 proto 新字段和转发器小改）。

**被否决：**

- 用同步复制换零丢失：跨地域每次提交多一个往返，把所有写的延迟翻上去；留给需要的用户通过引擎自己的参数（Berth 不拦）。
- 自动提升 PostgreSQL/MySQL：没有仲裁者（witness）时无法区分"节点挂了"和"地域之间断了"，panel 本身也可能在另一边。
- Citus 或多主方案：引入新引擎，范围不在此。

## 4. 改动范围和工作包

下面每个工作包可以交给一个实现者独立做。`AGENTS.md` 的归属表里 `internal/core`、`store.go`、`proto/`、`docs/` 归 integrator，所以先做 WP0，其余在它之后并行。

| 包 | 范围 | 主要路径 | 契约和迁移 | 测试 | 估计 |
|---|---|---|---|---|---|
| **WP0 契约（integrator）** | 迁移 0097（`project_valkey_cells`、`project_valkeys.mode/home_region`、storage standby 的 `read` 字段在文档 JSON 内不需要迁移）；`core` 类型；`store.go` 接口；proto 新增 `EnvKV.read_backend`/`read_members`、`EnvQueues.cells`、`EnvStorage`、`DatabaseBackend.region`、`Hello` 能力位 `regional_cells`、`s3_gateway`；API.md、ARCHITECTURE.md 草稿 | `internal/core`、`store.go`、`proto/`、`docs/` | 0097 及 PG 孪生；全部新增字段可选，旧 agent 忽略 | `TestMigrationHistoriesMatch`、跨租户用例骨架 | S |
| **WP1 单元（panel）** | `capabilities` 管理器支持多个单元：创建、重试、拆除、环境用户应用到每个单元、`reconcile`、备份、每单元 `used_memory`；KV 浏览器和 `ValkeyExec` 带单元；模式切换接口 | `internal/panel/capabilities`、`internal/panel/store/sqlite`、`internal/panel/api/capabilities.go` | 0097；`PUT .../valkey/mode`；`GET` 的 `cells` | 每个 store 方法的跨租户测试；`capabilities_test.go` 里单元的生命周期、一个地域失败不影响别的、`single↔regional` 往返；docker 标记的单元起停 | L |
| **WP2 按节点下发（panel+agent）** | `Syncer.entry()` 带节点，指纹含地域；`EnvKV`/`EnvQueues`/`EnvD2` 按节点选单元；agent 的 KV 读端口（`BERTH_KV_READ_URL`）、iptables 口子、`kv|<env>|read` 跟踪器；列表顺序回退 | `internal/panel/config`、`internal/agent/configsrv`、`internal/agent/eastwest/iptables.go` | proto（WP0） | 同环境两个节点收到不同后端；节点换地域时旧连接被关；读端口连本地成员；agent 验证只接受 panel 下发的地域名 | M |
| **WP3 队列和闹钟的地域语义** | `region` 发送参数、`spill`、按单元的配额和统计、消费者在场提示、闹钟固定 home、SDK（JS、Go）的 `region` 选项、管理接口 `?region=` | `internal/queues`、`internal/agent/configsrv/queues.go`、`dispatch.go`、`internal/panel/capabilities/queuemgmt.go`、`sdk/` | proto `EnvQueues.cells` | 用真 Valkey（`BERTH_TEST_VALKEY`）起两个"单元"测发送、领取、`spill`、去重只在单元内、闹钟覆盖在 home | M |
| **WP4a agent 的 S3 网关** | 网桥网关上的写、读两个 TCP 转发端口，按环境配置（`EnvStorage`），iptables 口子，连接上限，配置变更关连接 | `internal/agent/configsrv`、`internal/agent/eastwest/iptables.go` | proto `EnvStorage` | 只对自己网桥监听；别的环境的网桥连不上；转发 SigV4 请求成功 | M |
| **WP4b 只读副本（panel）** | standby 的 `read` 角色；每个 `read` standby 的只读绑定密钥；注入 `BERTH_S3_READ_*` 和内部端点（`Agents.Send` 把 `nodeID` 传给 `prepareRun`）；`PromoteStorage` 后重算；视图和 API | `internal/panel/objectstorage`、`internal/panel/capabilities/agents.go`、`internal/panel/api` | 文档 JSON 版本 2→3（兼容旧版） | 只读密钥写入被拒；读端点随节点地域变；提升后读端点更新；跨租户 | L |
| **WP4c 成员密钥不靠重新部署（可选）** | 主库提升后把新密钥经 agent 配置下发，已绑定应用不再拿到 403 | `internal/panel/objectstorage`、`internal/agent/configsrv` | 复用 `EnvStorage` | 提升后不重新部署，应用请求成功 | M |
| **WP5 首选主库地域** | `switchTarget` 地域优先；MongoDB 成员优先级；`placement` 计划增加 `primary`；界面提示；文档修订 | `internal/panel/deploy/cluster*.go`、`internal/panel/placement`、`internal/panel/databases` | `placement` 响应的新字段（加法） | `TestClusterRegions*` 加用例：两个地域连续部署三次主库不离开首选地域；首选地域没有可用副本时回退；Mongo `rs.reconfig` 的参数（假 agent）；`placement` 的 `primary` | M |
| **WP6a PostgreSQL 读入口加 D2 就近** | PgBouncer `_ro` 库；`POSTGRES_READ_URL` 链接变量；`EnvD2` 按节点选择本地成员；滞后回落 | `internal/panel/databases`、`internal/agent/dbcontrol`、`internal/panel/d2` | 链接变量；`ProxyConfigVersion` 变化触发代理替换（升级说明写明一次重连） | 读入口连副本、写被拒；滞后超阈值回落主库；代理配置哈希 | M |
| **WP6b MySQL 读入口** | ProxySQL 只读用户、读组按地域加权或按节点生成；`MYSQL_READ_URL` | 同上 | 同上 | 同上 | M |
| **WP6c Redis/Valkey 读入口** | forwarder 只读路由；`REDIS_READ_URL` | `internal/agent/netfwd`、`internal/panel/eastwest` | proto 新增 | forwarder 单测；真 Redis 的 docker 测试 | M |
| **WP7 就近后端排序** | east-west 后端带地域，转发器同地域优先、失败再远端 | `internal/panel/eastwest`、`internal/agent/netfwd` | proto `DatabaseBackend.region`（WP0） | 同地域优先；同地域全死回落远端；顺序稳定不导致连接抖动 | S/M |
| **WP8 控制台和 mock** | 项目设置的 Valkey 地域分段、队列页地域筛选、存储 standby 的只读开关、节点页缺标签提示、数据库页主库地域提示 | `web/`（先读 `skills/design-system`，对照同级页面） | 无 | `web/` 的 mock 和现有测试 | M |
| **WP9 PostgreSQL/MySQL 强制提升（最后）** | 运营者确认的提升接口、pending promotion 标记、`OnHello` fence 旧主库并重做副本 | `internal/panel/deploy`、`internal/agent/dbcontrol`、`internal/panel/api` | 新端点 | 旧主库回来不会写入；提升失败保持原状；两个都自称主库时拒绝；docker 测试 | L |
| **WP10 真机测量和运行手册** | 脚本、测量表、运行手册，把 §6 的推算换成实测，并更新本文 | `docs/` | 无 | 一次完整的 Vultr 跑 | S/M |

依赖：WP0 → WP1 → WP2 → WP3；WP0 → WP4a、WP4b、WP6c、WP7；WP5、WP6a、WP6b、WP10 不依赖 WP0（只用现有契约，WP5 的 `placement` 字段是加法，由 integrator 在 WP0 或单独批准）；WP8 在 API 定稿后；WP9 独立，最后。

## 5. 分期

| 期 | 内容 | 为什么先后 |
|---|---|---|
| **0** | WP10 基线测量；WP5 首选主库地域 | 测量不改代码，把本文的推算换成数；WP5 改动最小、修一个确定存在的问题，也是后面灾备成员的前提 |
| **1** | WP0、WP7、WP6a | 契约先落；就近后端排序和 PostgreSQL、D2 的读本地，数据库侧先见效 |
| **2** | WP1、WP2、WP3、WP8（KV 和队列部分） | 项目 Valkey 的地域化，主要的新概念；`regional` 默认关，不影响现有项目 |
| **3** | WP4a、WP4b、WP6b、WP6c、WP8（存储） | 对象存储和其余引擎的读入口 |
| **4** | WP4c、WP9 | 最危险或最可选的两块 |

## 6. 真机测试方案

**拓扑（Vultr，沿用上次的做法）：** 控制节点放在第三个地域（比如 ewr），避免 panel 恰好在被测路径上；nrt 两个工作节点（其中一个是入口）、sgp 两个工作节点（其中一个是入口）。每个节点打地域标签 `nrt`、`sgp`。vc2-2c-4gb 即可（约 $0.027/小时，上次的规格）。需要真实 DNS 才能测入口选择，沿用上次的 nip.io 自定义域名做法；平台基础域加通配符证书只在测对象存储的公网路径时才需要。测完删除所有资源。

**应用：** 一个无状态的测试应用，在 `nrt` 和 `sgp` 各 1 个实例（`deployment_regions: [nrt, sgp]`，2 副本），带一个 HTTP 接口，按参数执行 KV、队列、对象存储、数据库操作并返回耗时；另配一个外部客户端从两个地域各发请求。不依赖镜像仓库以外的第三方镜像（沿用 RustFS 做外部 S3 目标的经验仅用于备份测试，本测试用 Berth 自己的 VaultS3）。

| 编号 | 测什么 | 怎么测 | 对照本文的预测 |
|---|---|---|---|
| M1 | 往返矩阵 | 节点间 `ping`、`tailscale ping`（直连还是 DERP）、放行与拦截 UDP 41641 各一遍 | nrt↔sgp ≈ 70 ms；DERP 时再加一个到 panel 地域的往返 |
| M2 | KV 延迟 | 在每个地域的应用里用 BERTH_KV_URL：新连接 + AUTH + GET，长连接 GET，各 1 万次，p50、p99。配置：`single` 主库在 sgp；`single` + 3 成员 `[sgp,nrt,sgp]`；`regional` | 东京对新加坡单实例：长连接 ≈ 70 ms，新连接 ≈ 210 ms；`regional` 下两边都是本地 |
| M3 | 队列 | 本地域发、本地域收；东京发、新加坡消费；东京消费、Valkey 在新加坡。测发送延迟、端到端投递延迟、一分钟内最大投递条数、跨地域 `Claim` 的耗时分布。再测 `WAITAOF` 在 1 成员和 3 成员（`[sgp,nrt,sgp]`）下的差别 | 东京消费者吞吐受 `pump` 逐个领取限制（≈ 每秒十几次领取）；3 成员且副本在本地域时 WAITAOF 无额外跨地域往返 |
| M4 | 闹钟和延迟消息 | 同一 key 在两个地域各设一次：`single` 下覆盖；`regional` 下闹钟仍在 home，覆盖成立；延迟消息在发送地域的单元里到点 | 覆盖成立；延迟消息只在发送地域投递 |
| M5 | 对象存储 | 在两个地域的应用里 PUT/GET 1 KB 和 10 MB：记录 `s3.` 主机名解析到哪个入口（`dig` 从节点上），首字节、总时长、出口流量走哪条路（`ss`、`tcpdump` 看是不是公网）。再测 standby 在 nrt：GET 本地副本的延迟、读到刚写入对象的 404 窗口 | 解析随通配符 DNS 轮转，可能是第三个入口；东京 GET ≈ 3 个往返 |
| M6 | 数据库读写 | PostgreSQL 主库在 sgp，成员 `[sgp,nrt]`：东京应用用 `pgbench -S`（只读）和写事务（单语句、10 语句）测每事务延迟；复制滞后用 `pg_stat_replication` 和 `GET .../members` 的 `lag`，在稳定写入下记录 p50、p99 | 东京读写都 ≈ 70 ms × 语句数；滞后约一个往返加应用时间 |
| M7 | **主库漂移** | 对上面的 PostgreSQL 连续做三次无变化的部署，每次后读 `GET .../members` 和 `pg_is_in_recovery()` | 主库在 m0、m1 之间反转（结论 2）。WP5 之后应固定在首选地域 |
| M8 | 其他引擎 | MongoDB 3 成员 `[sgp,nrt,sgp]` 上用 `readPreference=nearest` 从东京读，看实际连接的成员和延迟；Redis 3 成员；D2 2 成员读延迟 | 【待验证】Mongo 就近读是否生效；D2 读仍然去主库（`EnvD2`） |
| M9 | **故障：新加坡节点断电** | 分别在下列配置下直接关掉主库所在节点，记录应用可见错误、恢复耗时：单成员 Valkey；3 成员 Valkey；对象存储带 nrt standby；Redis 3 成员；D2 2 成员；PostgreSQL 2 成员；MySQL 2 成员；MongoDB 3 成员 | 单成员 Valkey 不恢复；Redis/Valkey 和 libSQL 在约 2 分钟加提升时间后恢复；S3 提升后应用 403 直到重新部署；PostgreSQL 和 MySQL 主库不恢复；Mongo 选举 |
| M10 | **故障：地域之间断网** | 在 nrt 与 sgp 节点上互相丢弃 WireGuard 包（保持各自公网可达，panel 仍能和两边通） | 复制停，东京应用访问新加坡单元报错；Redis 自动提升要满足"副本也失联主库"才触发，要观察是否出现双主（本文预期不会，`min-replicas-to-write` 兜住） |

通过标准：每一项把实测写进本文的表（替换"≈"），与预测不符的写成新的发现；M7 和 M9 的预测如果不成立，对应的"问题"条目要修正或删除。

## 7. 默认决定

| 问题 | 决定 | 理由 |
|---|---|---|
| 是否改默认行为 | 不改，`single` 是默认；`regional`、`read`、`spill` 都要显式打开 | 现有项目升级后零变化；回滚安全 |
| 单元之间是否复制 | 不复制 | 复制就是方案 B/C，失去独立性和简单的语义 |
| 闹钟地域化 | 不，永远在 home | 按 key 覆盖需要单一存储 |
| 队列 `spill` 默认 | 关 | 合规；打开是明确的取舍 |
| 就近选择依据 | 地域标签加列表顺序，不测延迟 | 与地理路由一致，可预测；测量留给第 0 期的数据，将来可加 |
| 对象存储每地域独立桶 | 不做 | 对象需要全局可见；需要时可单独 attach 一个服务 |
| S3 的内部传输 | agent 本地网关，公网端点保留 | 去掉公网绕行、TLS 和 DNS 依赖；预签名 URL 仍用公网 |
| `deployment_regions` 的第一项就是首选主库地域 | 是，不加字段 | 列表本来有序，且"平手取靠前"的语义一致 |
| PostgreSQL/MySQL 自动提升 | 不做，最后一期做运营者确认的提升 | 没有仲裁者时跨地域会脑裂 |
| 预览 | 只用 home 单元 | 避免单元数乘上预览 |
| 单元上限 | 每项目 4 个地域 | 隐藏服务不计租户配额，需要一个硬上限 |

## 8. 未能验证的

- **所有延迟数字**（70 ms、3 个往返、每秒十几次领取）都是推算，没有在跨地域真机上测过。
- **对象存储公网路径**：根据 `hostdns.Wanted` 跳过存储端点、`bindings.go` 注入公网 `https://` 端点推出，没有解析和抓包验证；如果运维给存储端点配了单独的就近 DNS，情况会更好。
- **跨地域 standby 的故障提升**（`PromoteStorage`）有单元测试，没有跨地域真机测试。
- **MongoDB `readPreference=nearest`** 能否选到本地成员没有验证。
- **主库漂移（结论 2）**：从 `switchTarget` 和 `TestClusterRollingSwitchover`（新主库是 1 号）推出，用的是假 agent，没有在真机上看到。
- **本机测试环境**：这台机器没有 Docker，`docker` 标记的测试没有跑；`internal/panel/capabilities` 里的 `TestValkeyStartScriptProbeUser` 在本机失败，是已知的 macOS 问题（脚本里密码哈希为空），与本文无关。`scheduler`、`placement`、`eastwest` 和 `deploy` 的地域、集群、故障转移相关测试在本机通过。
- **agent 是否可以知道自己的地域**：本方案不需要，由 panel 按节点选后端；如果将来要 agent 自己选（比如不依赖 panel 的故障回退），需要把节点地域下发给 agent，现在没有这条通道。

## Contract changes requested

给 integrator（`AGENTS.md` 归属表）：

- `internal/core`：`ProjectValkeyCell`、`ValkeyMode`；`Service` 不需要新字段。
- `internal/panel/store/store.go`：`OrgStore` 的单元 CRUD（`ProjectValkeyCells`、`UpsertProjectValkeyCell`、`SetProjectValkeyCellStatus`、`DeleteProjectValkeyCell`）、`SetProjectValkeyMode`；迁移 0097 加 PostgreSQL 孪生。
- `proto/agent/v1/agent.proto`（都是加法）：`EnvKV.read_backend`、`EnvKV.read_members`；`EnvQueues.cells`（地域、后端、成员、探测）和 `EnvQueues.spill`；`EnvStorage`（`write_backend`、`read_backend`）；`DatabaseBackend.region`；`Hello.regional_cells`、`Hello.s3_gateway`。
- `docs/`：API.md（`valkey/mode`、`cells`、`?region=`、`region` 发送参数、storage standby 的 `read`、`placement.primary`、`*_READ_URL`）、ARCHITECTURE.md（§20、§22、"Project object storage"、§16b）、PLATFORM-SERVICES.md（KV、队列的地域语义和限额）、GEO-ROUTING.md（存储端点不在就近 DNS 内）。
- `AGENTS.md` 归属表没有列出 `internal/panel/capabilities`、`internal/panel/objectstorage`、`internal/panel/config`、`internal/queues`，需要 integrator 指定归属后才能分包。

## 实现记录（WP0/WP1）

与上文不同或补充的地方：

- **迁移是 0098**（0097 已被 TOTP 占用），SQLite 和 PostgreSQL 各一份。`project_valkeys` 加 `mode`（`single`/`regional`，默认 `single`）、`home_region`、`regions`（有序 JSON 列表，含 home：要保存列表顺序，它是没有本地域单元时的回退顺序）。`project_valkey_cells` 只存**非 home** 单元（主键 `(project_id, region)`）；home 单元仍是 `project_valkeys` 那一行。旧二进制忽略新列和新表。
- `ProjectValkeyCell` 放在 `internal/panel/store`（和 `ProjectValkey` 一起，`core` 不能依赖 `store`）；`core` 里是 `ValkeyMode`、`MaxValkeyCells`、`NormalizeValkeyRegions` 和选单元的规则 `ValkeyCellRegion`（WP2 直接用）。store 方法：`SetProjectValkeyMode`、`ProjectValkeyCells`、`ProjectValkeyCell`、`UpsertProjectValkeyCell`、`SetProjectValkeyCellStatus`（带 CAS）、`SetProjectValkeyCellUsage`、`DeleteProjectValkeyCell`；`DeleteProjectValkey` 一并删单元。
- proto 都是加法，编号 200 到 219：`Hello.regional_cells = 200`；`DatabaseBackend.region = 200`；`EnvKV.cell_region = 200`、`read_backend = 201`、`read_members = 202`；`EnvQueues.cell_region = 200`、`cells = 201`（新消息 `QueueCell`）、`spill = 202`。没有加对象存储的字段（`EnvStorage`、`s3_gateway`）。WP7 已有的 `near_backends` 是"同地域后端子集"的另一种表达，没有重复。
- `GET` 的 `cells` 里内存字段叫 `used_bytes`（和现有 `valkey.used_bytes` 一致），不是 `used_memory`。
- `SetMode` 要求 home 单元 `ready`；`members_per_cell` 只作用于这次新建的单元；regional 下 `PUT .../valkey/regions` 返回 409（单元的地域由模式管理）；去掉地域也要 `confirm`。
- 单个 Valkey（`single`）创建时仍不带 `deployment_regions`：本方案对它的解法是显式的 `valkey/regions` 接口和单元，没有规定从应用所在地域推断，所以没有改。新建的单元一律带。
- 新增 panel 参数 `--kv-max-regions`（默认 4；1 关闭 regional）。

## 实现记录（WP2/WP3）

与上文不同或补充的地方：

- **按节点下发只有一处。** `config.Syncer.entry(ctx, org, env, node)` 接收 `config.Node{ID, Region, RegionalCells}`，D2 原有的 `forNode` 钩子并进了同一个 `entry`（`EnvD2On` 照旧，指纹里的 `d2node` 标记不变）。KV 和队列通过 `config.NodeKVSource`/`NodeQueuesSource`（`capabilities.Manager.EnvKVOn`/`EnvQueuesOn`）按节点取；`Hello.regional_cells` 为假的节点仍走 `EnvKV`/`EnvQueues`，拿 home 单元，且没有任何新字段。指纹含节点地域和每节点 KV 条目的哈希。节点改地域标签后下一次同步（Syncer 一分钟的全量对账）才推，没有立刻触发。
- **proto 新增（260 到 279 段，都是加法）：** `RunContainer.kv_read_gateway = 260`（`BERTH_KV_READ_URL` 的占位主机由 agent 改成网关地址）、`ConfigStatus.kv_read_port = 260`。WP0 留的 `EnvQueues.spill = 202` **没有用**：`spill` 是**发送方的选项**（请求里的 `spill: true`，不设项目级默认），所以不需要在 panel 存一个开关、不需要迁移；该字段保留不动，panel 不填，agent 不读。理由：消息能不能离开地域是发送方的数据决定，逐次明确比一个项目开关更不容易误用；代价是要靠 SDK 或请求显式带。
- **读端点没有 ROLE 探测。** `read_backend`/`read_members` 由 panel 排好序（本节点、本地域、项目地域顺序，同级按地址排，所以主库切换不会让顺序抖动）；agent 对新连接依次拨，3 秒超时，连不上的成员 5 秒内跳过；不跟随主库，也不看角色，所以最近的成员恰好是主库时写会成功（只读靠副本自己拒绝写，文档已写明）。成员集合变了才断开已有的读连接，仅顺序变化不断。单成员的单元读端点就是它自己（变量总是注入，只要节点的 agent 报了 `regional_cells`）。agent 在读端口关闭（`--kv-read-port off`）时把 `BERTH_KV_READ_URL` 从容器环境里删掉，应用回退 `BERTH_KV_URL`。
- **每个队列单元有自己的 master tracker**（`q|<env>|<region>`），本节点的单元沿用 `q|<env>`。一个节点对所有单元都保持 ROLE 探测连接（最多 4 个单元）。
- **`ack` 的 `lease_id` 带地域：** 从非本节点单元拉取的消息，`lease_id` 返回 `<region>@<lease>`，`ack` 据此回到那个单元，不需要新的字段；本节点单元的 `lease_id` 不变。
- **spill 的触发：** 本节点单元对这次发送的答复不是 `quota_exceeded` 也不是 `queue_full`（连不上、`durability_unknown`），且没写 `region`，且至少有两个单元。应答里加 `region` 和 `spilled_from`；没有写进消息头（队列没有消息头这个概念）。
- **管理接口：** 队列的 `GET`/`POST messages`/`deliveries`/`dlq`/`replay`/`purge` 都带 `?region=`，用 `valkeyIn(ctx, sc, region)`；队列视图加 `region`、`cells`（每个单元的统计、有无消费者）、`warnings`。"有无消费者"按"消费者实例所在节点用哪个单元"算（`routeFor`），所以没有单元的地域的消费者算在回退单元上。`DeleteQueue` 清掉每个单元里的数据。闹钟接口不带 region。
- **没做：** 能力页对不报 `regional_cells` 的旧节点的警告。（"生产者发送时选最近的、有消费者的单元"和节点改地域的即时推送已在后续实现，见下一节。）
- **测试里的 Valkey：** `BERTH_TEST_VALKEY` 是一个单元，`BERTH_TEST_VALKEY_B` 是第二个；需要两个单元的测试在后者没设时跳过。

## 实现记录（队列就近消费者、改地域即时推送）

WP3 记录里"没做"的两项。与上文不同或补充的地方：

- **按队列开关 `route_to_consumers`（默认关）：** 迁移 0099（`queues.route_to_consumers`，PG 孪生同名），队列定义 API 和控制台的队列表单（只在项目是 regional 时显示，或这个队列已经开着）都有。它让数据离开地域，所以不是项目级默认，也不是发送方的选项（和 `spill` 相反：`spill` 是发送方对"连不上"的许可，这个是队列所有者对"这个队列的消费者在哪里"的声明）。berth.json 的队列声明没加这个字段。
- **规则（agent，`qEntry.sendCell`）：** 没写 `region` 的发送，本节点单元在 `consumer_regions` 里就留下；否则取 `EnvQueues.cells`（项目地域顺序）里第一个在 `consumer_regions` 里的单元；没有任何单元有消费者就留在本节点单元（今天的行为）。写了 `region` 的发送不经过这里。`spill` 仍对选出的单元生效，`spilled_from` 是选出的单元。"最近"按项目地域顺序，不按节点到单元的距离（和没有本地域单元的节点的回退顺序一致）。闹钟队列、只有一个单元的预览、单个 Valkey 不路由。
- **proto 新增（440 到 459 段，加法）：** `QueueDef.route_to_consumers = 440`、`QueueDef.consumer_regions = 441`（`cells` 顺序里有消费者的地域）。旧 agent 忽略，旧 panel 不填，两者都等于今天的行为。
- **"有消费者"（panel，`routeToConsumers`）：** push 队列沿用队列视图的算法（`serviceCells`：消费者服务的健康实例，按实例所在节点用哪个单元，所以没有单元的地域的实例算在回退单元上）；pull 队列没有服务可查，改为"最近 5 分钟有客户端从这个单元拉过"：agent 在每次 pull 之后给该单元写一个 `<队列前缀>pulled` 键（`SET … PX 300000`，每个队列每个单元最多每 30 秒写一次，非持久等待，写失败只记日志，只有至少两个单元时才写），panel 在构造 entry 时对每个单元 `EXISTS`。单元读不到时沿用上次的答案（`Manager.pullSeen`），避免一次抖动让消息跨地域。每个节点的 entry 构造都会读一次（只有开着路由的 pull 队列、至少两个单元的项目才读），一分钟的全量对账因此每分钟读一次每个单元。队列视图的 `cells[].has_consumer` 对 pull 队列仍是 `null`。
- **时效：** 列表随 entry 指纹下发，所以队列定义的改动、节点改地域马上推；消费者实例的启停和 pull 消费者的出现或消失，要等下一次 push 或一分钟对账（pull 消费者消失还要再等最长 5 分钟的窗口）。发送在这之间可能用上一次的答案。
- **改地域即时推送：** `PATCH /nodes/{node}` 的 `region` 变了就调 `Syncer.NodeRelabeled`（`api.Deps.ConfigPush`，`cmd/berth-panel` 接线）：先同步这个节点，再依次同步其他已连接节点，指纹没变的节点不发任何消息。没有只挑"顺序变了的节点"：判断它需要知道每个节点的单元、读成员和消费者随标签怎么变，而这正是 entry 构造做的事，直接用指纹比再写一遍判断更不容易漏。同一个标签再保存不触发。
- **测试：** agent 的 `TestSendCellRouting`（五种情形加不路由的几种）、`TestRoutedSendLandsInTheCellWithConsumers`（两个真 Valkey：留在本单元、去最近的、没有任何单元有、关着、显式 `region` 不改道、批量）、`TestPullMarksTheCellItPulledFrom`；panel 的 `TestEnvQueuesOnListsTheCellsWithConsumers`、`TestConsumerRoutingIsPerOrganization`（跨租户）；store 的 `TestQueueRouteToConsumers`；`TestNodeRelabeledPushesRightAway`（假 agent，只有受影响的节点收到）和 API 的 `TestNodeRegionChangePushesConfig`。
- **没验证的：** 真机上跨地域的发送延迟与 pull 标记的实际刷新，只在两个本机 Valkey 上测过。

## 实现记录（WP9）

与上文不同或补充的地方：

- **接口**：`POST /orgs/{org}/services/{service}/database/promote {member, confirm, accept_data_loss}`（所有者）和只读的 `GET .../database/promotion`（评估：能否提升、被什么拒绝、每个副本会丢多少、每个副本对应的确认短语）。提案里的 `.../promote` 路径改为 `.../database/promote`，和 `members` 区分。API.md "Forced promotion"。
- **拒绝条件**：主库节点离线、没有连接的 agent、失联超过 `--offline-grace`（关闭节点故障转移时用 2 分钟）；所有已连接的成员都回应，没有任何成员自称主库（有则先处理），没有任何副本还在从主库复制（说明主库活着，只是 panel 联系不上）；没有部署占着该服务的槽（沿用 Redis/libSQL 故障转移的 `claimRecovery`）；所选成员是回应了的副本（不是 `syncing`），并且是可达副本里最新的，否则要 `accept_data_loss` 加上带实测丢失量的确认短语（`promote <slug> member <n> and lose <N> bytes|transactions`）。PostgreSQL 比较已收到的 WAL（重放位置加滞后字节），MySQL 把 GTID 集合当集合比较（两个互相有对方没有的事务时各自落后对方）。
- **流程**：`PromotionPending` 先落库；可达节点上的 PgBouncer/ProxySQL 尽力暂停（主库已丢，暂停保护不了什么，暂停失败只警告）；`promote`（MySQL 不带位置，agent 先等副本把已收到的 relay log 应用完，因为 `RESET REPLICA ALL` 会丢掉它们）；再读一次状态确认是就绪主库；一个事务里记录新主库，并把旧主库、比所选成员更新的成员、没能询问的成员标成 `syncing`（重新复制）；`mark_promoted` 写入容器自己的 start token（MySQL 沿用现有标记，PostgreSQL 新增 PGDATA 里的 `berth-promoted`，成员脚本只认同一容器），重启时按主库启动而不是重建；代理指向新主库（PgBouncer 的主库文件，ProxySQL 跟 `read_only`）并恢复；其余副本 `follow`。
- **失败**：promote 失败且成员仍是副本 → 撤回标记、恢复代理，状态不变；结果读不出来 → 保留标记和暂停的代理，错误里说明，重试会按成员自己的回答继续，不会提升两次，期间只能选这个成员；记录失败同样保留标记。
- **旧主库回来**：`OnHello` 里 `fencePromotedPrimaries`（和 `fenceRedisPrimaries`、`fenceLibSQLPrimaries` 并列）：记录里是副本或 `syncing`、却仍自称主库的成员被 fence（PostgreSQL 拒绝并终止客户端连接，MySQL 持久化 `super_read_only`），所在节点的 PgBouncer 指向记录的主库，并排一个部署把新主库复制给它（带事件）。任何记录为副本却自称主库的成员都一样处理（不限于刚回来的节点）：以记录为准，另一个拒绝写入；提升已执行但没记录（panel 恰好停了）的，先记录。旧主库不会以主库身份重新加入，它在失联期间写入的数据被丢弃。
- **没有新增 proto 字段**。新增 agent 操作：PostgreSQL `mark_promoted`；MySQL `promote` 无位置时先等 relay log 应用完。旧 agent 没有 `mark_promoted` 时只记警告，容器被 Docker 重启会拒绝以副本身份启动，直到下次部署整理角色。
- **部署的配套改动**：`syncing` 且所在节点未连接的 PostgreSQL/MySQL 成员（旧主库等它的节点回来）在部署里被跳过，不算可切换的副本，它的节点上的代理不暂停；`setPrimary` 的内存状态只降级旧主库（和存储一致），不再把 `syncing` 改成副本。
- **没验证的**：真机上的 MySQL `WAIT_FOR_EXECUTED_GTID_SET` 排空、PostgreSQL 重启后按 marker 起为主库、旧主库回来后被 fence 的 PgBouncer 和客户端表现，都只有单元测试和假 agent 覆盖，见最终报告的真机清单。

## 实现记录（WP4b/WP4c）

WP4a 的网关在这之前已经有了（`docs/proposals/multi-node-object-storage.md` 的 WP5a/WP5b：`Hello.s3_gateway`、`EnvStorage`、`BERTH_S3_INTERNAL_ENDPOINT`、端口 7305），所以这里只做读端口、只读密钥和密钥翻译。与上文不同或补充的地方：

- **网关要重新签名，不能只转发。** 上文设想"应用拿一组读密钥，网关转发到本地域副本"，但 VaultS3 不能导入密钥，每个成员对同一个绑定持有**不同**的密钥，应用只有一把。所以（读端口的任何一次转发、提升后的任何一次写入）网关必须改写：它用 panel 下发的秘密校验应用签的 SigV4，再用目标成员的密钥对同一个请求重新签名，只换 `Authorization` 头（Host、日期、已签名头、载荷哈希都不变）。校验不通过的请求原样转发，由成员拒绝，所以同一环境里知道密钥 ID 却没有秘密的服务借不到别人的密钥（这是不能省略校验的原因）。这是对"网关不碰字节"的唯一例外，只在路由里有密钥或读端口时才解析 HTTP 请求（`s3stream.go`）；任何解析上的疑问都退回原样转发。已用 minio-go 的签名器逐字节对照（`TestS3RewriterMatchesMinioSigner`）。
- **读密钥的数据模型。** `standbyRecord.Read`（所有者的选择，`PUT .../standbys` 的 `read_nodes`；省略则不改角色）；`bindingRecord.ReadKey`（主库上的只读密钥，第一个读副本出现时给每个活跃绑定发一把，**绑定存在期间一直保留**，关掉读角色也不撤销，免得已经带着 `BERTH_S3_READ_*` 的应用突然 403，之后读都落到主库）、`ReadMembers[<standby>]`（读副本上的）、`ReadOK`（用过才算数：列桶必须成功、删除一个不存在的键必须被拒）。IAM 用户和策略名是绑定的加 `-ro`，策略只有 GetObject 和 ListBucket。读副本的视图字段是 `read`、`read_status`（`pending`/`ready`/`failed`）、`read_error`（固定文字）。
- **文档版本不动（仍是 2，集群 3）。** 提案写的 "2→3" 已被集群占用（`save` 为了让回滚的旧版本能读没有集群的项目，故意保持 2），新字段全是可选的加法，所以不再升版本：回滚后的旧 panel 读得了，下次写入会丢掉这些字段，成员上多出来的只读密钥无害。
- **应用变量。** `BERTH_S3_READ_ENDPOINT`、`BERTH_S3_READ_ACCESS_KEY_ID`、`BERTH_S3_READ_SECRET_ACCESS_KEY` 只在绑定有**已验证**的读密钥时注入，并进入 `Redact`。端点在有网关且带读端口的节点上是常量 `http://s3.berth.invalid:7306`（`withInternalEndpoint`），其余节点是公网地址（指向主库）。**没有按节点地域填变量**：`prepareRun` 里的节点只决定网关有没有，"就近"由 agent 按自己的节点和 panel 下发的地域排序做，所以同一份变量在每个节点上都对。顺序是"本节点的读副本 → 本地域的读副本 → 其他读副本 → 主库"，每一层内按健康和延迟（`orderS3Tiers`，`readTier`）。
- **新的 Hello 位 `s3_keys = 400`。** 没有它的网关会把写入转到读副本，所以 panel 不给这样的节点下发读副本、密钥和读端口（`config.Syncer.S3Keys`）。其余 proto 都是加法，编号在 400 到 419：`EnvStorage.read_port = 400`、`EnvStorage.bindings = 401`、`EnvStorageMember.service_id = 400`、`EnvStorageMember.read_only = 401`；新消息 `EnvStorageBinding`、`EnvStorageKey`。
- **WP4c。** 提升后 `bindingRecord.Former` 记下旧主库，它的应用密钥（`Members[旧主库]`）和只读密钥照旧下发给网关，网关把旧密钥签的请求改签成新主库的密钥，所以走内部端点的应用在提升后没有 403 窗口，也不需要重新部署。**没变的：** 提升仍然给绑定的应用排一个配置重新部署（`queueRestart`），因为 panel 不知道应用用的是内部端点还是公网端点；它现在只对后者是必需的。还需要重新部署的：用公网 `BERTH_S3_ENDPOINT` 或网关外直接凭据的应用、预签名 URL、`aws-chunked` 流式上传（每个分块的签名都用密钥，不能只换头）、在读副本出现之前部署的应用（没有 `BERTH_S3_READ_*`）。旧主库的密钥在它作为备节点存在期间保留，备节点被移除时一并丢弃。
- **没做 / 未验证。** 真机上 VaultS3 对只读策略下"删除一个不存在的键"是否一定回 403（验证依赖它）；各 SDK（AWS SDK v3、boto3、Go v2）走普通 HTTP 时的载荷签名形态（哪些走 `aws-chunked`）；读副本的 1 秒滞后和 404 回源主库的建议只写进了文档，网关不重试；跨地域真机延迟。`aws-chunked` 的逐块重新签名没有做。
