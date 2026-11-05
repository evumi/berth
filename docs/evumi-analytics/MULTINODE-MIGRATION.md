# 手动部署的 Evumi 迁移到多节点模式（运行手册）

适用于以普通镜像手动部署、analytics 使用 evumi-v1 文件交接且 DuckDB 位于本地卷的 Evumi 0.2.21（生产项目
`prj_example1234567890` 就是这种形态）。目标是：app 使用租约 + 控制库副本、analytics 使用租约 + DuckDB 存放在
对象存储，二者都可以跨节点运行。全程只使用 Berth 和 Evumi 提供的 API 与迁移机制，不直接修改控制库。

每一步执行前，都要按「执行前核对」重新确认当前状态。下文的结论来自隔离环境中的演练（见文末），**生产数据
切换和故障注入需要另行确认后才能执行。**

## 0. 发布顺序

1. **Evumi 镜像**：升级使用 `templates.EvumiMultiNodeReleases` 中最新的版本，目前是 0.2.23（服务端代码与演练过的 0.2.22
   相同，只是 React SDK 的构建方式不同）。digest 固定在 `duckdb.ReleaseDigests`、`duckdb.InstanceAliasImages`、
   `duckdb.ReviewedLeaseImages`、`duckdb.HandoffImages` 和 `templates.EvumiMultiNodeReleases` 中：
   - 0.2.23（app）：`sha256:910a8541…ba9d2`
   - 0.2.23-object-storage（analytics）：`sha256:e8bf8f1f…65af`
   - 0.2.22：`sha256:a07686d7…184d`，0.2.22-object-storage：`sha256:467cd72c…9eb4`

   执行前确认 registry 中这些 tag 仍然指向这些 digest。
   0.2.22 和 0.2.23 的 evumi-v1 交接与 0.2.21 相同，所以单节点安装可以先升级到 0.2.23，再按本手册迁移。
2. **Berth 面板**：发布包含本分支的版本（v0.0.70 之后）。
3. **全部节点的 agent**：升级到同一版本。如果在线节点的 agent 未连接，或者不支持实例代理（v0.0.70 之前的版本），
   `app-seed`、`app-spread`、`analytics` 三步会返回 409，并给出不满足条件的节点数量（节点是平台级资源，不向组织所有者列出名称）。原因是旧 agent 会丢弃实例别名，
   这些节点上的请求无法到达租约持有者。

## 1. 执行前核对（只看配置状态，不看变量值）

| 项目 | 期望 |
|---|---|
| `GET …/evumi/adoption` | `identified`，或者 `pending` 且原因列表为空 |
| analytics 的 `ANALYTICS_DATA_DIR` | 正好等于卷的挂载路径 |
| analytics 镜像 | `duckdb.HandoffImages` 中的版本（0.2.21、0.2.22 或 0.2.23 的普通镜像）或它的 tag |
| `EVUMI_HANDOFF`、`EVUMI_HANDOFF_COMPATIBILITY`、`INTERNAL_API_SECRET` | 都是项目级变量，没有服务级覆盖 |
| `EVUMI_HANDOFF_BOOTSTRAP` | 未设置或为 0/1 |
| app | 副本数和卷记录在案（seed 步骤会改为 1 个副本并使用 recreate） |
| Redis | 开启持久化，并且有足够内存容纳写入屏障期间积压的事件（见第 5 步） |
| 节点 | `GET /nodes` 中所有在线节点都已连接，版本为第 0 节中的版本 |
| 每个团队的基线报表 | 固定一个时间窗口，导出总量和 page、channel、browser、country 维度的数据，切换后用来对比 |

## 2. 接管

`POST …/evumi/adoption`，请求体使用 GET 返回的服务和修改清单。接管只写配置，不部署，也不改动卷。

## 3. variables 步骤

`POST …/template/upgrade {"step":"variables","variables":{…}}` 写入以下变量：

- `EVUMI_S3_BUCKET`：建议使用专用 bucket。
- `EVUMI_S3_ENDPOINT`：只写主机名，不带协议，例如 `s3.acme.preview.example.com`。
- `EVUMI_S3_REGION`：默认 `auto`。
- `EVUMI_S3_PREFIX`：控制库副本的前缀，默认 `evumi`。
- `EVUMI_S3_ACCESS_KEY_ID`、`EVUMI_S3_SECRET_ACCESS_KEY`：只授权这个 bucket。

这一步只新增变量，不替换已有变量，也不部署。`EVUMI_OWNERSHIP` 不在这一步写入。

DuckDB 使用同一个 bucket 下的另一个前缀（例如 `evumi-duckdb`），Berth 会在后面追加 `/production`。
**不要和 `EVUMI_S3_PREFIX` 共用同一个前缀。**

## 4. app-seed 与 app-spread 步骤

1. `app-seed`：app 换成 0.2.22 镜像，保留卷，1 个副本，recreate。同一事务中写入 `EVUMI_OWNERSHIP=redis`。
   第一个租约持有者会从卷上的 SQLite 生成控制库副本（`CURRENT`）。
2. 等部署进入 live 状态后执行 `app-spread`：去掉卷，至少 2 个副本，蓝绿部署。app 看到的 `EVUMI_OWNERSHIP` 不是 `redis`
   （被删除，或者有服务级覆盖）时，这一步返回 409；没有卷又没有租约的 app 也不会被部署。

从 seed 上线开始，控制库（账号、团队、站点、设置）的权威副本就在对象存储里，卷上只保留 seed 时刻的快照。
**从 seed 到切换完成之间，冻结控制面的改动**（不新建团队或站点，不修改设置），这样回退时才不会丢失数据。

## 5. analytics 数据：Evumi 原生在线迁移

这一步在 app-spread 完成之后、analytics 步骤之前执行，以缩短写入屏障持续的时间。

1. **接收端**：新建一个临时镜像服务 `evumi-migrate-receiver`。
   - 镜像：与源端**同一版本**的 object-storage 镜像。源端是 0.2.21 时用 `sha256:aaac8dae…`，
     是 0.2.23 时用 `sha256:e8bf8f1f…`。
   - 入口：analytics。
   - 1 个副本，没有卷。
   - 服务级变量：
     - `DUCKDB_STORAGE=s3`
     - `DUCKDB_S3_BUCKET`、`DUCKDB_S3_ENDPOINT`、`DUCKDB_S3_REGION`、`DUCKDB_S3_ACCESS_KEY_ID`、`DUCKDB_S3_SECRET_ACCESS_KEY`
     - `DUCKDB_S3_PREFIX=<DuckDB 基础前缀>/production`
     - `EVUMI_HANDOFF=0`：覆盖项目级的 1。
     - `REDIS_URL`：同一个 Redis 的一个空闲库号，例如 `/9`。
     - `EVUMI_MIGRATION_MODE=receiver`
     - `EVUMI_MIGRATION_SECRET`：至少 32 个字符，与源端不同，也不能等于 `INTERNAL_API_SECRET`。

   app 的 `ANALYTICS_URL` 指向 analytics 服务，所以接收端不会收到业务流量。
2. **源端**：在 analytics 服务上设置服务级变量 `EVUMI_MIGRATION_MODE=source` 和 `EVUMI_MIGRATION_SECRET`，
   然后重新部署。部署走 evumi-v1 交接，仍然使用同一个卷，事件照常消费。
3. **中继的访问方式**：中继只接受 HTTPS 或回环地址。给两个服务各加一个临时域名（`POST …/domains`），
   `/migration` 同时要求 Bearer `INTERNAL_API_SECRET` 和各自的迁移令牌。迁移结束后删除这两个域名。
4. **中继**：在操作者的机器上，用镜像中的 `scripts/native-migrate.ts` 运行中继。
   - 配置文件权限设为 0600。
   - 显式列出所有团队 ID（最多 32 个）。
   - 期间流量不需要停。中断后用同一个配置和同一个迁移 ID 重新运行即可。
5. **写入屏障**：给 analytics 加服务级变量 `REDIS_URL`，指向**同一个 Redis 的空闲库号**（例如 `/15`），然后重新部署。
   - 源端不再消费，`/migration` 仍然可用，新事件积压在原来的队列中。
   - **不要把 `REDIS_URL` 设成无法连接的地址**：演练中，这样的源端无法正常退出，58 秒后被强制终止，
     卷的所有权停留在已经不存在的进程上，旧卷就无法再启动。
6. 用同一个配置再运行一次中继，然后按团队检查：
   1. 两端 `fingerprints` 返回的 cursor 相同，所有原生表的指纹也相同。
   2. 在同一个时间窗口内，源端和接收端的报表一致：总量，以及 page、channel、browser、country 维度。
   3. 接收端用这个 cursor 执行 `end`，然后源端执行 `end`。
7. 删除 analytics 上的三个服务级覆盖：`EVUMI_MIGRATION_MODE`、`EVUMI_MIGRATION_SECRET`、`REDIS_URL`。
   正在运行的源端不受影响；下一次部署使用干净的变量。
8. 删除接收端服务（数据已经在前缀中）和两个临时域名。

## 6. analytics 步骤

`POST …/template/upgrade`，请求体：

```json
{"step":"analytics","analytics":{"bucket":"…","endpoint":"…","region":"…","prefix":"<DuckDB 基础前缀，不带 /production>","confirm_migrated":true}}
```

- 服务级 `DUCKDB_S3_*` 凭据会从项目的 `EVUMI_S3_*` 复制过来。
- analytics 切换到 0.2.22-object-storage，至少 2 个副本，蓝绿部署，去掉卷。
- 新实例打开前缀，并从积压的队列开始消费。
- 旧实例停止时卷保持原样，属于干净的空闲状态。
- 执行前 Berth 会检查 analytics 看到的租约设置：`EVUMI_OWNERSHIP=redis`、合法的 `EVUMI_HANDOFF_COMPATIBILITY`、
  至少 32 个字符的 `INTERNAL_API_SECRET`，并且没有 `EVUMI_MIGRATION_MODE` 或 `EVUMI_HANDOFF_HOST`。缺少任何一项都返回 409
  并列出键名，不会提交配置。

**切换后核对**：

- 按团队重新导出同一时间窗口的报表，结果应该与屏障时刻完全一致。
- 屏障之后发送的事件全部计入，每个只计一次。
- 两个副本返回的结果相同。
- 保留旧卷，不要删除。

## 7. redis 步骤（可选）

把 Redis 扩到 3 个成员。这样被隔离的主节点会拒绝写入，持有者在网络分区中不会出现双写。

## 8. 回退

| 回退时间点 | 做法 | 数据影响 |
|---|---|---|
| seed 部署没有上线（没有租约持有者打开过） | 删除 `EVUMI_OWNERSHIP`，把 app 换回原镜像并恢复副本数 | 无 |
| seed 上线之后 | app 回到卷：同上 | 控制面在 seed 之后的改动会丢失（演练已证实：卷上只有 seed 时刻的状态）。第 4 步的冻结就是为了让这一项为零 |
| analytics 切换之后 | **不要直接启动旧卷**。演练中，切换后写入的 277 个事件在旧卷上全部丢失。应该反向原生迁移：<br>1. 停止租约 analytics，作为写入屏障。<br>2. 临时服务以与租约 analytics 同版本的 object-storage 镜像、单写入者模式在前缀上作为源端。<br>3. 新卷上同版本的普通镜像服务作为接收端。<br>4. 核对指纹后执行 `end`。<br>5. 让 app 的 `ANALYTICS_URL` 指向恢复后的服务。 | 演练中无丢失：恢复后的报表与租约 analytics 完全一致 |

Berth 目前没有「租约 analytics 退回 evumi-v1 卷」的升级步骤：analytics 服务的 DuckDB 配置不能反向修改。
所以第三行的最后一步需要用新服务承接，并删除租约 analytics。这一步只演练了数据路径，没有在 Berth 中演练。

## 演练记录（隔离环境，2026-11-06）

演练使用从 tag 构建的 0.2.21、0.2.22 及它们的 object-storage 镜像，配合 VaultS3 和 Redis 7.4.6。每个实例
都使用 Berth 的实例别名，别名只由该实例自己的 HAProxy 提供，HAProxy 配置与 Berth 相同。

- **多节点故障**：
  - 直接杀掉持有者（SIGKILL）后，app 租约在 15.4 秒后被接管，analytics 在 15.2 秒后被接管。
  - Redis 主节点宕机后，提升了副本。
  - 两个持有者在与 Redis 分区后都自行隔离并退出。
  - 计划内停止后，0.6 秒完成接管。
  - 600 个事件每个只计一次，控制面写入没有丢失。
  - 租约中只公布实例别名，不公布容器地址。
- **seed 与 spread**：
  - seed 保留了卷上的数据，成为持有者，并发布了 `CURRENT`。
  - spread 之后，seed 期间的写入仍然保留。
  - 没有副本指针、本地文件或 bootstrap 时，空启动会被拒绝，不会创建数据库。
- **迁移**：
  - 两个团队，迁移全程有流量写入。
  - 在屏障时刻，两端的 cursor 和 25 张原生表的指纹都一致，各团队报表也完全一致。
  - 切换后每个事件只计一次，两个租约副本的结果一致。
  - 反向迁移后的报表与租约 analytics 完全一致。

演练使用的是本地构建的镜像，digest 与发布的镜像不同。代码相同（0.2.21 → 0.2.22 只差 #24），
但发布镜像本身没有经过演练。
