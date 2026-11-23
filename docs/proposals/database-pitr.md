# 方案：数据库时间点恢复（PITR）

> 状态：第一期（1a、1b、1c：PostgreSQL 基础备份、WAL 持续归档、恢复到任意时刻）已在 `feat/database-pitr` 实现，待在真实主机上验证；MySQL（第二期）、恢复演练和 MongoDB（第三期）未做。实现与方案的差异见文末"实现状态"。事实截至 2026-11-18，代码引用对应当时的 `main`。
> 【待验证】表示实现前需要在 PostgreSQL 15 到 18 上实测确认。

## 结论先行

- **第一期只做 PostgreSQL。** 它用得最多，物理备份加 WAL 归档的机制最成熟，现有的多副本实现也已经用上了 `pg_basebackup` 和流复制。MySQL 第二期，MongoDB 第三期，Redis 和 libSQL 不做。
- **归档由 agent 做，不在数据库容器里做。** 数据库跑的是官方镜像，里面没有上传 S3 的工具，也不该把对象存储的密钥放进租户容器。agent 以复制协议连到数据库，像一个只收不放的备库那样持续接收 WAL，压缩后上传。镜像不用改。
- **基础备份复用现有的备份通道。** 在数据库容器里执行 `pg_basebackup` 输出 tar 流，接到现有的"压缩后分片上传"管道上，和今天的 `pg_dump` 走同一段代码。
- **恢复永远是"恢复成一个新的数据库服务"，不覆盖原库。** 用户确认新库的数据是对的，再把应用的连接切过去。覆盖原库是不可逆的，放错时间点就没有回头路。
- **目标：** 默认可恢复到过去 7 天内的任意时刻，最新可恢复点落后当前不超过约 1 分钟。
- **一个顺带发现的问题：现有备份没有任何加密。** 既没有客户端加密，也没有服务端加密选项（`internal/agent/backup/backup.go:290`）。WAL 归档会让存在对象存储里的数据更多更全。建议单独立项，给备份和归档统一加上。

## 1. 现状

| 项 | 事实 | 位置 |
|---|---|---|
| 支持的引擎 | postgres、mysql、redis、mongodb、libsql。镜像是官方上游镜像，PostgreSQL 15 到 18 的 `-alpine` | `internal/panel/databases/databases.go:51`、`internal/panel/databases/catalog.go:43` |
| 启动方式 | 一段固定的脚本，角色和主机名通过 `BERTH_*` 环境变量传入 | `internal/panel/databases/cluster.go:280`、`:426` |
| 数据 | 每个成员一个命名卷 | `internal/panel/databases/cluster.go:147` |
| 现有备份 | 每个数据库一个计划，最多每小时一次。定时备份只覆盖生产环境 | `internal/panel/backups/backups.go:529` |
| 备份怎么做 | agent 用 moby exec 在数据库容器里跑 `pg_dump` 等，输出经 gzip 分片上传。没有边车容器 | `internal/agent/backup/backup.go:99`、`:321` |
| 备份目标 | 每个组织一个 S3 兼容目标，密钥封存。随 `RunBackup` 经 mTLS 下发给 agent | `internal/panel/store/data.go:13`、`proto/agent/v1/agent.proto:1356` |
| 保留 | 按份数或天数，默认 14 天 | `internal/panel/backups/backups.go:440` |
| 加密 | 没有 | `internal/agent/backup/backup.go:290` |
| 恢复 | 没有恢复接口，也没有下载接口。`RestoreHint` 里的手动命令没有任何调用方，界面只显示静态步骤 | `internal/panel/databases/databases.go:1207` |
| 数据库导入 | 只接受上传文件或 URL，在主库里重放逻辑转储。不处理 WAL 和物理备份 | `internal/panel/dbimport/manager.go:289` |
| PostgreSQL 复制 | 新成员在自己的容器里跑 `pg_basebackup -X stream`。服务端参数已有 `max_wal_senders=16`、`wal_keep_size=1024`，`pg_hba` 已允许复制连接 | `internal/panel/databases/cluster.go:300`、`:317`、`:282` |
| 归档相关 | `archive_mode`、`archive_command`、`restore_command`、`recovery_target_time` 在仓库里都没有出现 | — |
| 一次性任务容器 | 不能挂卷 | `internal/agent/docker/job.go:68` |
| 卷导入 | `ImportVolume` 能从 tar 流建一个全新的卷，拒绝已存在的卷 | `internal/agent/volcopy/transfer.go:100` |
| 从快照建新库 | 不存在。新数据库只能从 `databases.Manager.Create` 创建空库 | `internal/panel/databases/databases.go:495` |
| MySQL | 已开 GTID。binlog 没有显式配置，靠 MySQL 8 的默认值 | `internal/panel/databases/cluster.go:345` |
| MongoDB | 单成员也以副本集方式运行，所以有 oplog | `internal/panel/databases/cluster.go:388` |

## 2. PostgreSQL 设计

### 2.1 总览

```
数据库容器（官方镜像，不改）                    agent（数据库主库所在节点）               对象存储
┌──────────────────────┐   复制协议    ┌──────────────────────────┐
│ postgres 主库        │──────────────▶│ WAL 接收器               │──▶ wal/<时间线>/<段>.gz
│  物理复制槽 berth_pitr│               │ （进程内，等价 pg_receivewal）│
│                      │   moby exec   │                          │
│ pg_basebackup → 标准输出│─────────────▶│ 现有的 gzip + 分片上传管道 │──▶ base/<时间>/base.tar.gz
└──────────────────────┘               └──────────────────────────┘
```

### 2.2 持续归档 WAL

- agent 用数据库自己的超级用户凭据，以复制模式连到主库容器（`pgx` 已经在依赖里；复制协议可以用 `jackc/pglogrepl`，MIT 许可，或直接在 `pgconn` 上实现）。
- 建一个**物理复制槽** `berth_pitr`。有了槽，agent 重启或短暂断开期间主库会保留 WAL，重连后从断点继续，不丢段。
- 收到的 WAL 按 16 MB 的段切分，文件名和 PostgreSQL 自己的一致。写满一段就 gzip 上传。时间线历史文件一并上传。
- **当前未写满的段每 60 秒上传一次**（覆盖同一个 `.partial` 对象，内容没变就跳过）。这决定了"最新可恢复点落后约 1 分钟"。写入很少的库不会因为一段迟迟写不满而长时间没有归档。
- agent 定期向 panel 上报：已归档到的位置、对应的时间、落后主库多少字节。

**保护主库磁盘：** 复制槽会让主库在归档停滞时一直攒 WAL，直到磁盘写满。启动参数里加 `max_slot_wal_keep_size`（建议默认 4 GB，按卷大小调）。超过后 PostgreSQL 会作废这个槽，数据库本身继续正常运行，代价是归档出现缺口。缺口的处理见 2.6。这是有意的取舍：宁可丢一段可恢复窗口，也不能让归档故障拖垮线上库。

### 2.3 基础备份

- 新的备份类型，和现有逻辑转储并存。在数据库容器里执行（argv，不经 shell）：

  `pg_basebackup -D - -Ft -X fetch -c fast -U <用户> -w`

  tar 流从标准输出出来，接现有的 gzip 和分片上传。`-X fetch` 让这份备份自带恢复到一致状态所需的 WAL，不依赖归档也能单独恢复【待验证：输出到标准输出时各版本对 `backup_manifest` 的处理】。
- 有备库时在备库上做，不给主库加压，和今天选转储实例的规则一致（`liveInstance`）。
- 默认每天一次。开启 PITR 时立即做第一份。
- 自定义镜像里没有 `pg_basebackup` 时，第一份基础备份就会失败，PITR 保持关闭，并给出明确的原因。

### 2.4 对象布局和保留

```
[<前缀>/]<组织>/<服务>/<环境>/pitr/base/<开始时间>/base.tar.gz
[<前缀>/]<组织>/<服务>/<环境>/pitr/base/<开始时间>/meta.json     起止 LSN、时间线、版本
[<前缀>/]<组织>/<服务>/<环境>/pitr/wal/<时间线>/<段名>.gz
```

- 用户只配一个数：**可恢复窗口**，默认 7 天，上限由平台管理员定。
- 清理规则：保留"开始时间早于窗口起点的最新一份基础备份"以及它之后的所有基础备份和 WAL。再早的全部删掉。
- 存储用量 ≈ 窗口内的基础备份份数 × 库大小 + 窗口内产生的 WAL 总量。界面上显示实际占用，写入量大的库 WAL 可能远大于库本身。

### 2.5 恢复到某个时刻

接口：`POST .../services/{service}/pitr/restore`，参数是目标时间和新服务的名字。只有所有者能调用，写审计。

1. **检查：** 目标时间必须落在可恢复范围内（最早一份基础备份的结束时间，到最新归档时间），并且中间没有缺口。
2. **建新服务：** 同项目、同引擎版本、单成员，生成新的凭据和新的卷。它是一个普通的数据库服务，恢复完成后和别的库没有区别。
3. **准备数据卷：** agent 从对象存储取"目标时间之前最近的一份基础备份"，解压后写入新卷；再取这份备份结束位置到目标时间之间需要的 WAL 段，放在卷里的 `berth-restore/wal/` 下。复用 `ImportVolume`"从流建全新卷"的能力。对象存储的密钥始终只在 agent 手里。
4. **启动恢复：** 新成员以恢复模式启动。这是成员脚本里新增的一个固定分支，由环境变量触发：
   - 写 `recovery.signal`。
   - `restore_command` 是固定的本地拷贝：从 `berth-restore/wal/` 拷到 `%p`。
   - `recovery_target_time` 取自环境变量。panel 严格校验它是规范的 UTC 时间戳，脚本里不拼接任何用户可控的字符串（硬性规则 1）。
   - `recovery_target_action = promote`。
5. **收尾：** PostgreSQL 重放到目标时间后自动提升为可写。panel 通过 `dbcontrol` 确认已退出恢复状态，然后：
   - **重设密码。** 恢复出来的数据里角色的密码是原库的。用容器内的本地连接把它们改成新服务的凭据。
   - 删除 `berth-restore/`。
   - 新库开启自己的归档（独立的前缀和新的时间线，不会和原库的归档混在一起）。
6. **交给用户：** 新库出现在项目里，状态是"从 X 库恢复到 T"。用户检查数据，然后把应用关联的数据库换成新库（现有的服务关联功能），原库保留到用户自己删除。

**不提供"原地覆盖恢复"。** 需要时的做法是恢复成新库再切换，效果相同，而且每一步都能退回去。

**恢复耗时：** 下载基础备份 + 重放 WAL。基础备份每天一份时，最多重放一天的 WAL。界面显示进度（已下载、已重放到的时间）。

### 2.6 归档缺口

以下情况会让归档不连续：

- 复制槽因超过 `max_slot_wal_keep_size` 被作废（归档长时间停滞）。
- 多副本数据库发生主从切换。物理复制槽不会跟到新主库。agent 需要连到新主库重新建槽，从已归档位置接着收。新主库上那段 WAL 如果已经被回收，就接不上。现有的 `wal_keep_size=1024` 提供了大约 1 GB 的缓冲，多数切换能接上。

处理方式统一：

1. 记录缺口的起止时间。可恢复范围因此分成不相连的几段，界面如实显示，缺口内的时间点不能选。
2. 立即做一份新的基础备份，从这一刻起重新连续。
3. 触发告警。

### 2.7 监控和告警

- 数据库的备份页显示：PITR 是否开启、可恢复范围（最早到最新，中间有缺口就分段显示）、归档落后量、存储占用、最近的基础备份。
- 新告警类型 `pitr_lag`：归档落后超过阈值（默认 15 分钟）或出现缺口。走现有的告警规则和通知渠道。
- 基础备份失败沿用现有的 `BackupFailed` 通知。

### 2.8 恢复演练（第一期之后）

备份只有恢复过才算数。可以加一个定期任务：自动把最新的可恢复点恢复成一个临时库，跑一条健康查询，记录结果后销毁。控制面的灾备已经有"恢复验证"的先例。放在第一期之后，因为它就是 2.5 的流程加一个调度。

## 3. 其他引擎

| 引擎 | 计划 | 做法 | 主要问题 |
|---|---|---|---|
| MySQL | 第二期 | 基础备份用现有的 `mysqldump --single-transaction`（已开 GTID）。binlog 由 agent 通过复制协议持续接收并上传。恢复时先导入转储，再重放 binlog 到目标时间 | 现有依赖 `go-sql-driver/mysql` 不支持复制协议，需要引入 `go-mysql`（MIT）；重放要把 `mysqlbinlog` 的输出接到 `mysql` 的输入，由 agent 在两个 exec 之间接管道，不经 shell；binlog 的保留期今天没有显式配置 |
| MongoDB | 第三期 | `mongodump --oplog` 加持续拉取 oplog，恢复用 `mongorestore --oplogReplay --oplogLimit` | oplog 大小今天没有配置，写入量大时可能在两次拉取之间被覆盖 |
| Redis / Valkey | 不做 | — | 缓存和队列场景对 PITR 的需求弱。现有的 RDB 备份够用 |
| libSQL / D2 | 不做 | — | 没有等价的归档机制可以从外部接管【待验证上游的 bottomless 复制是否适用】 |

## 4. 安全

- 对象存储的密钥只存在于 panel（封存）和 agent（内存）。数据库容器里没有。
- 归档和恢复的所有命令都是固定的 argv 或固定脚本，用户可控的只有目标时间（严格校验后经环境变量传入）和新服务的名字（走现有的服务名校验）。
- 恢复接口只对所有者开放。恢复出的新库包含历史数据，等同于读取整个数据库。
- 跨组织：对象键带组织 ID，恢复接口通过 `OrgStore` 加载源服务，别的组织的服务 ID 返回"未找到"。
- 出站地址检查沿用备份现有的 `netguard`，不新增例外。
- agent 的日志脱敏规则（硬性规则 5）覆盖归档器的日志。
- 加密：见"结论先行"里的发现，单独立项。

## 5. 失效情况

| 情况 | 行为 |
|---|---|
| 对象存储不可达 | WAL 在主库上积压，到 `max_slot_wal_keep_size` 为止。恢复后自动补传。超限则出现缺口，按 2.6 处理 |
| agent 重启或升级 | 从复制槽记录的位置继续，不丢 WAL |
| panel 宕机 | 归档由 agent 独立进行，不中断。只是状态上报和清理暂停 |
| 主从切换 | 归档器跟到新主库，尽量接上。接不上按 2.6 处理 |
| 数据库迁到别的节点 | 旧节点的归档器停止，新节点的启动，从已归档位置接着收 |
| 恢复过程中失败 | 新服务标记为失败并保留日志，可以删除后重试。原库全程不受影响 |
| 数据库大版本升级 | 物理备份不跨大版本。升级后立即做新的基础备份，旧窗口只能恢复成旧版本的库 |

## 6. 改动范围

| 路径 | 归属 | 改动 |
|---|---|---|
| `proto/` | integrator | 开始和停止归档、归档状态上报、基础备份、恢复时准备数据卷 |
| `internal/core` | integrator | PITR 配置和状态类型 |
| `internal/panel/store/store.go` | integrator | PITR 配置、基础备份记录、归档状态和缺口的存取 |
| `internal/panel/store/sqlite` | panel-core | 迁移、实现、跨租户测试 |
| `internal/panel/api` | panel-core | 开关、状态、恢复接口 |
| `internal/panel/databases` | orchestrator | 成员脚本的恢复分支、`max_slot_wal_keep_size`、从恢复创建新服务 |
| `internal/panel/deploy`、`internal/panel/agentsrv` | orchestrator | 恢复流程的编排、归档器跟随主库 |
| `internal/agent/backup`、`dbcontrol`、`volcopy` | agent-runtime | WAL 接收器、基础备份、恢复卷的准备、重设密码 |
| `internal/panel/backups`、`internal/panel/alerts` | 归属表里没有列 | 保留和清理、新告警类型 |
| `web/` | web | 备份页的 PITR 区域、选时间点、进度 |
| `docs/ARCHITECTURE.md`、`API.md`、`RECOVERY.md` | integrator | 随实现更新 |

## 7. 分期和工作量

| 期 | 内容 | 工作量 |
|---|---|---|
| 1a | PostgreSQL 基础备份（新备份类型），以及"从基础备份恢复成新库"（只到备份时刻）。单独就有用：今天连逻辑备份都没有自动恢复 | M |
| 1b | WAL 持续归档、复制槽保护、保留和清理、状态上报 | L |
| 1c | 恢复到任意时刻、缺口处理、告警、界面 | M |
| 2 | MySQL | L |
| 3 | 恢复演练、MongoDB | M + M |

## 8. 默认决定

以下取舍已按推荐方案定下，不需要逐条确认。不同意哪一条，直接说：现在还在方案阶段，改起来成本很低。

1. **只做"恢复成新库"，不做原地覆盖。**
2. **默认值：** 可恢复窗口 7 天，基础备份每天一次，最新可恢复点落后约 1 分钟。窗口可以按数据库调整。
3. **归档长时间故障时，牺牲可恢复窗口来保住线上库**（`max_slot_wal_keep_size`）。出现缺口后自动补一份基础备份并告警。
4. **备份和归档的加密不并入本方案，单独立项。** 它同样影响现有的逻辑备份，是一个已经存在的问题，不应该被 PITR 的排期绑住。建议它的优先级不低于 PITR。

## 9. 实现状态（第一期）

文档：`docs/ARCHITECTURE.md` "Database point-in-time recovery"，`docs/API.md` "Point-in-time recovery"。

按章节：

- **2.2 持续归档**：按方案实现，用 `pgconn` 直接说复制协议（没有引入 `pglogrepl`）。差异：归档器每 30 秒提交一个很小的心跳事务（`pg_current_xact_id()`），原因是"目标时间之后必须有一个更晚的提交记录，PostgreSQL 才肯完成恢复"，没有它，"最新可恢复点"只能估计；现在它是精确的。流式接收永远从段边界开始（物理槽新建时从槽的 `restart_lsn` 所在段开始）。`max_slot_wal_keep_size=4096`（4 GB）写进成员脚本；旧容器里是 `-1` 时归档器拒绝建槽并提示重新部署。
- **2.3 基础备份**：按方案（`pg_basebackup -D - -Ft -X fetch -c fast -w`，另加 `--no-manifest -v`），有备库在备库上做。起止 LSN 取自 `backup_label` 和 `-v` 的输出，WAL 段大小取自备份里的 `pg_wal/`。没有 `pg_basebackup` 时第一份基础备份失败并给出原因，开关保持打开，状态显示失败的备份（方案写的是"PITR 保持关闭"；现在归档已经在跑，所以保持开启并把失败记在备份记录里和 `backup.failed` 通知里）。默认每天一份。
- **2.4 对象布局和保留**：布局按方案（`pitr/base/<时间>/base.tar.gz|meta.json`，`pitr/wal/<时间线>/<段>.gz|.partial.gz`，历史文件 `pitr/wal/<时间线>/<时间线>.history`）。窗口默认 7 天，上限 `--pitr-max-window-days`（默认 30）。保留规则如方案；"落后于基础备份开始时间的 WAL"用对象存储里的最后修改时间判断（留 10 分钟余量）。界面和接口显示实际占用（每小时测量一次）。
- **2.5 恢复**：按方案，只恢复成新服务。差异：(1) 目标检查用"可恢复范围"（见 2.6）；(2) 新库的数据卷由 agent 直接在对象存储和卷之间构建（复用卷导入的路径），WAL 取"基础备份开始之后存下的所有段"，PostgreSQL 自己在目标处停下，所以恢复要下载这之后的全部 WAL（每天一份基础备份时最多一天）；(3) 其他角色（应用隔离角色）的密码仍是原库的，只有服务自己的角色被重设；(4) 恢复成功后，新库在自己的前缀下自动开启归档（源库开着的话）；(5) 界面进度只有阶段和已重放到的时间，没有下载字节数。
- **2.6 归档缺口**：按方案：槽失效或接不上新主库时记录缺口、立即做新的基础备份、通知。主从切换时归档器跟到新主库（面板每分钟让它跟随当前主库，并停掉旧节点上的）；新主库上没有这段 WAL 就是一个缺口。时间线切换（提升后）会沿用新时间线继续归档并上传历史文件，**这一条只在代码和协议层面做了，没有在本地验证主从切换**，要在真实多成员数据库上验证。
- **2.7 监控和告警**：状态接口显示是否开启、可恢复范围（缺口分段）、归档落后量（字节和秒）、存储占用、最近的基础备份、恢复记录。告警实现为通知事件 `database.pitr_lag`（落后超过 15 分钟、归档不上报、出现缺口，恢复后发 resolved），走现有通知渠道；**没有**做成可配置的告警规则（阈值固定在代码里），这是对方案的收窄。
- **2.8 恢复演练**：未做（方案本来就排在第一期之后）。
- **第 3 节 其他引擎**：未做。MySQL 是第二期，需要引入 `go-mysql` 复制协议，下一步。
- **第 4 节 安全**：按方案。另：所有 PITR 命令只对 Berth 管理的、运行中的容器执行；归档/恢复命令的 argv 固定；恢复目标时间在 panel 校验、agent 校验、成员脚本里再校验一次；新密码用标准输入传给 `psql`；恢复与启用接口只对所有者开放，基础备份对成员开放。
- **第 5 节 失效情况**：对象存储不可达（重试，不丢；超限形成缺口）、agent 重启（面板每分钟 `ensure`，带恢复位置）、panel 宕机（归档不中断）、迁移节点（面板在新节点上启动归档器、停旧的）、恢复中途失败（标记失败并保留新服务）、大版本升级（**未处理**：升级后需要手动做一份新的基础备份，旧窗口只能恢复成旧版本）。
- **第 6 节 改动范围**：`proto/`（4 个命令，`database_pitr` 能力位）、`internal/panel/store`（4 张表，迁移 0095）、`internal/agent/pitr`（新包，没有改 `dbcontrol`/`volcopy` 的代码，`volcopy.Runner.Import` 原样复用）、`internal/panel/backups`（PITR 管理器）、`internal/panel/databases`（成员脚本）、`internal/panel/api`、`cli/catalog`、`internal/panel/notify`（`database.pitr_lag`）。`web/`：备份页的 PITR 区域。
- **第 8 节 默认决定**：1-4 全部按方案；加密仍未做。

下一步：MySQL（binlog）、主从切换与时间线跟随的真实主机验证、大版本升级后自动做基础备份、恢复演练、把 `database.pitr_lag` 做成告警规则、对象存储端加密。
