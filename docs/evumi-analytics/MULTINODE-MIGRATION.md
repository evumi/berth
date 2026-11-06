# 手动部署的 Evumi 迁移到多节点模式（运行手册）

适用于以普通镜像手动部署、analytics 使用文件交接（`handoff-v1`，原 evumi-v1）且 DuckDB 位于本地卷的 Evumi
（生产项目 `prj_example1234567890` 就是这种形态）。目标是：app 使用租约 + 控制库副本、analytics 使用租约 +
DuckDB 存放在对象存储（`lease-v1`），二者都可以跨节点运行。

Berth 不再有 Evumi 专用的接管和升级接口：每一步都是普通的服务 PATCH 和变量 API，Berth 只按 DuckDB 写入协议
校验（docs/API.md「DuckDB writer protocols」）。Evumi 自己的协议设置（`EVUMI_OWNERSHIP`、
`EVUMI_HANDOFF_COMPATIBILITY`、`INTERNAL_API_SECRET` 等）由 Evumi 在启动时校验，缺失时必须拒绝启动；Berth 不读取它们。
全程不直接修改控制库。

每一步执行前，都要按「执行前核对」重新确认当前状态。下文的结论来自隔离环境中的演练（见文末），**生产数据
切换和故障注入需要另行确认后才能执行。**

## 0. 发布顺序

1. **Evumi 0.2.24**：
   - object-storage 镜像带 `LABEL dev.berth.duckdb.writer="handoff-v1,lease-v1"`，普通镜像带 `handoff-v1`
     （普通镜像没有 object storage 扩展，不能声明 `lease-v1`）。
   - analytics 读取 `DUCKDB_DATA_DIR`，未设置时回退到 `ANALYTICS_DATA_DIR`。
   - 租约公布的地址读取 `BERTH_INSTANCE_HOST`，未设置时回退到 `EVUMI_HANDOFF_HOST`。
2. **Berth 面板**：发布包含 DuckDB 写入协议的版本。`catalog/evumi.yaml` 仍固定 0.2.12 digest（早于标签，按
   `duckdb/legacy.go` 的冻结列表信任）；有了带标签的 0.2.24 digest 后再单独替换。
3. **全部节点的 agent**：升级到同一版本。旧 agent 不声明 `duckdb_writer_check`，面板不会把带 `writer` 的容器发给它，
   部署会失败并提示升级 agent。

升级 Berth 本身不改变已有服务：没有 DuckDB 配置的普通镜像服务照旧部署；按 0.2.10–0.2.23 审核 digest 运行的
`handoff`/租约服务由迁移 0066 记录写入协议，下次部署照常重叠。

给已运行的服务挂上 `writer` 后，第一次部署会先停旧实例再启动新实例（短暂中断一次），之后的部署才按协议重叠交接。
这是必需的：普通模式运行的旧实例不参与交接（Evumi 只在 `EVUMI_HANDOFF=1` 时启用），而 Evumi 的第一次交接部署本身也要求
`EVUMI_HANDOFF_BOOTSTRAP=1` 且旧写入者已停止。Berth 会把协议写进 `DUCKDB_WRITER`；Evumi 0.2.24 发现它与
`EVUMI_HANDOFF`/`EVUMI_OWNERSHIP` 不一致时拒绝启动，不会以第二个写入者运行。建议在低峰期执行，并按 digest 固定镜像。

## 1. 执行前核对（只看配置状态，不看变量值）

| 项目 | 期望 |
|---|---|
| analytics 镜像 | 0.2.24 普通镜像（或 object-storage 镜像），`docker inspect` 能看到 `dev.berth.duckdb.writer` 标签 |
| analytics 的 `DUCKDB_DATA_DIR` | 正好等于卷的挂载路径（没有就先作为服务变量设置） |
| `EVUMI_HANDOFF`、`EVUMI_HANDOFF_COMPATIBILITY`、`INTERNAL_API_SECRET` | 都是项目级变量，没有服务级覆盖 |
| app | 副本数和卷记录在案 |
| Redis | 开启持久化，并且有足够内存容纳写入屏障期间积压的事件（见第 5 步） |
| 节点 | `GET /nodes` 中所有在线节点都已连接，版本为第 0 节中的版本 |
| 每个团队的基线报表 | 固定一个时间窗口，导出总量和 page、channel、browser、country 维度的数据，切换后用来对比 |

## 2. 声明 analytics 的 DuckDB

`PATCH /services/{analytics}`：

```json
{"duckdb":{"mount_path":"<卷的挂载路径>","storage":"local","writer":"handoff-v1"},
 "replicas":1,"volume_overlap":true,"strategy":"bluegreen","health":{"path":"/_evumi/ready"},"stop_grace_seconds":60}
```

服务已经部署过，所以 Berth 会核对：挂载路径上已有卷、`DUCKDB_DATA_DIR` 已设置，且 Berth 将注入的值与服务现在的值一致；
不一致时返回 422 并列出键名。这一步只写配置，不部署，也不改动卷。

## 3. 对象存储变量

用变量 API 新增 app 的 Litestream 变量（`EVUMI_S3_BUCKET`、`EVUMI_S3_ENDPOINT`、`EVUMI_S3_REGION`、`EVUMI_S3_PREFIX`、
`EVUMI_S3_ACCESS_KEY_ID`、`EVUMI_S3_SECRET_ACCESS_KEY`，只授权专用 bucket），以及 analytics 的服务级
`DUCKDB_S3_ACCESS_KEY_ID`、`DUCKDB_S3_SECRET_ACCESS_KEY`。只新增，不替换已有变量。

DuckDB 使用同一个 bucket 下的另一个前缀（例如 `evumi-duckdb`），Berth 会在后面追加 `/production`。
**不要和 `EVUMI_S3_PREFIX` 共用同一个前缀。**

## 4. app：seed 与 spread

1. **seed**：先新增项目级变量 `EVUMI_OWNERSHIP=redis`，再 `PATCH /services/{app}`
   `{"source":{"image":"<0.2.24>"},"replicas":1,"strategy":"recreate","instance_addressing":true}` 并部署。
   第一个租约持有者会从卷上的 SQLite 生成控制库副本（`CURRENT`）。
2. 部署进入 live 状态后 **spread**：`PATCH /services/{app}`
   `{"volumes":[],"stateful":false,"replicas":2,"strategy":"bluegreen"}` 并部署。
   部署前确认 app 看到的 `EVUMI_OWNERSHIP` 是 `redis`（没有服务级覆盖）；没有卷又没有租约的 app 应由 Evumi 拒绝启动。

从 seed 上线开始，控制库（账号、团队、站点、设置）的权威副本就在对象存储里，卷上只保留 seed 时刻的快照。
**从 seed 到切换完成之间，冻结控制面的改动**（不新建团队或站点，不修改设置），这样回退时才不会丢失数据。

## 5. analytics 数据：Evumi 原生在线迁移

这一步在 spread 完成之后、analytics 切换之前执行，以缩短写入屏障持续的时间。

1. **接收端**：新建一个临时镜像服务 `evumi-migrate-receiver`。
   - 镜像：与源端**同一版本**的 object-storage 镜像。执行前在 registry 中确认 digest。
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
   然后重新部署。部署走 handoff-v1 交接，仍然使用同一个卷，事件照常消费。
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

## 6. analytics 切换

`PATCH /services/{analytics}`，与 `confirm_migrated` 放在同一个请求体里：

```json
{"source":{"image":"<0.2.24-object-storage>"},
 "duckdb":{"mount_path":"<原挂载路径>","storage":"r2","writer":"lease-v1",
           "r2":{"bucket":"…","endpoint":"…","region":"…","prefix":"<DuckDB 基础前缀，不带 /production>"}},
 "volumes":[],"volume_overlap":false,"replicas":2,"strategy":"bluegreen","confirm_migrated":true}
```

- `confirm_migrated` 表示数据已经在这个 bucket 和前缀中（第 5 步）。没有它，已部署服务的存储位置不能修改。
- 然后部署。上一个部署记录的协议是 `handoff-v1`，与 `lease-v1` 不同，所以这次部署会先停旧实例
  （日志中有一行说明），旧的文件交接写入者不会和租约持有者同时运行。
- agent 在启动每个容器前检查镜像标签包含 `lease-v1`；部署时 Berth 还要求生产环境有 bucket 凭据（`DUCKDB_STORAGE=s3`）。
- 新实例打开前缀，并从积压的队列开始消费。旧实例停止时卷保持原样（Berth 不删除卷数据），属于干净的空闲状态。

**切换后核对**：

- 按团队重新导出同一时间窗口的报表，结果应该与屏障时刻完全一致。
- 屏障之后发送的事件全部计入，每个只计一次。
- 两个副本返回的结果相同。
- 保留旧卷，不要删除。

## 7. Redis（可选）

把 Redis 扩到 3 个成员。这样被隔离的主节点会拒绝写入，持有者在网络分区中不会出现双写。

## 8. 回退

| 回退时间点 | 做法 | 数据影响 |
|---|---|---|
| seed 部署没有上线（没有租约持有者打开过） | 删除 `EVUMI_OWNERSHIP`，把 app 换回原镜像并恢复副本数 | 无 |
| seed 上线之后 | app 回到卷：同上 | 控制面在 seed 之后的改动会丢失（演练已证实：卷上只有 seed 时刻的状态）。第 4 步的冻结就是为了让这一项为零 |
| analytics 切换之后 | **不要直接启动旧卷**。演练中，切换后写入的 277 个事件在旧卷上全部丢失。应该反向原生迁移：<br>1. 停止租约 analytics，作为写入屏障。<br>2. 临时服务以与租约 analytics 同版本的 object-storage 镜像、单写入者模式在前缀上作为源端。<br>3. 新卷上同版本的普通镜像服务作为接收端。<br>4. 核对指纹后执行 `end`。<br>5. 让 app 的 `ANALYTICS_URL` 指向恢复后的服务。 | 演练中无丢失：恢复后的报表与租约 analytics 完全一致 |

已部署服务的 DuckDB 存储位置（R2 → 本地卷）不能反向修改，所以第三行的最后一步需要用新服务承接，并删除租约
analytics。这一步只演练了数据路径，没有在 Berth 中演练。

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
