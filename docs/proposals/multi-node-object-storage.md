# 方案：多节点对象存储（自动负载均衡，兼作 CDN）

> 状态：方案；已实现 WP0、WP1、WP2a、WP2b、WP2c、WP3、WP4、WP5a、WP5b、WP6 路径 1 及其控制台向导（WP9 的迁移部分）、WP7a、WP7b（集群成员生命周期、API、east-west 额外端口、路由并池见 §2.3.2 与 §7 末尾；网关见 §3.2；迁移见 §7 末尾的“WP6 实现状态”）。G0 的 G0.1/G0.2/G0.6 已在真机通过（见 §2.3.1），G0.8 待在实现上复测；WP6 路径 2、WP8、WP9 的其余部分、WP11、WP12 未实现。事实截至 2026-11-24。
> 本文取代 `t3/proposal-regional-services` 分支里 `regional-platform-services.md` §2.4 的"一个主加只读副本"方案：产品负责人要的是"部署多个节点时，对象存储自动在节点间负载均衡，真正当多节点对象存储用，甚至当 CDN 用"，只读副本做不到（写入和强一致读永远只有一个节点）。那份方案里与对象存储无关的部分（KV、队列、数据库）不受影响。
> 【待验证】表示只从代码和上游文档推出、没有在真机上跑过。**引擎的集群行为全部来自 VaultS3 上游文档和源码（5.0.16），Berth 现在钉的就是 5.0.16（WP1 已完成，见 §1.5），但本文没有在任何一台机器上起过 VaultS3 集群。** 所以方案的第一步是一道验证门（G0，§2.3），过不了就换方案。
> 本文所有延迟、吞吐数字要么引自上游，要么是公网典型值，不是 Berth 的实测。

## 结论先行

**今天：** 引擎是 **VaultS3**（Go 单二进制 S3 服务，AGPL，镜像钉在作者自己构建的修了 CORS 的分支，`internal/panel/objectstorage/types.go:18`），不是 RustFS（RustFS 只在真机测试里当过备份目标）。每个项目一个托管源：一个隐藏服务、一个副本、两个命名卷（`/data`、`/metadata`）、钉死在一个节点上（`manager.go:404`）。最多两个 standby，由主库单向推送，只在主库节点离线超过宽限期时顶上（`standby.go:22`、`deploy/failover.go:241`）。应用、公网和 CDN 域名都只到主库一个实例。所以**今天不可能负载均衡**：任一时刻只有一个节点在服务，standby 不接请求，而且每个成员的访问密钥不一样（`types.go` 的 `bindingRecord.Members`），请求就算被分到别的成员也会 403。

**推荐设计（三层，各自独立可交付）：**

- **引擎层：VaultS3 原生 Raft 集群，3 或 5 个成员，每个成员是一个钉在自己节点上的隐藏服务。** 元数据（桶、IAM、策略、对象索引）经 Raft 复制，对象数据按一致性哈希放 `replica_count` 份。任何成员都能接任何请求，自己没有数据就转给持有者。**这是唯一同时满足"任意节点都能服务"和"同一个访问密钥在所有节点有效"的路线**（后者靠 Raft 复制 IAM，上游文档称控制组里有"buckets, IAM, policies"，【待验证】）。2 个节点不能组集群，继续用今天的"主加 standby"。
- **均衡层：** 应用走 agent 在环境网桥网关上的**本地 S3 网关**（和 KV 的代理同一机制），按健康加探测延迟选最近的成员；公网 `https://s3.<org>.<base>` 由入口的 Traefik 在所有成员间轮询（路由渲染把集群所有成员并入同一个后端池）。预签名 URL 在任何成员上都有效，因为密钥是集群级的。
- **CDN 层：** 公开桶的域名从"panel 的匿名代理"改成"入口边缘缓存的存储主机"：每个入口节点都是一个缓存节点，回源到最近的成员。需要新增：路径前缀改写、存储主机的默认 `Cache-Control`、Range 从完整缓存对象切片、不缓存 404、桶设置变化触发清理。就近入口要靠 DNS 服务商的地理解析，Berth 不自己做 GeoDNS（`docs/GEO-ROUTING.md`）。
- **不自动入群。** 新节点加入平台不会自动变成 Raft 投票成员（成员变更要数据搬运和法定人数安全）；控制台提示并一键扩容。"自动"体现在流量分发和故障摘除上。
- **集群默认限定在一个地域组内。** 跨地域的 Raft 每次写都要付一个到多数派的往返，需要显式选择（"拉伸集群"）并在真机上测出代价；跨地域读靠边缘缓存。

**最大风险：** 上游自己把多节点集群标为 **Beta**（"Still operationally newer, not yet stress/scale/multi-region hardened"），而且 5.0.13 到 5.0.16（2026-11-09 到 11-10，两天内四个版本）的修复几乎全是集群的数据正确性问题（过期读、副本丢失、重启后读到旧对象）。所以集群模式必须是**显式开启的 beta**，默认不变；保留外部 S3 目标备份作为独立保险；G0 验证门加混沌测试（§8）通过才往下做。如果 G0 不过，退路是 §2.2 的方案 C（换成 Garage）或只做 CDN 层。

**CDN 层不依赖引擎集群**，单节点存储也能用，风险最低、收益最直接，建议和引擎层并行、先交付（§9 第 1 期）。

## 1. 现状

### 1.1 引擎和部署

| 项 | 事实 | 位置 |
|---|---|---|
| 引擎 | VaultS3，镜像 `ghcr.io/kodiqa-solutions/vaults3@sha256:e4ff8de8…`（上游 5.0.16，WP1 之后；此前是 `ghcr.io/virgoone/vaults3@sha256:a6316b9b…`，作者自己构建的修了浏览器 CORS 的分支，上游 PR Kodiqa-Solutions/VaultS3#64 已合并进 5.0.8） | `objectstorage/types.go`、`docs/ARCHITECTURE.md` "Project object storage" |
| 服务形状 | 隐藏的 `PlatformStorage` 服务：端口 9000（S3 和管理 API 同口），1 副本，`Stateful`、`recreate`，500m CPU / 512 MB，卷 `data`→`/data`、`metadata`→`/metadata`，健康检查 `/ready`，停止宽限 35 秒。计入租户配额 | `objectstorage/manager.go:404` |
| 节点 | 卷是节点本地的，服务钉在第一次创建卷的节点上（`volume_nodes`）；节点被删除时部署失败，不会在别处起空卷 | `docs/ARCHITECTURE.md` "Volumes are node-local"、`deploy/run.go:971` |
| 项目归属 | 每个项目一个源，生产环境里；预览环境只拿到独立的桶和桶级密钥，不克隆源 | `manager.go:351`、ARCHITECTURE "Project object storage" |
| 启动 | standby 机制引入的固定脚本 `sh -c`：从环境变量生成 `/tmp/berth-vaults3.yaml` 再 `exec vaults3`；只有主库拿到 `BERTH_S3_PEER_<n>_*` | `objectstorage/standby.go:31`、`:46` |
| 管理员密钥 | 每个成员一个，VaultS3 的 `VAULTS3_ACCESS_KEY/SECRET_KEY`，封存在文档里，`PrepareRun` 只注入对应的成员服务 | `bindings.go:232` |
| 应用密钥 | IAM 用户加策略（精确到桶和对象 ARN）加 `userPoliciesOnly` 的密钥。VaultS3 自己生成密钥，不能导入指定值，所以每个 standby 对同一个绑定有一把不同的密钥 | `client.go:449`、`types.go` `bindingRecord.Members` |
| 应用拿到的变量 | `BERTH_S3_ENDPOINT=https://s3.<org>.<base>`（公网）、`BERTH_S3_REGION=us-east-1`、桶、密钥、`BERTH_S3_FORCE_PATH_STYLE=true` | `bindings.go:274` |
| 域名 | 每个源一个 `s3.<org>.<base>`（`StorageEndpoint`），加用户自定义的 S3 域名（`StorageCustom`）；公开桶的自定义域名带 `StorageBucket` | `manager.go:122`、`endpoints.go`、`core/types.go:777` |

### 1.2 流量怎么走

| 路径 | 今天 | 位置 |
|---|---|---|
| 应用 → S3 | 公网 `https://s3.<org>.<base>`：通配符 DNS 随机落到某个入口，入口经网格到存储节点。**没有节点本地端点**，agent 里没有任何 S3 代码 | `bindings.go:274`；`hostdns.go:458` 明确跳过 `StorageEndpoint` |
| 公网 S3 | 入口 Traefik 直接到存储服务的后端池。**不经过边缘代理**，所以没有缓存、WAF、地理路由、受保护页（这些都对存储域名跳过） | `routing/render.go:506`、`gate/edge.go:35`、`georouting/manager.go:462` |
| 公开桶域名 | 路由到 **panel 的匿名流式代理**（只放 GET/HEAD/OPTIONS，只允许 `response-*` 查询参数），所以每个公开下载都穿过 panel 所在的机器；文档自己写明"提供公共源站，不是边缘缓存" | `routing/render.go:619`、`storageproxy/proxy.go` |
| 边缘缓存 | 只对普通应用主机生效；`Purge` 明确跳过存储域名 | `edgecache/manager.go:184` |

### 1.3 高可用今天怎么做

- **standby（最多 2 个）：** 每个是另一个隐藏服务，主库用 VaultS3 原生 push 复制到它（约晚 1 秒）。VaultS3 不复制桶设置、IAM 用户和密钥，panel 的 `reconcileStandbys` 在每个 standby 上重建桶、CORS、公开策略，并给每个绑定发一把成员专属密钥（`standby.go:347`）。
- **故障转移：** 主库节点离线超过宽限期（默认 2 分钟）后，`PromoteStorage` 在一个事务里把文档的主库、管理员密钥、绑定密钥换成 standby 的，端点域名跟着搬，然后重新部署。**已绑定的应用拿到 403，直到重新部署**（ARCHITECTURE "Standbys"）。原主库回来变成 `recovering` standby，补回它独有的写入。
- **节点副本和 S3 目标副本：** 每桶异步全量扫描复制，不是 HA，应用不读它们（`replicas.go`）。
- **所有读写永远只到主库：** `localClient` 和所有路由只认主库（`client.go:29`）。

### 1.4 为什么今天不能负载均衡

1. **只有一个在服务的实例。** 路由池里就一个后端；standby 没有域名，也不在池里（ARCHITECTURE "Standbys" 写明 "not public"）。
2. **密钥是成员专属的。** 应用用主库的密钥签名；请求若被分到 standby，密钥不存在，403。预签名 URL 同理。要负载均衡，同一把密钥必须在所有节点有效。
3. **standby 是单向推送。** 写只能去主库；standby 读的是约 1 秒前的数据，读后写会 404。
4. **卷是节点本地、服务钉死。** 一个服务的所有实例都在一个节点上；想要 N 个节点就得 N 个服务，现有模型里"成员槽位"（`db_members`）只给数据库类型。
5. **应用没有就近入口。** 见 §1.2，应用走公网和随机入口；没有 agent 本地端点。
6. **容量不能横向扩。** 每个节点各存一份全量（standby）或只有一份（单源），加节点不加容量。
7. **公开下载穿过 panel。** 单点，没有缓存，没有地理就近。

### 1.5 引擎版本事实

- **已钉 5.0.16（WP1，2026-11-24 核对）。** 上游最新发布仍是 5.0.16（2026-11-10，tag `v5.0.16`，提交 `7c170967b09629712bcab0bce17ec2576baa5ead`）。`Image` = `ghcr.io/kodiqa-solutions/vaults3@sha256:e4ff8de82a8af230d69dbaf7b15d2dce610a7e7690ffb302dba49976c3a6148c`，这是多平台 index 的 digest（linux/amd64 `sha256:44e6efcd…`、linux/arm64 `sha256:1655afde…`，各带一份 attestation），与 Docker Hub `eniz1806/vaults3:5.0.16` 是同一个 index；镜像标签 `org.opencontainers.image.version=5.0.16`、`revision=7c170967…`。旧的钉（`ghcr.io/virgoone/vaults3@sha256:a6316b9b…`，修订 `e71fab51`）是上游 v5.0.7 加 4 个提交（即 5.0.8 里的 CORS 修复），所以不是"5.0.8"，也不是"更旧的未知版本"。
- **5.0.8 → 5.0.16 对 Berth 的影响（读 CHANGELOG 和 UPGRADING 的结论）：** 管理 API（`/api/v1/auth/login`、`/iam/*`、`/keys`、`/buckets/*/cors`）和启动配置（`/etc/vaults3/vaults3.yaml` 里顶层 `replication:` 键、`VAULTS3_ACCESS_KEY/SECRET_KEY`、`/data`、`/metadata`、uid 1000、`/ready`）都没有不兼容变化，`startScript` 的 `sed` 和 `client.go` 的现有调用不需要改。需要知道的行为变化：① 匿名请求带 `response-*` 参数现在返回 400 `InvalidRequest`（5.0.11），而 `storageproxy` 的匿名代理允许这六个参数并原样转发，所以带这些参数的公开下载会失败，需要 `storageproxy` 的 owner 决定去掉或改成预签名（本包不改）；② `arn:aws:s3:::bucket/*` 不再包含桶本身（5.0.14），Berth 的绑定策略本来就同时写了桶和对象两个 ARN，不受影响；③ 磁盘剩余少于 `storage.min_free_mb`（默认 100 MiB，5.0.16）新写入返回 507；④ 签名请求的所有 `x-amz-*` 头必须被签名、上传体按声明的 SHA-256 校验（5.0.9），minio-go 已满足；⑤ 公开策略只授予 `s3:GetObject` 时不再放行 `?tagging`、`?versionId` 等子资源（5.0.11），Berth 只需要对象下载，不受影响。已有的源和 standby 保持服务上记录的旧镜像，只有新建的源用新钉。
- 5.0.13 到 5.0.16 修的集群问题（引自上游 CHANGELOG）：覆盖写后在另一个节点读到旧字节但新 ETag；节点宕机期间被覆盖的同尺寸对象在恢复后永远读旧字节；版本化桶的版本只存在一个节点上；新 leader 没有应用完上一任期的写就回答 404；副本修复把当前对象报告为丢失；磁盘写满时 500 而不是 507。**结论：集群必须用 ≥ 5.0.16，而且仍然要当 beta 对待。**
- 上游声明：单节点（含 EC）= Stable；Raft 集群 = Beta；分片元数据 = opt-in；active-active = Beta。上游自己的推荐是"生产数据先单节点，集群先验证"。

## 2. 引擎选项和推荐

### 2.1 VaultS3 集群模式能做什么（上游 docs/SCALING.md，5.0.16）

| 项 | 事实 |
|---|---|
| 成员 | 每个节点独立的 `node_id`，恰好一个 `bootstrap: true`，其余 `join`。用 `nodeID@host:raftPort` 和 `peer_apis`（`nodeID → host:apiPort`）互相找到；`internode_address/port` 可把集群端点从 S3 端口分出去 |
| 元数据 | 每节点一个 BoltDB，经 HashiCorp Raft 复制；**每个节点持有完整索引**（约 0.6 GB / 百万对象），加节点不加元数据容量和写吞吐。`metadata_shards > 1` 可分片，但不能在已有对象的集群上开，分片数固定 |
| 数据 | 一致性哈希（128 虚拟节点）放 `replica_count` 份整对象；**复制是异步、尽力而为的**（"eventual redundancy, not synchronous write-quorum"）；节点没有数据时转给持有者，转发失败则试其他持有者，再失败返回 `503 SlowDown`（SDK 会重试）。`placement` 里的 `read_quorum/write_quorum` 的实际语义【待验证】 |
| 法定人数 | 3 个成员容忍丢 1 个，5 个容忍丢 2 个；多数派丢失后拒绝写入。偶数成员不增加容错 |
| 一致性 | 对象 PUT 确认后，任何节点的 GET/HEAD 一致（落后的节点最多等 2 秒；没有就从持有者取）；`ListBuckets` 在 follower 上最终一致；批量列表对象没有逐 key 屏障 |
| 加减节点 | `join`（HTTP 或 CLI）、`leave`、`drain`（拒写不拒读）、`decommission`；**加入后要跑 `cluster repair`** 才会把已有对象的副本放到新节点；`repair --status` 报 `repaired/undecidable/unrecoverable`。`rebalance` 已在 5.0.0 退役，repair 取代它 |
| 零丢失摘除 | 需要 `replica_count >= 2`，否则该节点独有的对象会丢 |
| 故障检测 | 每 5 秒探测，3 次失败 suspect，6 次失败 down（约 30 秒），之后转发代理绕开它 |
| 擦除编码 | 只在**单节点内的多块磁盘**之间，不跨节点；Berth 只给命名卷，单盘 VPS 上 EC 只多 1.5 倍占用不带来保护，所以不用 |
| 副本数 | 每桶可单独设 `replicas` 和擦除（`bucket durability`）；默认 3 副本加 EC 实测 4.52 倍占用，副本数 3 不带 EC 是 3 倍 |
| 复制到别的站点 | `replication`：push 单向或 active-active（向量时钟，`conflict_strategy`），**目标只能是 VaultS3**，不能是任意 S3 |
| 最低磁盘保留 | `storage.min_free_mb` 默认 100 MiB，之下新写入返回 507，读和删除继续 |
| 资源 | 空闲约 17 MiB，64 MiB 对象 16 并发写峰值约 185 MiB（5.0.x 上游自测）。上游旧版本曾在大对象并发下 OOM，4.4.48 起流式 |

### 2.2 选项对比

| | A. VaultS3 Raft 集群（推荐） | B. 每节点独立实例加 active-active | C. 换引擎到 Garage | D. RustFS 分布式 | E. Berth 自己写 S3 网关 | F. 只做 CDN，引擎不变 |
|---|---|---|---|---|---|---|
| 同一个桶的请求能分到所有节点 | 是，任意节点接请求 | 是，但**密钥问题**：VaultS3 不能导入密钥，成员间密钥不同，签名请求只能回到发密钥的成员，负载均衡不成立（除非 fork 增加导入密钥） | 是（任意节点接请求，Garage 密钥全局） | 是（MinIO 式，任意节点） | 是 | 否，读被缓存，写和未命中仍到单源 |
| 容量横向扩 | 是，总量 ≈ 节点总和 / `replica_count` | 否，每节点全量 | 是，副本因子 3 | 是，但**池和纠删组一旦定了不能随意加减**（追加新池扩容） | 取决于后端 | 否 |
| 写入一致性 | Raft 元数据，对象确认后读一致；数据副本异步 | 最终一致（拉取间隔 `scan_interval`，默认 30 秒量级），冲突按 LWW | 仲裁读写，S3 层读后写一致（Garage 文档称，【待验证】） | 强一致（MinIO 血统，【待验证】） | 取决于后端 | 单源强一致，但缓存可能旧 |
| 节点数规则 | 3 或 5（奇数）；1 个仍是今天的单节点；2 个不能组 | 任意 | ≥3 才有副本因子 3，可 2、1 | 需要满足纠删组几何，最小 4 块盘（MinIO 规则，【待验证】） | — | — |
| 容灾 | 丢 1（3）或 2（5）个节点仍可读写 | 任意节点丢失，其余各有全量 | 丢 1 个仍可用（因子 3） | 容忍盘数 = 校验盘数 | — | 单源故障靠 standby |
| 对 Berth 现有授权模型的影响 | 无：IAM 策略、桶策略、CORS、版本控制、对象锁都是 VaultS3 原样 | 同 A，但成员密钥不同 | **大**：Garage 没有桶策略、ACL、版本控制、对象锁（官方 S3 兼容页）。Berth 现在靠"IAM 策略精确到桶和对象 ARN"，要改成 Garage 的桶级读/写/拥有者权限 | 需验证策略兼容 | — | 无 |
| 小 VPS（2 vCPU / 4 GB） | 好：每成员 512 MB 起，空闲 17 MiB 级 | 好 | 好（Garage 空闲约 23 MiB，引自 VaultS3 README 的对比表，不是自测） | 差：RustFS 空闲约 70 MiB（同一张对比表），分布式模式需要更多盘和内存【待验证】 | — | 好 |
| 成熟度 | **Beta**，近期集群缺陷多 | **Beta**，只在 Docker 里测过两个站点 | 相对成熟，定位是地理分散的小集群（按其文档里"区域（zone）"的设计推断，【待验证】）；但不支持版本控制和对象锁（官方 S3 兼容页） | README 标分布式 Available，VaultS3 的对比文却说 "under testing"，两边说法冲突【待验证】 | 自己写 SigV4 校验加路由，工作量大，安全面大 | 最成熟 |
| 对现有数据的迁移 | 复制拷贝，见 §2.7 | 同 | 全部重拷，密钥重发，策略重译 | 同 | — | 无 |
| Berth 改动量 | L（成员模型、管理 API、路由、agent 网关） | M，但目的达不到 | XL（客户端、授权、桶设置、迁移全换） | XL | XL | M（只做 CDN） |
| 结论 | **推荐** | **只作跨站复制的备选**（§2.9），不用于负载均衡 | **A 的退路**：G0 或混沌测试过不了时启用 | 否：拓扑刚性、加减节点不灵活 | 否 | **并行先做**（即 §4） |

还有一个被排除的简单做法 **G. 按桶分片**（每个桶落在一个成员上，Berth 按桶路由）：能在桶之间分摊负载，但一个热桶仍然只有一个节点服务，大多数应用只有一两个桶，所以得不到"自动负载均衡"。

### 2.3 推荐：A，加一道验证门 G0

选 A 的理由，按重要性：

1. **"同一把密钥在所有节点有效"只有 A（和 C、D）能做到。** 负载均衡的前提是请求落到哪个节点都能验签；预签名 URL 更是在客户端手里，无法"回到某个成员"。
2. **应用、授权、桶设置、CORS、版本控制、对象锁都不变**，只是在后面多了成员。引擎换成 Garage（C）要重写授权模型。
3. **更小的 Berth 改动面：** 成员就是现有 standby 机制的泛化（隐藏服务、节点钉死、east-west 别名、`PrepareRun` 注入、桶设置对账都已有）。
4. 引擎是作者自己的 fork，集群缺陷可以直接修。

**G0（实现前必须在真机上全部通过，见 §8 T0）：**

| 编号 | 要验证的事 | 不过怎么办 |
|---|---|---|
| G0.1 | 在成员 1 创建的 IAM 用户和 `userPoliciesOnly` 密钥，在成员 2、3 上立即可用（含预签名 URL）；桶策略、CORS、公开策略在所有成员一致 | **整个推荐不成立**。选项：fork 增加"密钥跨成员"补丁，或转 C |
| G0.2 | `kill -9`、整机断电、网络分区下，已确认的 PUT 一个不丢（逐对象校验和），读不出旧字节 | 转 C，或集群只作"试验性" |
| G0.3 | `replica_count` 的写入确认语义：确认时已有几份数据（`write_quorum` 是否生效）；估算异步复制窗口 | 决定默认副本数，文档写明窗口 |
| G0.4 | 单节点 VaultS3 开启 `cluster.enabled` 能否原地变成集群的第一个成员（保留数据、元数据、IAM、密钥） | 迁移只能走"拷贝"路径（§2.7） |
| G0.5 | 滚动升级（5.0.16 → 之后的版本）、成员替换、加成员后 `repair` 的耗时和影响 | 决定运维流程的限制 |
| G0.6 | 在 gVisor（runsc）和 runc 下、Docker 和 Podman 6.2 节点上，吞吐和延迟的差别 | 决定是否降低对 runsc 节点的预期，不放宽硬规则 6 |
| G0.7 | 3 个成员分布在 2 个地域（nrt、nrt、sgp）时的 Raft 选举稳定性和写延迟 | 拉伸集群不开放，限定同地域组 |

#### 2.3.1 5.0.16 源码核对和 G0 起成员的命令（WP2a，2026-11-24）

读了上游 v5.0.16 的 `internal/api/clusterops.go`、`internal/cluster/*.go`、`docs/SCALING.md`，并用本机编出的 5.0.16 二进制在回环上起了 3 个成员，跑了 `cluster_client.go` 的全部调用（`TestVaultS3NativeCluster`，需要 `BERTH_TEST_VAULTS3_BIN`）。**这不是 G0**：没有容器、没有跨主机、没有 kill -9 下的数据校验，只证明接口形状和管理流程；但下面几条与本文前面的写法不同，以这里为准。

| 项 | 事实 | 对设计的影响 |
|---|---|---|
| 管理调用的认证 | `/api/v1/cluster/*` 只认管理员会话（`POST /api/v1/auth/login` 的 Bearer），**不用** `X-Cluster-Secret`。`X-Cluster-Secret` 只在成员之间的根路径 `/cluster/*`（无 `/api/v1`，请求体是 snake_case，跟随者对 join 返回 307）上用。 | panel 不需要发送、也不应发送集群密钥；它只封存集群密钥并注入成员容器。§2.4 和 §5 里"`X-Cluster-Secret` 在 panel 的管理调用中使用"改为"只在成员之间使用"。 |
| join / leave 只能打到 leader | 管理路由不跟随重定向，打到跟随者是 HTTP 500，消息含 `not cluster leader`；客户端映射为 `ErrNotLeader`。leader 从 `GET /cluster/status` 的 `leaderId` 取。 | 成员状态机每次变更前先读状态再选 leader 成员的客户端。 |
| join 就是 AddVoter | 新成员立即有投票权，不管它起没起来、有没有数据。1 个成员的集群加入一个没起来的成员会立即无法提交；3 个成员加入没起来的第 4 个仍可提交（4 个里 3 个存活）。 | 加成员的顺序必须是"先起容器并确认可达，再 join"，不能先 join 再起。 |
| leave 不检查法定人数 | 上游 `RemoveServer` 不拒绝任何移除（包括把 3 个成员的集群缩到 2 个、或移除后无法提交的情况）；未知成员返回成功。 | §2.6 的拒绝规则（不低于 3、副本数不超过成员数、`replica_count<2` 拒绝）全部要由 panel 自己实现，不能依赖上游报错。假集群按 Raft 规则（新配置的多数派要存活）拒绝，更保守的 Berth 规则在 WP2b。 |
| repair 是每个成员各自的 | 不分片时每个成员只修"自己是环上主节点"的对象。完整修复要对**每个成员**各发一次 `POST /cluster/repair`，`GET /cluster/repair` 只返回被问成员**上一次完成**的扫描（`scanned/repaired/undecidable/unrecoverable/bytesCopied/durationMs/lastRun`），没有"正在运行"字段，只能靠 `lastRun` 变化判断。 | §2.6 "加成员…`repair` 直到 `repaired` 归零"要对所有成员轮询并汇总。 |
| Raft 地址 = 绑定地址 | 没有单独的 advertise 地址：`cluster.bind_addr` 必须是本机可绑定的具体 IP（通配符启动失败，SCALING.md 里 `0.0.0.0` 的写法与 5.0.16 代码不符，以代码为准），它同时是 bootstrap 成员和 `join_addr` 自动加入时公布的地址。管理员 join 可以显式传入别的地址（同 ID 再 join 会更新地址）。 | §2.5 "成员间用 east-west 别名、Raft 对等地址在启动前写进配置"需要改：容器里 Raft 在桥接 IP 上监听，其他节点拨的是已发布端口，所以 **每个成员（包括 bootstrap 成员自己）都要由 panel 用 `join` 显式写入已发布的地址**，并用 `peer_apis` 给出 API 地址（API 端口不是 9000 时）。这是 WP2b 的设计风险，G0 要用 `--network host` 先绕开，再单独验证发布端口方式（建议新增 G0.8）。 |
| Raft 日志目录 | `cluster.data_dir` 默认 `./raft-data`（镜像里是 `/home/vaults3/raft-data`，不在任何卷上，容器重建就丢）。 | 必须设 `VAULTS3_CLUSTER_DATA_DIR=/metadata/raft`（放进 `metadata` 卷）。§2.4 里"路径【待验证】"已定。 |
| 环境变量覆盖范围 | 集群相关只有 `VAULTS3_CLUSTER_{ENABLED,NODE_ID,BIND_ADDR,RAFT_PORT,DATA_DIR,BOOTSTRAP,JOIN_ADDR,SECRET,PEERS,METADATA_SHARDS,METADATA_REPLICAS,REPAIR_INTERVAL_SECS}`，另有 `VAULTS3_ADDRESS`、`VAULTS3_PORT`。**`peer_apis`、`placement.*`（副本数）、`internode_*` 只能写 yaml。** | WP2b 的启动脚本集群分支要生成 yaml 片段（和 standby 现在做的一样），密钥仍走环境变量。 |
| IAM 跨成员（G0.1 的回环版） | 在成员 1 创建的用户、策略、`userPoliciesOnly` 密钥，立即可在成员 3 上签名写入，在成员 2 上读到成员 3 写的对象。 | 方向一致，但只是回环；真机的 G0.1 仍要跑（含预签名、桶策略、CORS）。 |
| leader 失去多数 | 管理调用返回 HTTP 500，`leadership lost while committing log`；客户端映射为 `ErrNoQuorum`。 | 收到后必须读状态再决定，不要重试 join。 |

**G0 起成员的命令（Docker；Podman 把 `docker` 换成 `podman`，runsc 加 `--runtime runsc`，host 网络在 gVisor 下的行为要在 G0.6 一并确认）。** 每台节点一个容器，`--network host` 让 Raft 公布的就是节点的网格 IP，所有成员用同一个 9000/9001 端口，所以不需要 `peer_apis`。`<mesh-ip>` 是该节点的 WireGuard/网格地址，防火墙只放行成员之间的 9000、9001。副本数用镜像自带配置的默认值（`replica_count: 3`，读写法定 2）。

```
# 成员 1（bootstrap），成员 2、3 去掉 BOOTSTRAP 并改 NODE_ID
docker run -d --name vaults3 --network host --stop-timeout 35 \
  -v vaults3-data:/data -v vaults3-meta:/metadata \
  -e VAULTS3_ACCESS_KEY=<admin-access> -e VAULTS3_SECRET_KEY=<admin-secret> \
  -e VAULTS3_CLUSTER_ENABLED=true -e VAULTS3_CLUSTER_NODE_ID=n1 \
  -e VAULTS3_CLUSTER_BIND_ADDR=<mesh-ip> -e VAULTS3_CLUSTER_RAFT_PORT=9001 \
  -e VAULTS3_CLUSTER_DATA_DIR=/metadata/raft -e VAULTS3_CLUSTER_BOOTSTRAP=true \
  -e VAULTS3_CLUSTER_SECRET=<cluster-secret> \
  ghcr.io/kodiqa-solutions/vaults3@sha256:e4ff8de82a8af230d69dbaf7b15d2dce610a7e7690ffb302dba49976c3a6148c
```

- **管理员密钥和集群密钥在所有成员必须相同**（根管理员来自环境变量，不经 Raft 复制）。用环境文件（`--env-file`，权限 600）而不是命令行传值，避免进 `ps` 和 shell 历史。
- 起来之后加入：在成员 1 上 `docker exec` 或从任意机器用 `vaults3-cli`（`VAULTS3_ENDPOINT=http://<n1-mesh-ip>:9000`）：`vaults3-cli cluster join n2 <n2-mesh-ip>:9001`，再 `join n3 ...`；`vaults3-cli cluster status` 应显示三个 `Voter` 和一个 leader。也可以给成员 2、3 加 `-e VAULTS3_CLUSTER_JOIN_ADDR=<n1-mesh-ip>:9000` 让它们自己加入（会公布 `BIND_ADDR:RAFT_PORT`）。
- 加入之后对**每个**成员跑一次 `vaults3-cli cluster repair`（或 `POST /api/v1/cluster/repair`）。
- 镜像以 uid 1000 运行；命名卷由引擎初始化为该用户可写（和 Berth 现有单节点一致），裸目录要先 `chown 1000:1000`。健康检查用 `GET /ready`。

#### 2.3.2 成员网络：不用主机网络（WP2b、WP3、WP4 的实现决定，2026-11-24）

**决定：** 每个成员把 Raft 绑定到**自己的别名**（服务 slug，引擎的网络 DNS 在环境网络里把它解析为容器自己的地址），其他成员经 east-west 转发拨 `<slug>:9001`（Raft）和 `<slug>:9000`（S3 与成员间的 API 转发）。不需要 `--network host`，不发布主机端口以外的东西，仍然是命名卷、无特权、runsc 下运行（规则 6）。成员服务是隐藏的 `PlatformStorage` 服务，和 standby 同一个机制，只是多发布一个额外端口（`core.StorageRaftPort` = 9001，`RunContainer.extra_ports`），east-west 把它加到成员的 slug 别名上（`core.StorageClusterMember` 识别：启动命令的第 4 个参数是 `core.StorageClusterArg`）。

**为什么这行得通（读 v5.0.16 源码，不是真机结果）：**

| 事实 | 位置 | 结论 |
|---|---|---|
| 绑定地址是 `net.ResolveTCPAddr("tcp", bind_addr:raft_port)` 解析出的 IP，并用它监听；通配符被拒绝 | `internal/cluster/node.go:63` | 别名解析成容器自己的、可绑定的地址即可；不能用 `0.0.0.0`、不能是 127.0.0.1（已发布端口 DNAT 到容器地址） |
| bootstrap 把 **解析后的 IP:端口** 记进 Raft 配置 | `node.go` `BootstrapCluster(... transport.LocalAddr())` | 这个 IP 别的节点拨不到，所以 panel 对**每个成员（含 bootstrap 成员自己）**都用 `join` 写入 `<slug>:9001`（同 ID 再 join 更新地址，§2.3.1） |
| 自动加入公布的是原始字符串 `bind_addr:raft_port`，不是解析后的 IP | `internal/cluster/membership.go` `AutoJoin` | 若以后用自动加入，也是别名；现在 panel 自己 join，不设 `VAULTS3_CLUSTER_JOIN_ADDR`（成员起来并确认之前不许入群） |
| Raft 拨对等地址用 `net.DialTimeout("tcp", string(address))`，主机名可以 | `shardtransport.go:319` | 记录的地址是别名，容器重启换了地址也不用改记录 |
| 没有 `peer_apis` 时，对等成员的 API 地址 = Raft 主机 + 本节点 API 端口 | `internal/config/config.go` 注释 | 所有成员 API 端口都是 9000，别名即可，不需要生成 `peer_apis`（也就不需要把它写进 yaml） |
| `/ready` 只查本地元数据库，不依赖 Raft | `internal/server/health.go` | 成员在入群之前就是 healthy，east-west 才会有它的别名转发，panel 才能 join 它 |
| 镜像自带 yaml 里 `cluster.bootstrap: true`，环境变量非空才覆盖 | `configs/vaults3.yaml`、`config.go` | **非首个成员必须显式 `VAULTS3_CLUSTER_BOOTSTRAP=false`**，否则每个成员各自 bootstrap 成一个单成员集群 |

**成员的环境（panel 在 `PrepareRun` 注入，密钥进 `Redact`）：** `VAULTS3_ACCESS_KEY/SECRET_KEY`（全体相同的集群管理员密钥）、`VAULTS3_CLUSTER_ENABLED=true`、`_NODE_ID=n<k>`（panel 分配，不复用）、`_BIND_ADDR=<slug>`、`_RAFT_PORT=9001`、`_DATA_DIR=/metadata/raft`、`_SECRET=<集群密钥>`、`_BOOTSTRAP`（只有第一个成员在集群形成之前为 `true`）、`BERTH_S3_CLUSTER_REPLICAS=<副本数>`。启动脚本是固定文本（`clusterScript`）：校验副本数是 2 到 5 的整数，把镜像 yaml 里 `placement.replica_count` 和两个 quorum 行改写到 `$TMPDIR/berth-vaults3.yaml`，改写后用 `grep` 确认生效，然后 `exec vaults3 -config`。副本数读写 quorum：`replica_count ≥ 3` 时 2/2（镜像默认，G0 用的就是它），2 时 1/1。上游里除了写入时的默认值没有别处读 quorum，语义仍是【待验证】。

**panel 的成员状态机（`internal/panel/objectstorage/cluster*.go`）：** 一次一个操作（`clusterOp`，在项目锁下由 10 秒的对账推进）。`form`：全部成员起来并确认可达 → 首个成员自己 `join` 别名地址 → 其余逐个 `join`，每个确认成 Voter 再下一个（任一成员部署失败则整体回滚、删除服务、项目回到未启用）。`add`：前提是所有成员健康、leader 存在、上次 repair 无 `unrecoverable`/`undecidable`；新成员起来并确认后才 `join`；全部入群后对**每个成员** repair，轮次重复到一轮什么都没做。`remove`：（头成员先把域名行移交给另一个成员）drain → `leave`（只在 leader 上）→ 对剩下的成员 repair 到稳定 → 删除服务和卷；拒绝使成员数低于 3、低于副本数、或存活的不是多数派。`replace`：新成员起来并确认 → 多数派存活才允许 `leave` 旧成员 → `join` 新成员 → 删除旧服务 → repair。`reconfigure`：副本数变了就逐个重启成员（follower 先，leader 最后，每次只在其余成员都 ready 时重启下一个）再 repair。`NodeOffline`/`NodeReturned` 在集群模式下只改成员状态（`offline`/`degraded`），对账确认可达且是 Voter 后回到 `ready`；少于多数派存活显示 `no_quorum`。

**假集群没有模拟的：** bootstrap 记录的是解析出的 IP（假集群按 `Boot` 给的地址记录，测试直接给别名地址）；Raft 经转发器多一跳的延迟；别名在引擎里的解析行为。这些只能真机验证。

**G0.8（真机，必须在 §9 第 2 期之前通过；父线程在真机上逐条验证）：**

1. **别名解析和绑定**（Docker 和 Podman 6.2 各一台，runc 和 runsc 各一台）：成员容器里 `getent hosts <slug>` 只返回一个地址，且是容器自己的地址；`vaults3` 启动日志没有 `listen on ...: cannot assign requested address`；`ss -ltn` 里 9001 监听在这个地址上（不是 127.0.0.1，不是 `0.0.0.0`）。重点看 gVisor 下 `/etc/hosts` 和 DNS 对自己别名的处理，以及 Podman（aardvark-dns）下自己的别名解析到容器地址而不是主机。
2. **形成**：`PUT .../storage/cluster {nodes: [3 个节点]}` 之后视图 `cluster.state` 变 `ready`；`vaults3-cli cluster status`（或 `GET /api/v1/cluster/status`）里三个成员都是 `Voter`，**地址全是 `<slug>:9001`**（包括 bootstrap 成员，说明 panel 的自 join 生效）；各节点 `docker exec <member> getent hosts <其他成员 slug>` 解析到本节点的 east-west 转发器。
3. **Raft 经转发器稳定**：空闲 10 分钟 leader 不变、日志里没有 `heartbeat timeout` 和选举；PUT 持续写入时同样。成员之间 `nc -z <slug> 9001` 和 `nc -z <slug> 9000` 通。
4. **换地址不影响**：`kill -9` 一个成员容器、让引擎或 panel 重启它（容器地址会变）：它自己重新入群，panel 不需要 join；leader 被杀同理。整机重启后 east-west 转发器和成员都回来，状态回到 `ready`。
5. **别名重复的冒险**：成员服务重部署（`recreate`）期间旧容器先停；确认新容器启动时 `getent hosts <slug>` 不返回旧容器的地址（如果返回多个地址，`ResolveTCPAddr` 可能选到错的那个，此时改为启动脚本里用 `hostname -i` 取自己的地址作为 `VAULTS3_CLUSTER_BIND_ADDR`，Raft 记录仍是 panel join 的别名）。
6. **数据面**：经公网端点（Traefik 池，三个成员）PUT、从三个成员各自 GET，字节一致；故意把写发到持有者不是接收者的成员，确认经 `<slug>:9000` 转发成功（成员间 API 转发走的是 Raft 主机 + 9000）。
7. **多一跳的代价**：Raft 提交延迟和转发 PUT 吞吐，与 G0 的 host 网络基线对比（T1）。如果代价不可接受，或 1 到 5 任一项失败，退路是**已发布端口 + `peer_apis`**：成员把 Raft 绑定到容器地址、panel 用 `join` 写入各成员**已发布的** `<网格 IP>:<发布端口>`、`peer_apis` 给出每个成员的已发布 API 地址（只能写 yaml，启动脚本要从环境生成这个块，且每次换发布端口都要重新 join）。代码里受影响的是 `clusterEnv`、`clusterScript` 和 `joinMembers` 的地址，状态机不变。
8. **路由**：Traefik 3.5.4 接受 `weighted` 服务加 `healthCheck: {}`（同域名在 nrt 入口渲染出 `-near` / `-far`，Traefik API 里服务都是 UP；关掉 nrt 的两个成员后该入口仍能服务）；单元测试只验证渲染结果，验证不了 Traefik 是否加载。
9. **panel 的操作**：在真机上演练 `add`（3 到 5）、`remove`、`replace`（关掉一个节点后）、副本数改动的滚动重启，确认每步 panel 没有跳过"先确认再入群"和"leave 之后才 repair 再删卷"；`reconfigure` 期间持续写入，错误率记录。

### 2.4 对 Berth 约束的逐项核对

| 约束 | 对设计的影响 |
|---|---|
| **规则 1：不拼 shell 串** | 成员沿用 standby 已有的"固定 `sh -c` 脚本 + 环境变量生成 yaml"（`standby.go:31`），集群字段（节点 ID、对等地址、副本数、密钥）全部是 panel 生成的环境变量，不含用户输入。`bootstrap` 只给 0 号成员且只在首次启动时设置 |
| **规则 2：租户查询都带 org** | 集群成员是组织内的隐藏服务，全部经 `store.Org(orgID)` 读取；集群记录在现有的 `project_object_storage` 文档里（JSON 版本 3），**不新增 OrgStore 方法**，因此不新增跨租户测试的缺口；任何新增的 store 方法必须带 `crosstenant_test.go` 用例 |
| **规则 3、5：变量隐藏、日志脱敏** | 集群密钥（`X-Cluster-Secret`）和共享管理员密钥封存在文档里（`secretPurpose`），注入成员时进入 `Redact`；绑定密钥仍只写不读 |
| **规则 4：构建密钥** | 无关 |
| **规则 6：无引擎 socket、无主机绑定挂载、无特权；有 runsc 就用 runsc** | 成员是普通的"命名卷容器"，Raft 端口发布在网格 IP 上；agent 网关是 agent 进程里的 TCP 监听，不用容器。**成员仍然跑在 gVisor 下**，性能代价在 G0.6 测出来再说，不开例外 |
| **规则 7：预览不继承生产** | 预览环境只拿到自己的桶和密钥（和今天一样），集群是项目级的 |
| **命名卷、卷是节点本地** | 每个成员一个服务、一对卷、一个钉死的节点（和 standby 一样）；不扩展"一个服务多个副本各自有卷"。Raft 日志和快照放 `metadata` 卷下（`VAULTS3_CLUSTER_DATA_DIR=/metadata/raft`，默认 `./raft-data` 不在卷上，见 §2.3.1）；**不启用 EC**（单盘 VPS 上无保护） |
| **混合 Docker / Podman** | 无引擎特定代码：成员发布端口、east-west HAProxy 别名都已在两种引擎上跑通（Podman 6.2 的 CI 在 `.github/workflows/podman.yml`）。测试矩阵必须含混合集群（T0、T9） |
| **小 VPS（2 vCPU / 4 GB）** | 每成员默认 500m / 512 MB（沿用 `serviceSpec`）；索引每百万对象约 0.6 GB 在**每个**成员，超过约 500 万对象建议提升成员内存（提供 `size` 选项，默认不变）。**3 个成员计入租户配额 1.5 GB**（和 standby 一样计入，`ARCHITECTURE.md` 同节）；界面要写明 |
| **网格延迟** | 同地域成员间约 1 ms（量级，【待验证】）。跨地域见 §2.6 的"拉伸集群"；Raft 的心跳、选举超时的默认值在广域网下是否稳定【待验证，G0.7】 |
| **panel 的放置和调度** | 成员节点由所有者选（或"自动挑 N 个"：在线、有 `Worker` 角色、互不相同、同地域组、有磁盘和内存余量），之后钉死；成员数量和节点变更是显式操作，不由调度器自动搬 |
| **mesh ACL 和隔离** | Raft 端口和 S3 口发布在成员节点的网格 IP 上；worker↔worker 在已发布端口段内本来就放行（ARCHITECTURE §"Mesh ACL"），用户容器到网格地址是被隔离链拒绝的，只有 agent 和该环境自己的 east-west 代理能到 |

### 2.5 成员模型

文档 JSON 升到版本 3（版本 1、2 照旧读取，`manager.go:load` 已有这个模式）：

```
document.Cluster *clusterRecord
clusterRecord { Replicas int; Secret sealed; Members []memberRecord; Epoch int; Phase string }
memberRecord  { ServiceID, NodeID, Region, RaftID string; Status string; JoinedAt time }
   Status: provisioning | joining | ready | degraded | offline | leaving | failed
```

- **每个成员是一个隐藏 `PlatformStorage` 服务**（`serviceSpec` 的泛化，`Public=false`，除 0 号成员外都不带域名）；`d.ServiceID` 仍是 0 号成员，**域名行留在它身上**，路由渲染把整个集群并入同一后端池（§3.3）。
- **一把集群级管理员密钥**（`d.Admin`，所有成员的环境变量相同）和一把集群密钥。根管理员来自环境变量，不是 Raft 复制的，所以所有成员必须相同。
- **集群模式下不再需要** `standbyRecord.Admin` 和 `bindingRecord.Members`（密钥由 Raft 复制，一把到处有效）。标准的单节点加 standby 模式保持原样（2 节点场景）。
- 成员间用 east-west 别名：每个成员服务有稳定的 `<slug>` 别名，9000（S3）和 raft 端口（`extra_ports`，D2 复制端口 5001 已经用这套机制，`eastwest/compute.go:307`）在其他节点经 HAProxy 到成员的网格地址。别名而不是网格 IP，是因为已发布端口在容器创建后才知道，而 Raft 的对等地址要在启动前写进配置。这需要把现在只给数据库成员的 `extra_ports` 通路开放给存储成员（已实现，见 §2.3.2：成员的 slug 别名带 9001，不再用 `extra_ports` 对 slug 别名的"从不"限制；实际绑定与别名的决定见 §2.3.2，别名只用于绑定，Raft 地址由 panel 的 `join` 写成 `<slug>:9001`）。

### 2.6 节点数、增减节点、磁盘、容灾、一致性

| 问题 | 规则 |
|---|---|
| 成员数 | 1（今天的单节点）、3、5。2 和 4 拒绝（偶数不增加容错；2 个用现有 standby）。上限 5（上游建议 7 之后收益递减，Berth 先限 5，Raft 投票成员越多提交越慢） |
| 副本数 `replicas` | 默认 `min(成员数, 3)`；可设 2、3 或 "全部"。3 成员时 3 副本 = 每节点一份全量（读永远本地，容量 = 单节点），2 副本容量约 1.5 倍但三分之一的读要转一跳。副本数改小不删数据，改大要 `repair` |
| 加成员 | 前提：集群有 leader 且 `repair --status` 的 `unrecoverable=0`、`undecidable=0`。panel 串行执行：建服务和卷 → 起容器 → `join` → 等 Voter → 记录 → `repair` 直到 `repaired` 归零。从 3 加到 5 一次加两个，中间态是 4 个投票成员（容错不变），文档写明；每次变更只在项目锁里做一个 |
| 摘除成员 | 先 `drain`、等 `repair` 稳定（保证其他成员有全部副本）、再 `leave`、停服务、删卷。**拒绝使摘除后的成员数低于 3，或使 `replicas` 超过成员数**；`replica_count < 2` 时摘除会丢数据，直接拒绝 |
| 成员永久丢失 | 所有者在界面点"替换成员"：`leave` 死亡成员（只有多数派存活时才允许）、新建服务加卷、`join`、`repair`。**不自动替换**（节点失联可能只是网络分区；自动 `leave` 一个活的成员会导致脑裂风险）。节点被删除时部署照旧失败，不会在别处起空卷 |
| 多数派丢失 | 写入被拒绝，读仍可能服务本节点持有的数据。panel 状态显示 `read_only`/`no_quorum`，告警；恢复 = 起回足够多的原成员。如果多数永久丢失：从外部备份恢复（§5），所以备份必须配置 |
| 磁盘 | 成员沿用 `data` 和 `metadata` 两个命名卷；`/data` 放对象，`/metadata` 放 BoltDB 和 Raft。单盘 VPS 上这两个卷同盘。panel 在选节点和每次 `reconcile` 时检查节点磁盘余量，低于 `storage.min_free_mb`（VaultS3 默认 100 MiB，Berth 提升到 `max(1 GiB, 5%)`【待定】）时发告警，因为 507 会让写入失败 |
| 一致性 | 对象 PUT 确认后，任意成员 GET/HEAD 一致（最多等 2 秒）；`ListObjectsV2` 在 follower 上可能暂时看不到刚写的对象（毫秒到秒级，上游没有逐 key 屏障），写进使用文档：读后列表以 GET 为准。数据复制是异步的，**确认后到副本落地之间有一个窗口**（G0.3 要量出来），在窗口内该成员磁盘损坏会丢这个对象，所以外部备份不可省 |
| 跨地域 | **默认拒绝成员跨地域标签**。"拉伸集群"需所有者勾选并看到警告：每次写付一个到多数派的往返，Raft 心跳超时【待验证】。同地域内跨可用区由所有者靠节点标签自己负责 |

### 2.7 从现有存储迁移（不丢数据）

现有文档 v2 是"一个源加 0 到 2 个 standby"。迁移的目标是把它变成集群，同时保证已绑定的应用不丢写入。

**路径 1：新建后拷贝再切换（默认，G0.4 不通过也能走）。**

1. 所有者选 ≥3 个节点，panel 创建新的成员服务和卷（可以复用旧源或 standby 所在节点，卷名不同）。旧源继续服务，集群处于 `migrating`。
2. 起 0 号成员 `bootstrap`，其余 `join`，等 `Voter`。
3. 用现有 standby 的"播种"机制把桶、桶设置、对象全量拷过去（`standby.go` 的 seeding 和 `transfer.go` 的流式拷贝已经有）。每小时校验一次的差量比较也沿用。
4. **切换（短暂窗口）：** 再做一遍差量；在一个事务里把 `d.ServiceID`、管理员密钥、域名行指向新集群（`PromoteStorage` 已经会在一个事务里换主库、搬 `StorageEndpoint`/`StorageBucket` 域名行，这是最接近的现成代码）；吊销旧绑定密钥；给每个绑定在集群上发新密钥；对每个已绑定的运行中应用排一次 `config` 触发的重新部署（`queueRestart`，保留当前镜像）。旧密钥吊销到应用重启完成之间应用拿到 403，**和今天主库故障转移的已知窗口一样**；多副本应用滚动部署时没有整体不可用。
5. 旧源和 standby 变成只读存档（密钥已吊销），保留 N 天（默认 7）供回滚；所有者确认后删除（输入项目名）。回滚 = 把文档指回旧源、重新发旧密钥，需要在这 N 天内且新集群没有额外写入需要带回（带回用同样的差量拷贝反向跑一遍）。
6. 切换前签发的预签名 URL 在切换后失效（签名密钥被吊销），界面和文档写明。

**路径 2：原地升级（仅当 G0.4 通过）。** 旧源停机一小会儿，用 `cluster.enabled` 和 `bootstrap: true` 在原卷上起来作为 0 号成员，保留所有数据和密钥，应用不需要重启；再加 2 个成员 `join` 和 `repair`。需要在事前做一次卷备份（节点副本机制），因为失败可能损坏元数据。这条路径最省事，但依赖上游对"单节点转集群"没有文档化的行为，【待验证】。

两条路径都要在 T13 里用 10 GB 和 100 万个小对象各跑一遍，逐对象校验和。

### 2.8 引擎升级

- 钉住的镜像先升到上游 ≥5.0.16 的 fork（CORS 修复已合并上游，可以直接用上游发布，免去 fork 维护；【待验证】上游 5.0.16 是否包含相同的 CORS 修复，`CHANGELOG` 5.0.8 提到"Bucket CORS rules keep ExposeHeader"，看起来是同一问题的修复）。这一步和集群无关，先做（WP1）。
- 集群升级：**一次一个成员**，panel 编排：停成员 → 部署新镜像 → 等 `Voter` 且 `repair --status` 的 `undecidable=0` → 下一个。上游 5.0.15 的说明提到了滚动升级期间新旧版本混跑时的处理，但没有声明支持范围【待验证，T9】；顺序先 follower 后 leader 是我们的保守选择。平台服务的现有策略是 `recreate`，集群成员的滚动由 panel 在成员服务之间做，不靠单个服务的 rolling。

### 2.9 跨站复制（延后）

集群之间或集群与单节点之间的跨地域读写，可以用 VaultS3 的 push/active-active（目标必须是 VaultS3）。第一版不做：成员密钥不同的问题在站点之间依然存在，而且 active-active 对带版本控制的桶、Raft 站点的并发写有已知限制（上游 INTEGRATIONS 文档）。需要跨地域低延迟读时先用 CDN 层（§4）。

## 3. 负载均衡和故障转移

### 3.1 三条路径

| 路径 | 怎么到成员 | 选择依据 | 失败时 |
|---|---|---|---|
| 应用 → S3（内部） | agent 在环境网桥网关上的 **S3 网关**（新，§3.2）→ 成员的网格地址 | 健康成员中探测延迟最低的一组内轮转 | 连接失败立即换下一个成员；已建立的连接断开由 SDK 重试到新连接 |
| 公网 S3（`https://s3.<org>.<base>`、预签名 URL、外部客户端） | DNS（通配符）→ 任一入口 → Traefik → 集群所有成员的后端池 | Traefik 轮询，GET/HEAD 走带重试的路由（现有 `-read` 路由）；每个入口各自渲染 | Traefik 健康检查摘除；panel 在离线宽限后重渲染 |
| 公开桶 / CDN | DNS → 入口 → **边缘缓存** → 最近成员（§4） | 命中直接返回；未命中按地域权重选成员 | 命中不受成员故障影响（`stale-if-error`） |

### 3.2 agent 本地 S3 网关

> **实现状态（WP5a/WP5b，已实现，见 `docs/ARCHITECTURE.md` "Object storage gateway"）。** 与本节设计的差别：① 端口固定 `7305`（`core.S3GatewayPort`），主机名固定 `s3.berth.invalid`，由 agent 经容器的 `/etc/hosts`（复用 `database_hosts` 通路）解析到本网桥网关，不经 DNS；② iptables 口子复用数据库网关的"每网桥一个口"规则（`GatewayPorts`），没有新规则类型；③ 仍是 L4，但网关在收到响应首字节之前保留客户端字节（最多 1 MiB），成员在应答前失败（拒绝、复位、关闭、被探测判 down）就换下一个成员并重放，所以写入遇到宕掉的成员不会作为失败回到客户端；超过 1 MiB 的请求和已开始应答的连接仍由 SDK 重试；④ 选择顺序是"本节点、本地域、其余"三档，档内延迟在最优 1.5 倍（或 2 ms）内的轮转，down 的成员只作最后手段；⑤ 现在的成员列表只有主库：standby 对每个绑定持有不同的密钥且落后约 1 秒，请求到了它只会 403 或读到旧数据，所以不入列，集群成员（密钥由 Raft 复制）经 `document.memberServiceIDs` 一处并入，不改网关。

沿用 KV 代理的做法（`internal/agent/configsrv/kv.go`）：agent 在每个环境网桥的网关地址上多开一个 TCP 端口，iptables 只多开这一个口子（和 `config` 口、KV 口同一条规则，ARCHITECTURE §11）。

- **端点：** 应用多拿到 `BERTH_S3_INTERNAL_ENDPOINT=http://s3.berth.invalid:<端口>`（主机名由 agent 的 DNS 解析到网关，和 `BERTH_KV_URL` 的 `kv.berth.invalid` 一样；名字和端口待定）。**`BERTH_S3_ENDPOINT` 保持公网地址不变**：预签名 URL 要给浏览器用，签名里带 Host，不能换。SDK（`sdk/`）的服务端调用优先用内部端点，生成预签名 URL 用公网端点。
- **L4 而不是 L7。** 网关只转发 TCP 字节：SigV4 签名覆盖 Host 和（分块）负载，原样转发最稳妥，不用在 agent 里实现 HTTP 反向代理、`Expect: 100-continue`、分块签名；成员自己会转发给数据持有者并对失败的跳做重试（上游 §9b）。代价是不能逐请求重试，已建立连接上的请求在成员故障时失败一次，由 SDK 重试。**第一版 L4，是否升 L7 由 T3 的错误率决定。**
- **后端由 panel 下发。** `EnvStorage{members[{addr, node_id, region}], port}` 加入 `EnvConfig`（`proto/` 契约，integrator），由 `config.Syncer` 按节点推送，成员列表变化时 agent 关闭该环境的旧连接（和 KV 的 `closeKVConnsLocked` 一样）。agent 只拨 panel 下发的、格式校验过的 `IP:port`（网格范围内）。
- **选择算法：** 每 2 秒对每个成员做一次 `GET /ready`（agent 在宿主机上，能走网格），记录指数滑动平均延迟；连续 2 次失败标记 down，1 次成功恢复（和 east-west HAProxy 的 `check` 参数一致：3 秒、2 失败、1 成功）。新连接在"健康且延迟不超过最优 1.5 倍"的集合里轮转，所以同地域有 2 个成员时它们分摊，地域内全 down 才跨地域。不依赖节点地域标签（标签是回退排序依据）。以上都是设计，延迟数字【待验证】。
- **安全：** 网关没有凭据，只转字节，认证仍是成员验签；监听只绑定本环境网桥的网关地址（"从不监听别的网桥"），连接数有每环境上限（KV 是 512）；一个项目的网关永远指向该项目自己的集群（环境 → 项目 → 集群，和 KV 的 `bridge → env → project → Valkey` 一样）。
- **older agent：** `Hello.s3_gateway` 能力位。没有该位的节点上的应用拿不到内部端点变量（只用公网端点），panel 不阻止部署。

### 3.3 公网入口：把成员并入同一个池

今天路由渲染按（服务，环境）分组后端（`routing/render.go:496`、`:504` 起），存储端点域名属于 0 号成员服务，池里只有它的实例。改动：`routing.Input` 增加 `StorageMembers map[headServiceID][]memberServiceID`（由 `objectstorage` 提供，类似现有的 `Previews`、`Sleeping`），渲染时把成员的实例并入头服务的组：

- 仍只收 `Routable` 的（健康、有权重、有地址）、从本节点 `ReachableFrom` 的实例；
- **按入口节点的地域给权重**：同地域成员权重高、其余权重低（Traefik 加权轮询），入口在 sgp 时优先到 sgp 的成员，全部不健康时才跨地域；这不需要边缘代理改动；
- 成员的 `Host` 头原样保留（`PassHostHeader`），签名校验不变；
- 响应头、错误页中间件和今天一样；`StorageEndpoint` 继续绕开预览登录和工具栏。

DNS 不变：`s3.<org>.<base>` 仍由通配符落到任一入口，`hostdns` 继续跳过存储端点。因为**每个入口都把请求送到所有健康成员**，落到哪个入口只影响最后一跳，不影响可用性。就近入口属于 DNS 层（§4.5）。

### 3.4 预签名 URL

panel 的 `Presign`（`objects.go:224`）用集群级密钥在本地算签名（不发网络请求），用公网端点；应用 SDK 用自己的绑定密钥生成。因为 IAM 密钥由 Raft 复制，URL 到达任何成员都验签通过。**G0.1 是这一切的前提。**切换到集群（§2.7）时旧密钥被吊销，旧预签名 URL 失效。

### 3.5 健康检查和故障时间线（设计值，【待验证】）

| 事件 | 应用（内部网关） | 公网路径 | 数据 |
|---|---|---|---|
| 成员进程崩溃（节点在线） | 探测 2 次失败约 6 秒摘除；连接失败即刻换成员；已建连接上的请求失败一次由 SDK 重试 | Traefik 健康检查摘除（间隔 = `opt.HealthInterval`）；GET/HEAD 带重试 | 其他成员在约 30 秒内（`down_after`）接管转发；副本数 ≥2 的对象继续可读 |
| 节点断电 | 同上 | 同上；panel 在 `--offline-grace`（默认 2 分钟）后重渲染把它从池里拿掉 | 成员标 `offline`；panel 不做提升（Raft 自己选主）；节点回来自动追上，`repair` 补副本 |
| 多数派丢失 | 写失败；读本节点持有的仍可能成功 | 同左 | `no_quorum` 告警，无自动动作 |
| 成员永久丢失 | — | — | 所有者"替换成员"（§2.6）；不自动 |
| panel 停机 | 网关用最后下发的成员列表继续转发和探测（agent 本地状态） | 入口用最后渲染的路由，Traefik 健康检查继续摘除 | 不受影响；成员变更和修复暂停 |

**取代 `PromoteStorage` 的部分：** 集群模式下没有"提升"，也就没有"应用 403 直到重新部署"的窗口（密钥是集群级的）。`NodeOffline`/`NodeReturned` 在集群模式下只更新成员状态和告警。单节点加 standby 模式保持现有行为。

## 4. CDN

### 4.1 现状为什么不算 CDN

公开桶的自定义域名走 panel 的匿名代理（`routing/render.go:619`）：没有缓存，每个下载穿过 panel 所在机器，没有地理就近，panel 是单点和带宽瓶颈；边缘缓存对存储域名整个跳过（`edgecache/manager.go:184`）。而 `docs/EDGE-CACHE.md` 的缓存本身是对的原型：每个入口一份、RFC 9111 语义、内存加磁盘、singleflight、`stale-if-error`、清理指令随路由表分发。

### 4.2 设计：公开桶域名变成边缘的"存储主机"

每个带 `StorageBucket` 的域名，在支持该能力的入口节点上渲染成边缘主机（而不是 panel 路由）：

- **请求规范化（直接移植 `storageproxy.allowedRequest`）：** 只放 GET、HEAD、OPTIONS；拒绝 `.`/`..`、反斜杠、NUL、有歧义的转义；查询参数只允许 `response-*` 六个（带这些参数的请求**不缓存**，避免用查询串撑爆缓存键）；去掉 `Authorization`、`Cookie`，白名单请求头；响应删除 `Set-Cookie`。
- **路径改写：** 新增 `EdgeHost.storage{bucket, prefix}`，把 `/x` 改写成 `/<bucket>/x`；对象键保持转义原样。
- **后端：** 该项目集群的所有健康成员，按入口节点地域给权重（同 §3.3，每个入口节点各自渲染）；健康检查 `/ready`。
- **回退：** 入口 agent 不带 `Hello.edge_storage` 能力位时，该节点上仍渲染到 panel 代理（混合版本的入口并存，路由本来就是按节点渲染的）。

### 4.3 缓存键、TTL 和失效

| 问题 | 设计 |
|---|---|
| **缓存键** | 沿用 `host + deployment_id + GET + 规范化 path?query`。存储主机的 `deployment_id` 用**稳定的伪值**（由桶的公开配置版本派生），不用存储服务的部署 ID：否则每次成员升级、重新部署都会清空整个域名的缓存。桶可见性、CORS 或缓存设置变化时伪值变化 = 自动失效 |
| **什么时候缓存** | 对象自带 `Cache-Control`（VaultS3 会存对象的 Cache-Control，`types.go` 的 `Object.CacheControl`）就按它走；没有时按**桶的缓存设置**补默认值，这是对 EDGE-CACHE.md "no forced-caching rules" 的一个**有意的、仅限存储主机的例外**。桶设置 `cache: {mode: off|ttl|revalidate, ttl_seconds, swr_seconds, max_object_mb}`，新建公开桶默认 `ttl 60 秒 + swr 300 秒` |
| **失效：覆盖写和删除** | 写入不经过 panel 和边缘（直连成员），所以不能同步清理。分三档：① 默认靠短 TTL 加 `ETag` 条件请求重新验证（`stale beyond swr` 时 `If-None-Match` 回源，304 刷新）；② 想要立即一致的内容用**内容寻址键**（`app.<hash>.js`），配 `immutable` 长 TTL；③ 手动清理 `POST .../storage/buckets/{bucket}/cache/purge {prefix}`，复用现有清理指令（十分钟窗口、每入口执行一次、上限 256 条，`EDGE-CACHE.md` "Purge"）；④（第 4 期）桶事件通知（VaultS3 有事件通知，集群里由哪个成员触发【待验证】）→ panel → 清理指令，解决覆盖写。**不承诺"覆盖写后立即全网一致"，文档写最大陈旧 = TTL + swr** |
| **404、403** | 存储主机默认**不缓存** 404/403/410（`cacheableStatus` 里 404 在列），避免"先读后写，404 被缓存"。需要时桶设置加 `negative_ttl_seconds`（默认 0） |
| **Range** | 现状：带 `Range` 的请求直接绕过缓存（`cachepolicy.go` `requestCacheable`），所以视频、大文件断点续传今天完全不命中。设计：① 第一版 Range 请求**透传不缓存**（和现在一致，文档写明）；② 第二版：完整对象已在缓存（≤ `max_object_mb`）时，边缘自己切片返回 206；未命中的 Range 不填充缓存。**不做分片缓存**（把大文件按块存）——那是真 CDN 的做法，复杂度高，不在本方案内 |
| **大对象** | `max_object_mb` 默认 8，边缘硬上限 256 MiB（`cache.go:180`）；超过的对象直接流式透传，不进缓存。存储主机允许按桶抬高到 256；> 512 KiB 的只进磁盘层 |
| **缓存大小** | 沿用平台设置：内存 256 MiB（只放 ≤ 512 KiB）、磁盘 2 GiB；**一个入口节点的缓存被所有主机共用**，热桶会挤掉应用页面。设计上加一个存储主机的磁盘份额上限（`storage_disk_mb`，默认磁盘的一半）和每桶可选的缓存关闭开关；节点页的 `edge_cache` 已有总量，加存储主机分项（`EdgeStatus.cache` 的 per-host 统计本来就有） |
| **签名 URL** | 预签名 URL（`X-Amz-Signature`、`Signature=`）是已认证的请求，**一律绕过缓存**，也不会因为边缘持有的是公开桶就返回私有内容：存储主机只为 `BucketPublic` 为真的桶生成，桶变私有时路由刷新，主机离开表即自动清空该主机的缓存（"a host leaving the table" 已是自动清理条件）。私有桶的 CDN 签名令牌（边缘验证短期令牌，复用 `gate` 的分享链接公钥和吊销列表）是可选的后续项，第一版不做 |
| **CORS 和 `Vary: Origin`** | VaultS3 按 `Origin` 返回 CORS 头并带 `Vary: Origin`；边缘按 `Vary` 存变体，`Origin` 取值多会产生很多变体。建议公开桶的 CORS 用 `*`；边缘对存储主机限制每个键的变体数（如 8），超出绕过 |
| **WAF、受保护页、地理路由** | 存储主机默认**不接入**（和今天一样，`gate/waf/geo/moe` 对存储域名全部跳过，签名认证才是存储的认证）。接入边缘之后可选地给公开桶开 WAF 限速，后续项 |
| **缓存的"HIT"可观测** | 继续用 `X-Berth-Cache: HIT|MISS|STALE|REVALIDATED|BYPASS` 和 `edge_cache_requests_total{result}` |

### 4.4 在 Cloudflare 等上游 CDN 后面

沿用 `EDGE-CACHE.md` "Behind Cloudflare"：两层共享缓存，最大陈旧 = 边缘 TTL + 上游 TTL；Berth 的清理不会清上游。边缘是上游缓存未命中时的"源站盾"。

### 4.5 就近入口（地理路由）

- Berth **不提供 GeoDNS、Anycast**（`GEO-ROUTING.md` 第一段），地理路由插件只在请求到达入口之后选副本，对存储主机不适用。
- **第一版：** CDN 自定义域名按 A 记录列出所有入口（或 CNAME 到一个统一主机名），DNS 轮转。因为**每个入口都是缓存节点、每个入口都能回源到成员**，落到哪个都能服务，只是远近不同。
- **要真正就近**需要 DNS 服务商的地理解析：AliDNS/DNSPod 有按地区和运营商的线路解析，Cloudflare 的负载均衡是付费附加项（【待验证】）。`hostdns` 今天只写普通 A 记录集；扩展成"带线路标签的记录"是第 4 期的可选项，不在第一版。国内用户的实际方案多半是 DNSPod 线路解析指到各地入口，由运营者配置。
- 回源选择（边缘 → 成员）由 §3.3 的地域权重解决，这部分是 Berth 可以做、也已经规划的"就近"。

## 5. 安全、租户、可观测、限额

**租户和凭据**

- 集群记录在项目的文档里，经 `store.Org(orgID)`，没有新的无作用域查询。成员服务的创建走 `createManaged`（持 `quota.Lock`，计入配额）。
- 共享管理员密钥和集群密钥：生成后封存（`seal`，`secretPurpose="objectstorage"`，org 绑定），只在 `PrepareRun` 注入对应项目的成员服务，进入 `Redact`；**不出现在日志、事件、API 响应里**。`X-Cluster-Secret` 只在成员之间使用，panel 的管理调用用管理员会话（见 §2.3.1），不发送它。
- 应用密钥：每绑定一把集群级密钥（不再有 `Members` 映射），IAM 策略精确到桶/对象 ARN，`userPoliciesOnly`；预览环境的绑定仍是桶级的独立密钥。吊销 = 对任一成员调用 `Revoke`（Raft 复制）；对账时通过**另一个成员**读回验证（避免 leader 转发掩盖未复制）。
- 每桶策略：公开策略、CORS、IAM 都在 Raft 里，panel 只写一次、验证多次（取代 `reconcileStandbys` 对每个成员重写一遍的逻辑，集群模式下该对账简化为"读各成员确认一致"）。
- 边缘存储主机：见 §4.3，公开桶、匿名只读、不带凭据，行为是现有 panel 代理的超集。
- Raft 端口和管理 API 只在网格地址上，由 mesh ACL 限定节点之间；用户容器被隔离链拒绝到网格地址。Raft 传输本身是否加密认证【待验证】（上游说 inter-node 调用有认证，Raft 传输层不确定），网格是 WireGuard 所以链路加密。

**可观测**

- panel 每 30 秒经任一成员的 `GET /cluster/status` 和 `/api/v1/cluster/info` 刷新成员状态（leader、`Voter`、每节点占用、`repair` 状态、`vaultBytes` 对 `objectBytes` 的放大比），写入 View，不落库。
- 告警（沿用 `alerts` 引擎）：成员离线、投票成员低于多数、没有 leader、`repair` 的 `unrecoverable>0`、节点磁盘低于保留量、放大比异常（旧版本、未过期的版本和分片上传）。
- agent 网关计数随心跳上报：每环境连接数、每成员选中次数、拨号失败数、探测延迟，节点页和存储页展示。
- 边缘：存储主机的命中率、字节、条目数（现有 `EdgeStatus.cache` 分主机统计）；`Server-Timing` 的 `berth-upstream` 对应回源耗时。

**限额**

- 成员数 ≤ 5；每项目一个集群；成员计入租户 CPU/内存/服务数配额（3 个成员默认 1.5 vCPU / 1.5 GB）。
- 控制台上传仍限 256 MiB、三路并发（现有）；应用直传不经 panel，不受此限。
- 缓存：见 §4.3；平台设置 `edge_cache` 的 `max_object_mb` ≤ 256。
- 不做每桶出口带宽限制和计费；公开桶被刷流量的防护靠 WAF 限速（后续项）和上游 CDN。VaultS3 自带的限流默认值"远高于真实流量"（上游），不能当租户限额用。

## 6. 失效情况

| 场景 | 行为 | 处理 |
|---|---|---|
| 一个成员宕机 | 见 §3.5；写和读继续（3 成员） | 自动摘除，回来自动追上 |
| 两个成员宕机（3 成员） | 无多数派，只读（本节点有的对象） | 告警；恢复节点 |
| 网络分区，少数派在一侧 | 少数派拒写；多数派继续 | Raft 保证；T5 验证 |
| 成员磁盘写满 | 该成员新写返回 507，其余成员继续；放置会偏向有空间的节点【待验证】 | 告警；扩盘或摘除 |
| 异步副本窗口内的节点磁盘损坏 | 窗口内确认过的对象可能丢 | 外部备份（`S3 目标副本`）；G0.3 量化窗口 |
| 升级中途失败 | 已升级的成员和未升级的混跑（支持范围【待验证】） | panel 停在当前成员，不继续；回滚镜像 |
| panel 停机 | 数据面不受影响（§3.5） | — |
| 边缘缓存节点重启 | 内存层保存和恢复，磁盘层重建（`EDGE-CACHE.md`） | 无 |
| 桶从公开改私有 | 路由刷新后主机离开表，缓存自动清空；刷新前的短窗口内已缓存的对象仍可能被命中 | 窗口 = 路由推送延迟（秒级）；文档写明；高敏感场景用 purge |
| 覆盖写后读到旧对象 | 最大陈旧 = TTL + swr | 内容寻址键、`revalidate` 模式、purge |
| agent 网关的成员列表过期（panel 停机期间成员被替换） | 网关会拨不通旧成员，换下一个；全部不通则连接失败 | 恢复后下发 |

## 7. 改动范围和工作包

`AGENTS.md` 的归属表里 `internal/panel/objectstorage`、`internal/panel/storageproxy`、`internal/panel/edgecache`、`internal/panel/capabilities` 没有列出归属，需要 integrator 指定后才能分包。`internal/core`、`store.go`、`proto/`、`docs/` 归 integrator，所以 WP0 在前。

大小：S 约几天，M 约一到两周，L 约三周以上（一人加 AI 辅助的粗估）。"Sonnet" 一栏表示规格能写得足够清楚、可以交给一个 Sonnet 子 agent 独立做的包；"需人工设计"指有设计性判断，建议先由 integrator 把接口和测试清单定下来。

| 包 | 范围 | 主要路径 | 测试 | 估计 | 可交给 Sonnet |
|---|---|---|---|---|---|
| **WP0 契约（integrator）** | `proto/`：`EnvStorage`（成员、端口、地域）、`EnvConfig.storage`、`Hello.s3_gateway`、`Hello.edge_storage`、`EdgeHost.storage`（bucket、前缀、默认缓存、上限）；`core`：桶缓存设置类型；文档 JSON v3 类型不在 `core`，在 `objectstorage`；API.md 草稿、ARCHITECTURE.md 草稿。**不需要数据库迁移**（集群记录在现有文档 JSON 里） | `proto/`、`internal/core`、`docs/` | 序列化兼容（旧 agent 忽略新字段） | S | 否（integrator） |
| **WP1 升级引擎镜像** | 把 `Image` 钉到 ≥5.0.16（上游发布或重建 fork）；`client.go` 对新版本的管理 API 回归；更新 Docker 标记的测试；记录实际版本 | `objectstorage/types.go`、`client.go`、`client_docker_test.go`、模板 `catalog/vaults3.yaml`（可选） | 现有 `-tags docker` 测试在 Docker 和 Podman 上通过；CORS、公开策略、预签名回归 | S | 是 |
| **WP2a 集群管理客户端** | `Client` 接口加 `ClusterStatus/Join/Leave/Drain/Repair/RepairStatus`，admin 调用用管理员会话（不带 `X-Cluster-Secret`，见 §2.3.1），另加 `Undrain`；**Go 假集群**（已实现为 `cluster_fake.go`）（`fake`，内存里模拟 Raft 状态、离线、修复进度）供上层测试 | `internal/panel/objectstorage/client.go`、新 `cluster_client.go`、测试假实现 | 表驱动；假集群自身的测试 | M | 是 |
| **WP2b 成员生命周期** | 文档 v3、成员创建（`serviceSpec` 泛化、节点校验、配额）、启动脚本的集群分支（固定脚本，env 驱动）、`PrepareRun` 注入共享密钥、加/摘/替换成员的状态机（串行、项目锁、法定人数规则）、对账（读各成员确认一致）、`NodeOffline/NodeReturned` 在集群模式下只改状态 | `internal/panel/objectstorage` | 用 WP2a 的假集群：3 成员建立、加成员到 5、摘除拒绝规则、替换、多数派丢失状态、对账；跨租户（成员服务 ID 来自另一 org 必须"不存在"） | L | 需人工设计状态机，之后可分给 Sonnet 实现 |
| **WP2c 视图和 API** | `PUT .../storage/cluster {nodes, replicas, allow_stretch}`、`POST .../storage/cluster/members/{id}/replace|remove`、`POST .../repair`；`View.cluster`；错误映射 | `internal/panel/api/objectstorage.go`、`errors.go` | API 层测试（成员以上角色、只读成员拒绝、审计记录无密钥值） | M | 是 |
| **WP3 east-west 额外端口给存储成员** | 把 `RunContainer.extra_ports` 和 `ProxiedService.extra_ports` 的通路开放给存储成员服务（今天只给数据库成员）；老 agent 的降级 | `internal/panel/eastwest`、`internal/panel/deploy/run.go` | `eastwest` 现有测试加存储成员用例；`Hello.extra_ports` 缺失时的处理 | S/M | 是 |
| **WP4 路由并池** | `routing.Input.StorageMembers`、按入口节点地域加权、成员实例并入头服务组；`objectstorage` 提供成员列表 | `internal/panel/routing/render.go`、`internal/panel/objectstorage` | 渲染表驱动：3 成员并池、地域权重、全部不健康、非集群不变；老路由快照不变 | M | 是 |
| **WP5a agent S3 网关** | `configsrv` 里的 TCP 监听（每环境网桥网关一个口）、探测和延迟 EWMA、选择算法、连接上限、配置变更关连接；iptables 口子；DNS 解析 `s3.berth.invalid`；`Hello.s3_gateway` | `internal/agent/configsrv`、`internal/agent/eastwest/iptables.go`、`cmd/berth-agent` 的标志块 | 假后端：选最近、故障换、全部 down、配置变更关连接、只监听本环境网桥；`-tags docker` 里转发真实 SigV4 请求 | L | 是（按 KV 代理的结构） |
| **WP5b panel 下发和变量** | `Syncer` 为每环境计算 `EnvStorage`、注入 `BERTH_S3_INTERNAL_ENDPOINT`；成员变化触发推送；SDK 选择内部端点 | `internal/panel/config`、`internal/panel/objectstorage/bindings.go`、`sdk/` | 同环境两个节点收到不同的成员排序；成员替换后推送 | M | 是 |
| **WP6 迁移** | §2.7 路径 1（新建、播种、差量、事务切换、旧源存档、回滚、重新签发密钥、`queueRestart`）；路径 2 视 G0.4 | `internal/panel/objectstorage` | 用假集群加假旧源：数据逐对象一致、切换窗口内写入的差量、回滚、旧密钥吊销、预签名失效 | L | 需人工设计，之后分给 Sonnet |
| **WP7a 边缘存储主机（agent）** | `EdgeHost.storage` 的实现：请求规范化和白名单、路径改写、默认缓存策略（仅存储主机）、不缓存 404/403、Range 透传（第一版）、`Range` 从完整缓存切片（第二版）、存储磁盘份额、变体上限、`Hello.edge_storage` | `internal/agent/edge/`（`serve.go`、`cache*.go`、`cachepolicy.go`） | 表驱动：每种拒绝请求、改写后的路径、TTL 补全与对象自带头的优先级、404 不存、`Vary: Origin` 上限、预签名参数绕过、Range | L | 是 |
| **WP7b 边缘存储主机（panel）** | 公开桶域名渲染成边缘主机（按节点能力位回退 panel 代理）；`EdgeInput` 加稳定伪部署 ID；桶缓存设置的存取；桶级清理接口；桶变私有时刷新 | `internal/panel/routing`、`internal/panel/edgecache`、`internal/panel/gate/edge.go`、`internal/panel/objectstorage`、`internal/panel/api` | 渲染：能力位有无、桶私有不渲染、伪部署 ID 在成员升级时不变；清理记录；跨租户 | M | 是 |
| **WP8 可观测和告警** | 集群状态轮询、告警规则、网关计数上报、节点页和存储页数据 | `internal/panel/objectstorage`、`internal/panel/alerts`、`internal/agent/configsrv`、proto 心跳字段 | 告警触发表驱动 | M | 是 |
| **WP9 控制台** | 存储页：集群向导（选节点、副本数）、成员表（角色、状态、占用）、加/摘/替换、迁移向导、桶的缓存设置和清理、公开桶 CDN 域名说明、节点页网关计数 | `web/`（先读 `skills/design-system`，对照同级页面和浏览器验证） | mock 和现有测试；e2e `web/e2e/storage.spec.ts` 加用例 | M | 是 |
| **WP10 混沌和真机脚本** | §8 的 T0 到 T15 的脚本、测量表、运行手册、把推算换成实测并更新本文 | `docs/`、`scripts/`（新） | 一次完整的 Vultr 跑 | M | 部分（脚本是，判读需人） |
| **WP11 事件通知清理（可选，第 4 期）** | VaultS3 桶事件 → panel → 清理指令，覆盖写即时失效；解决成员到 panel 的可达性（成员容器只能走公网 HTTPS）和令牌 | `internal/panel/objectstorage`、`internal/panel/edgecache` | 事件到清理指令的映射，去重，上限 | M | 视 G0 对事件行为的验证 |
| **WP12 线路 DNS（可选，第 4 期）** | `hostdns` 为 CDN 主机写服务商的线路记录（AliDNS/DNSPod/Cloudflare） | `internal/panel/hostdns`、`internal/panel/dnsprovider`（路径【待确认】） | 假 DNS 提供商 | M | 视服务商能力 |

**实现状态（2026-11-24，分支 `t3/storage-cluster`，未真机验证）：** WP2b（`objectstorage/cluster*.go`：文档 v3、成员创建、启动脚本集群分支、共享密钥封存和脱敏、`form`/`add`/`remove`/`replace`/`reconfigure`/`repair` 状态机、`NodeOffline`/`NodeReturned` 只改状态、对账读各成员的桶列表）、WP2c（`PUT .../storage/cluster`、`POST .../cluster/members/{member}/remove|replace`、`POST .../cluster/repair`、`View.cluster`、审计无密钥）、WP3（`core.StorageClusterMember`、`deploy` 给集群成员发布 9001、`eastwest` 的 slug 别名带额外端口）、WP4（`routing.Input.StorageMembers`/`NodeRegions`，同地域/其他地域两个子池按 10:1 加权）。**不在范围内：** WP6 迁移（已有的单节点存储保持原样，对它 `PUT .../storage/cluster` 返回 409）、proto 没有新增字段（`extra_ports` 和 `EdgeBackend.region` 已够用）。路由给 `weighted` 服务加了 `healthCheck: {}`，Traefik 3.5.4 是否按预期加载见 G0.8 第 8 条。

**WP6 实现状态（2026-11-24，分支 `t3/storage-migrate`，未真机验证）：** 路径 1 全部实现，路径 2（原地升级）没做。`objectstorage/migration.go`、`archive.go`、`mirror.go`；设计文档在 ARCHITECTURE.md“Migrating single-node storage into a cluster”，接口在 API.md 同名一节。与 §2.7 相比的决定：

- **新集群放在 `document.Migration` 里，不是 `d.Cluster`。** 切换前 `d.Cluster` 保持为 nil，所有“谁在服务”的代码（`primary()`、路由、网关成员、standby 故障转移）不用改；`storageSetup`（`ServiceID`、`Admin`、`Standbys`、`Cluster`）是切换要对调的单位，新集群、旧存储（存档）都是一个 `storageSetup`，`storageSetup.document` 给它们一个“自己的文档视图”，成员形成、探测、观察和 `PrepareRun` 的代码原样复用。
- **一个操作 `migrate`，四步：** `forming`（建成员、形成集群）→ `copying`（第 1 轮，全量）→ `diffing`（差量轮，一轮拷贝不超过 25 个对象且 64 MiB 就算“剩得很少”）→ `final`（切换前最后一轮，仍多于阈值就回到 `diffing`）→ 切换。差量轮用 `mirrorBucket`（`mirrorDiffer`，standby 播种那套拷贝，加了计数）；30 轮仍不收敛、或连续 3 次拷贝/切换失败则停在 `failed`，等所有者重试（再 POST 一次 `migrate`）或取消，旧存储始终没动。取消删除新成员。进度（步骤、第几轮、已拷贝对象和字节、本轮已扫描）每 3 秒写回文档，经 `View.cluster.migration` 给控制台。
- **切换在项目锁里、一个事务里换：** 先在新集群上给每个有效绑定发好新密钥（失败则什么都没改），再在一个事务里把域名行、`ServiceID`、管理员密钥、绑定密钥换过去并写下存档记录（含待吊销的旧密钥和待重启的应用）。**旧密钥的吊销和应用重启放在事务之后**（`drainArchive`，失败会一直重试到做完），而不是事务里：它们是对外部服务的调用，不能回滚。事务提交后域名已经指向新集群，所以旧密钥在旧源上到被吊销之间事实上已经没有流量；“最终差量之后、域名切走之前”旧源收到的写入由存档的 catch-up 拷贝补到集群（`mirrorStale`：集群没有的、或集群里是旧版本拷贝的；绝不覆盖集群自己写的对象）。
- **存档保留 7 天，对称的回滚。** `archiveRecord` 保存被换下的 `storageSetup`；`RollbackArchive` 把同一套拷贝反向跑一遍（集群到旧源，`kindRollback`），再用同一个 `switchStorage` 换回来，换下的集群成为新的存档（所以也能“再切回集群”）。`DeleteArchive`（输入项目名）和到期都删除存档的所有服务；回滚进行中到期不会删。回滚要等切换收尾（旧密钥吊销完、应用重启完、catch-up 完）。
- **删除不被镜像（两个方向都一样，和 standby 相同）：** 拷贝期间在旧存储上删除的对象会在集群里留着，切换后“复活”；切换后在集群上删除的对象回滚后会回到旧源。文档已写明；要做到删除也同步需要对目标做“只在目标有的 key”的有序归并，留到真机验证之后。
- **控制台：** 单节点存储的集群行出现“迁移到集群”（只有所有者），向导三步（节点——包含旧存储所在的节点，因为新成员用新的卷；副本数；确认——写明应用会重启、切换前签发的预签名 URL 会失效，需勾选确认）；迁移中显示四个阶段、本轮进度条、已拷贝文件数和字节、上一轮补拷了多少、取消按钮，失败时显示原因和“重试”；切换后显示存档（剩余时间、回滚、立即删除，都要输入项目名）。轮询迁移/回滚时 3 秒一次，视图保留旧数据，不整页刷新。
- **需要真机验证（G0.8 之后）：** 成员在旧源所在节点上并存（卷名不同）的资源占用；VaultS3 真实的 `ETag`/元数据在 `mirrorDiffer`/`mirrorStale` 里的比较（多段上传的 ETag）；10 GB 和 100 万小对象的耗时（T13）；`queueRestart` 在真实应用上的 403 窗口时长；旧 standby 在存档期间继续收旧主的推送；Podman 与 Docker 混合集群的迁移。

**WP8 实现状态（2026-11-24，分支 `t3/storage-observability`，未真机验证）：** ① 集群状态：reconcile 每 10 秒探测，每 30 秒从 leader（否则第一个应答的成员）读 `GET /api/v1/cluster/info`（5.0.16 `internal/api/system.go` 核对过：`objectBytes` 是逻辑大小、各节点只报同一个数，不能相加；每节点 `usage.bytes` 是物理占用，首次后台遍历前为空；`totals.vaultBytes` 只是已测量节点的和，所以只有每个可达成员都已测量时才算放大比，否则不显示），只存内存，进 `View.cluster` 和 `Manager.Health(org)`；② 告警六种（`storage_member_offline`/`no_quorum`/`no_leader`/`repair`/`disk`/`amplification`），都是组织级、不可按项目缩小，窗口即宽限期，没有多数派时不再报"没有 leader"（避免一个故障两条告警），磁盘阈值是成员文件系统的剩余百分比（上游在剩余 100 MiB 时才拒绝写入，默认 10% 留出提前量），放大比阈值是"超出副本数的百分比"，且对象不足 1 GiB 时不判断，默认关闭；③ 网关计数在 `Heartbeat.s3_gateway = 380`（每环境连接数、每成员 picks / 拨号失败 / 探测延迟 EWMA / 探测结论，累计自 agent 启动），panel 只保留每个节点当前连接的最新一份（60 秒无心跳即过期），存储页按项目自己的环境汇总，节点页显示每节点连接数；④ 边缘存储主机：现有每主机统计只有命中/未命中，所以 `EdgeCacheHost` 加了 `bytes`、`entries`、`storage`（380–382，由缓存索引在心跳时统计），存储页显示命中率、字节和条目数。**与本节设计的差别：** 节点页只显示聚合后的连接数、失败拨号数和离线成员数，不逐环境展开。**未验证：** 真实 5.0.16 集群上 `/cluster/info` 的 `usage` 何时可用（首次遍历耗时）、放大比的基线值（3 副本无 EC 时应接近 3）、网关计数在真机上的量级。

**依赖：** WP0 → WP5a、WP5b、WP7a（proto）；WP1 先于 WP2b；WP2a → WP2b → WP2c、WP6；WP3 → WP2b 的真机；WP4 依赖 WP2b 的成员列表；WP7a ∥ WP7b（WP7b 依赖 WP0）；WP8、WP9 在 API 定稿后；WP10 贯穿。**WP7a、WP7b 不依赖引擎集群，可以和 WP1、WP2 并行。**

## 8. 真机测试方案

**拓扑（Vultr，沿用上次的做法，规格 vc2-2c-4gb，约 $0.027/小时/台，上次的价格【待复核】）：**

- 控制节点放在第三个地域（如 ewr），避免 panel 在被测路径上。
- **nrt**：3 个工作节点（其中 1 个同时是入口）——集群成员；**sgp**：2 个工作节点（其中 1 个是入口）——应用节点和远端客户端；nrt、sgp 各 1 台压测客户端（可复用应用节点）。混合引擎：nrt 的 3 个成员里 2 个 Docker、1 个 Podman 6.2；一半节点有 runsc。
- 域名和证书沿用上次的做法（nip.io 自定义域名或真实域名，通配符证书），因为 T10 到 T12 需要真实 DNS。
- 工具：`warp`（MinIO 的 S3 压测，Apache-2.0，【待确认可在 Podman 节点用】）或 `s5cmd`、`aws-cli` 加 `hey`/`wrk` 做 GET；校验用 `sha256sum`。测完删除所有资源。预计 12 台约 8 小时，约 $3 到 $4。

| 编号 | 测试 | 方法 | 通过标准 / 记录 |
|---|---|---|---|
| **T0（G0）** | 引擎验证门（**不含 Berth 代码**，3 台节点上直接起 VaultS3 ≥5.0.16 的容器，Docker 和 Podman 各做，runc 和 runsc 各做） | G0.1 到 G0.7：跨成员密钥、预签名、桶策略和 CORS 一致；单节点转集群；`write_quorum` 语义；跨地域成员的写延迟和选举 | 全部通过才进入 §9 第 2 期；G0.1 或 G0.2 失败 = 方案 A 不成立 |
| T1 | **每节点吞吐** | 1 个成员 vs 3 个成员，对象 1 KB、1 MB、64 MB，PUT/GET 混合，并发 1、16、64；runc vs runsc；同时记录 CPU、内存（`anon` 而不是 `memory.current`，上游提醒）、磁盘 IO | 3 成员的 GET 总吞吐接近 3 倍单节点（不一定线性）；记录 runsc 的代价；2 vCPU 机器上瓶颈在哪（CPU、磁盘、网络） |
| T2 | **均衡** | 经内部网关和公网入口各压 5 分钟，读 `/metrics` 的每成员请求数 | 三个成员请求数偏差 < 30%；转发跳的比例（副本数 2 vs 3） |
| T3 | **kill -9 成员**（PUT 和 GET 负载中） | 对一个成员 `kill -9` 容器；脚本逐对象记录确认的 PUT | 应用可见错误率和持续时间（SDK 默认重试下应接近 0）；**零丢失已确认对象**；`repair` 耗时 |
| T4 | **整机断电**（Vultr 控制台强制关机） | 同 T3；观察 panel 摘除时间、2 分钟宽限 | 应用无感知时间；节点回来后自动追上 |
| T5 | **网络分区** | 在一个成员上 `tailscale down` 或 iptables 丢包 | 少数派拒写；多数派继续；愈合后无冲突；选举时间 |
| T6 | **多数派丢失** | 同时关 2 个成员 | 写被拒、读本节点数据；`no_quorum` 告警；恢复后无数据丢失 |
| T7 | **替换永久丢失的成员** | 关掉并删除一个成员节点，走"替换成员" | 全流程耗时与数据量的关系（每 GB）；`unrecoverable=0` |
| T8 | **加成员 3→5** | 一次加两个；期间持续压测 | 压测期间错误率；`repair` 耗时和对前台吞吐的影响 |
| T9 | **滚动升级引擎** | 5.0.16 → 之后的版本（或同版本重新部署）逐个成员，混合 Docker/Podman | 升级中应用错误率；每步等待时间 |
| T10 | **CDN 命中率和延迟** | 公开桶 1000 个 100 KB 到 5 MB 的对象，Zipf 访问；sgp 和 nrt 客户端各发；对比"绕过缓存直连成员"、"边缘 HIT"、"边缘 MISS" | HIT 比例；p50/p95 延迟；回源字节；缓存占用和淘汰；各入口独立缓存的冷启动成本（每个入口各回源一次） |
| T11 | **Range 和大对象** | 100 MB 视频的 `Range` 播放；> `max_object_mb` 的对象 | 第一版 Range 绕过（记录对成员的压力）；超限对象流式透传不入缓存；边缘节点 CPU 和带宽 |
| T12 | **就近入口** | 从 nrt、sgp 各自 `dig` CDN 主机名；有无线路解析各测一次 | 轮转 DNS 下的平均延迟 vs 理想就近；记录落到远端入口的比例 |
| T13 | **迁移** | 现有单源加 2 standby（10 GB，另一份 100 万个 1 KB 对象）迁到 3 成员集群；绑定应用 3 个副本；全程压测 | 逐对象校验和一致；切换窗口内应用的错误数和持续时间；旧预签名失效；回滚能否成功；路径 2 在 G0.4 通过时同测 |
| T14 | **拉伸集群** | 成员 nrt×2 + sgp×1，与 nrt×3 对比 | 写延迟增量；Raft 选举是否抖动；在 sgp 的应用读延迟 |
| T15 | **小 VPS 极限** | 2 vCPU/4 GB 的节点上同时跑成员加应用加边缘缓存，压测 30 分钟 | 内存余量、有无 OOM、磁盘写满前的 507 行为、告警触发 |

通过的底线（暂定，G0 之后调整）：T3、T4、T5 零丢失已确认对象；T13 零丢失；T0 全过。

## 9. 分期

| 期 | 内容 | 为什么先后 |
|---|---|---|
| **0** | WP10 的 T0（引擎验证门）；WP1（升级镜像） | 不改行为；先把"上游文档说的"换成"我们看到的"，决定整个方案走 A 还是 C |
| **1** | WP0、WP7a、WP7b（CDN 层）；WP10 的 T10 到 T12 | 不依赖集群，收益直接，风险最低；公开桶下载不再穿过 panel，且有缓存 |
| **2** | WP2a、WP2b、WP2c、WP3、WP4（集群，限同地域组，显式 beta 开关）；T3 到 T9 | 新建项目可以直接选集群；已有项目不变 |
| **3** | WP5a、WP5b（agent 网关和内部端点）、WP8、WP9；T1、T2、T15 | 应用就近访问；可观测和控制台 |
| **4** | WP6（迁移）、拉伸集群（T14）、WP11（事件清理）、WP12（线路 DNS）、Range 切片 | 最危险或最可选 |

## 10. 默认决定

| 问题 | 决定 | 理由 |
|---|---|---|
| 引擎 | 继续 VaultS3，集群用其原生 Raft；G0 失败再转 Garage | 保持授权模型，改动面最小 |
| 默认行为 | 不变：新建仍是单节点（可带 standby）；集群需显式选择，标 beta | 上游自己标 Beta；升级后零变化 |
| 成员数 | 3 或 5；2 用现有 standby；上限 5 | 奇数法定人数；Raft 提交代价 |
| 副本数 | `min(成员数, 3)`；可调 | 3 成员即每节点全量，读永远本地 |
| 新节点自动入群 | 不自动，界面提示一键扩容 | 成员变更涉及数据搬运和法定人数安全 |
| 成员永久丢失自动替换 | 不做，所有者确认 | 分区时自动 `leave` 活成员有风险 |
| 跨地域成员 | 默认拒绝，勾选"拉伸集群"才允许 | 每写一个到多数派的往返 |
| EC | 不启用 | 单盘 VPS 无保护且多 1.5 倍占用 |
| 应用内部端点 | 新增 `BERTH_S3_INTERNAL_ENDPOINT`，`BERTH_S3_ENDPOINT` 不变 | 预签名 URL 必须用公网主机名签 |
| 网关协议 | L4 转发 | 不碰 SigV4 载荷；升 L7 看 T3 |
| 公网路径 | Traefik 并池，按入口地域加权 | 不需要边缘改动，不依赖 DNS |
| 公开桶 | 边缘存储主机，旧入口回退 panel 代理 | 混合版本并存；panel 不再是下载路径上的瓶颈 |
| 存储主机缓存 | 默认 `ttl 60s + swr 300s`，不缓存 404，Range 第一版透传 | 避免"先读后写"缓存 404；Range 切片放第二版 |
| 覆盖写失效 | 不承诺即时；TTL + swr，清理接口；事件清理放第 4 期 | 写入不经过边缘 |
| 就近入口 | 第一版 DNS 轮转；线路解析第 4 期 | Berth 不做 GeoDNS |
| 配额 | 成员计入租户配额 | 和 standby 一致；界面写明 |
| 备份 | 外部 S3 目标副本继续，是集群之外的保险 | 异步副本窗口和多数派永久丢失 |
| 密钥 | 集群级，一把；不再有成员专属密钥（仅集群模式） | 负载均衡的前提 |

## 11. 未能验证的

- **VaultS3 集群的所有行为**都来自上游文档和 CHANGELOG（5.0.16），没有起过集群：IAM 密钥是否跨成员有效（G0.1，方案的前提）、写确认时的副本数（G0.3）、单节点转集群（G0.4）、事件通知在集群里由谁触发、Raft 传输层是否认证加密、`bootstrap` 在重启时的行为（重复 bootstrap 是否安全）。
- **Berth 钉死镜像的实际版本**：根据 fork 的 README 推测为 5.0.8 加 CORS 修复，没有对镜像跑过 `--version`。
- **所有延迟和吞吐数字**：同地域 1 ms、跨地域 70 ms、探测 6 秒摘除、故障转移时间线都是设计值或公网典型值，没有在 Berth 上测过。
- **gVisor 下 VaultS3 的 IO 性能**：未知，G0.6 和 T1 测。
- **Podman 下的混合集群**：成员发布端口和 east-west 别名在 Podman 上已有 CI，但"Raft 经 HAProxy 别名"没有测过。
- **Garage 和 RustFS 的结论**只来自它们的官方文档页（S3 兼容页、README），没有运行过；RustFS 分布式的成熟度在两份文档里说法冲突。
- **线路 DNS**（AliDNS/DNSPod/Cloudflare 负载均衡）的能力只是知识，没有查 API；`hostdns` 对这些服务商的接口是否支持线路记录没有核对。
- **边缘代理对大响应流式透传的 CPU 和吞吐**（T11 才会知道），2 vCPU 的入口能否兼做热门 CDN 节点。
- **本机环境**：这台机器没有 Docker，`docker` 标记的测试没有跑；本方案没有改任何产品代码，也没有运行测试。

## Contract changes requested

给 integrator（`AGENTS.md` 归属表）：

- `proto/agent/v1/agent.proto`（都是加法，旧 agent 忽略）：`EnvConfig.storage`（`EnvStorage{members[{addr,node_id,region}], gateway_port}`）；`Hello.s3_gateway`、`Hello.edge_storage`（能力位）；`EdgeHost.storage`（`{bucket, cache{mode,ttl,swr,negative_ttl,max_object_mb}, disk_share_mb}`）；心跳里的网关计数；`RunContainer.extra_ports` 无需新字段，只需 panel 对存储成员使用。
- `internal/core`：桶缓存设置类型（`StorageBucketCache`，随 `BucketSettings` 持久化在 `project_object_storage` 的文档 JSON 内，不需要迁移）；`Domain.StorageBucket` 无变更。
- `internal/panel/store/store.go`：**不需要新方法**（集群记录在现有文档里）。如实现中出现新的 OrgStore 方法，必须补 `crosstenant_test.go` 用例。
- `docs/`：API.md（`PUT .../storage/cluster`、成员 `replace|remove`、`repair`、`View.cluster`、桶 `cache` 设置和清理接口、`BERTH_S3_INTERNAL_ENDPOINT`）；ARCHITECTURE.md（"Project object storage" 加集群模式、§11 east-west 的存储成员额外端口、边缘存储主机）；PLATFORM-SERVICES.md（`BERTH_S3_*` 变量）；EDGE-CACHE.md（存储主机的例外条款）；GEO-ROUTING.md（存储端点和 CDN 主机的 DNS 说明）；`docs/proposals/README.md` 加一行。
- `AGENTS.md` 归属表没有列出 `internal/panel/objectstorage`、`internal/panel/storageproxy`、`internal/panel/edgecache`、`internal/panel/capabilities`、`internal/panel/config`，需要 integrator 指定归属后才能分包。`internal/agent/configsrv` 和 `internal/agent/edge` 归 agent-runtime，`internal/panel/routing` 归 orchestrator，`web/` 归 web，WP 的主要路径已按此对应。
- 取代 `t3/proposal-regional-services` 分支里 `regional-platform-services.md` 的 §2.4、§4 的 WP4a/WP4b/WP4c 和 WP8 的存储部分；那份方案里 `EnvStorage` 的"写端口加读端口"设计由本文的单一内部网关取代。
