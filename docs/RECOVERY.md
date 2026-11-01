# 控制面灾备与任务恢复

Berth 的控制面灾备使用独立恢复密钥，把 SQLite 快照和控制面身份文件加密为 `.bdr`，可定期上传到运营者指定的 S3。恢复通过本机管理员 CLI 进行，没有租户 HTTP 下载或恢复接口。

这份归档可以恢复面板账号、组织、部署与任务记录、加密变量及节点信任关系。DNS 与对象存储的配置、元数据和加密凭据也在控制面归档中，但 VaultS3 的数据卷、元数据卷及实际对象需要单独备份。它不包含应用数据卷、项目 Valkey 的数据、托管数据库的数据、镜像仓库 blob、Headscale 数据库或 `/etc/berth` 的配置。数据库备份和这些外部数据需要分别保管；只有控制面归档不能重建一台完全丢失的工作节点。

## 1. 准备独立密钥

在面板进程可读的私有目录生成恢复密钥，不能放在 panel 的 `--data-dir` 内，也不能复用 `master.key`：

```sh
sudo install -d -o berth -g berth -m 0700 /etc/berth/recovery
sudo -u berth berth-panel recovery-key \
  --key-file /etc/berth/recovery/control-plane.key
```

命令以排他方式创建 32 字节随机密钥，权限为 0600，落盘后才报告成功，不输出密钥。已有文件不会被覆盖。另存一份到独立于面板主机的受控位置；丢失恢复密钥就无法解开归档。恢复密钥不进入归档，也不上传到 S3。

## 2. 手动创建和验证

输出文件的父目录必须存在，文件必须尚不存在，执行用户需要读面板数据和写输出目录的权限：

```sh
sudo install -d -o berth -g berth -m 0700 /var/lib/berth/recovery-exports
sudo -u berth berth-panel backup \
  --data-dir /var/lib/berth/panel \
  --key-file /etc/berth/recovery/control-plane.key \
  --output /var/lib/berth/recovery-exports/control-plane-20261027.bdr
```

备份可以在线执行：SQLite 使用 `VACUUM INTO` 创建一致快照，不执行数据库迁移。密钥、路由序号或部署恢复日志在快照期间变化时，备份失败，待操作结束后重试。输出为清单 JSON，含版本、时间、文件大小和 SHA256，不含文件内容。手动备份会校验源材料；完整解密演练用 `restore` 执行：

```sh
sudo -u berth berth-panel restore \
  --input /var/lib/berth/recovery-exports/control-plane-20261027.bdr \
  --key-file /etc/berth/recovery/control-plane.key \
  --output /var/lib/berth/recovery-exports/panel-restore-check
```

`--output` 必须是新目录，父目录必须存在。恢复先验证完整加密流、清单、每个文件校验和、SQLite 完整性、CA 证书与私钥配对、主密钥能否解封组织密钥，以及存在的预览签名密钥和镜像仓库凭据，再把完整目录原子发布。任何校验失败都不会发布半成品；已有目录即使为空也不会覆盖。命令不会启动面板或执行迁移。

归档和恢复后的文件均为 0600，目录为 0700。验证目录含真实私钥和所有组织的状态，应与正式数据目录同等保护，演练结束后由运营者清理。创建/验证需要临时磁盘空间：上传前会同时存在源快照、加密归档和验证后的恢复目录。进程被强杀后，系统临时目录中可能残留 0700 的 `berth-dr-*` / `berth-upload-*` 目录，需要在确认无备份运行后清理。

## 3. 定期上传 S3

使用独立的运营级 bucket 或专用前缀，凭据仅允许所需范围的 List、Put、Get、Delete。备份包含所有组织的控制面状态，不使用项目的数据库备份凭据。bucket 必须预先创建，建议放在独立于面板所在主机的存储中。

在 `/etc/berth/panel.env` 中配置以下环境变量（文件维持 0600；此处的值是占位符）：

```ini
BERTH_DR_KEY_FILE=/etc/berth/recovery/control-plane.key
BERTH_DR_S3_ENDPOINT=https://s3.example.com
BERTH_DR_S3_BUCKET=berth-disaster-recovery
BERTH_DR_S3_REGION=us-east-1
BERTH_DR_S3_ACCESS_KEY_ID=replace-with-dedicated-access-key
BERTH_DR_S3_SECRET_ACCESS_KEY=replace-with-dedicated-secret
```

临时凭据可另设 `BERTH_DR_S3_SESSION_TOKEN`。凭据不接受命令行明文参数。默认每 24 小时备份，保留 14 天；如需改变，把参数追加到现有 `BERTH_PANEL_EXTRA_ARGS`，保留其中原有配置：

```text
--dr-interval 12h --dr-retention 336h --dr-s3-prefix berth-control-plane
```

参数与环境变量对应关系：

| 参数 | 环境变量 / 默认 |
|---|---|
| `--dr-key-file` | `BERTH_DR_KEY_FILE` |
| `--dr-s3-endpoint` | `BERTH_DR_S3_ENDPOINT`，只接受 HTTPS origin |
| `--dr-s3-bucket` | `BERTH_DR_S3_BUCKET` |
| `--dr-s3-region` | `BERTH_DR_S3_REGION`，可省略 |
| `--dr-s3-prefix` | 默认 `berth-control-plane`，没有对应环境变量 |
| `--dr-interval` | 默认 `24h`，最少 `1h` |
| `--dr-retention` | 默认 `336h`，不得短于 interval |
| `--dr-allow-http` | 默认关闭，仅用于运营者控制的本地测试对象存储 |

key、endpoint、bucket 都为空时定期灾备关闭；只填写部分配置或密钥无效会阻止面板启动。配置完成后重启面板生效，也可以先执行一次完整上传演练。手动 CLI 不会读取 systemd 的 `panel.env`，需通过受控的进程环境提供上述变量，并以能够读取源数据和恢复密钥的用户执行：

```sh
berth-panel backup --data-dir /var/lib/berth/panel --upload
```

每次上传先完整恢复验证本地归档，再上传并读回逐字节核对。成功后才清理本面板 CA 专属前缀下的过期 `.bdr`；其他 CA、子目录和其他类型对象不删除。失败不会触发清理旧备份。保留清理失败会记录警告，但已经验证的新备份仍算成功。

定期任务串行执行，单次最长 1 小时，失败后 5 分钟重试。首次启用立即备份；重启后根据上次成功时间安排。`<data-dir>/dr-status.json` 保存 `last_attempt`、`last_success`、`object_key` 和安全的错误摘要；详情查看 panel 日志。状态文件只覆盖定期任务，手动 `backup --upload` 的结果直接输出到终端。没有自动恢复或灾备告警投递。

## 4. 故障后的恢复步骤

1. 停止并隔离旧 panel，确保旧机恢复供电后也不会同时启动。两个面板使用同一身份会产生冲突。
2. 从 S3 下载选择的 `.bdr`，从独立保管处取得恢复密钥。在隔离环境用备份清单标注的同一 Berth 版本执行 `restore` 到新目录。版本字段供核对，CLI 不自动下载或强制匹配二进制版本。
3. 补齐独立保存的 `/etc/berth` 参数、外部凭据、Headscale 状态、镜像仓库和需要的应用数据。服务端 TLS 证书会由保留的 CA 重新生成；节点继续使用原来的信任根。若地址改变，同步 DNS、面板和节点连接配置。
4. 确认目录归属和权限，修改 panel 的数据目录参数及 systemd `ReadWritePaths` 指向恢复目录，再启动一个 panel。先核对管理员登录、组织/项目、变量可用于部署、原有节点重连，再恢复正常变更操作。
5. 检查 Cron 的 `recovering` / `result_unknown` 记录。命令任务只查询原节点的原容器，不自动重跑。若恢复的是较旧快照，快照之后的执行可能没有记录，应结合外部系统核对业务结果，避免手动重复操作。
6. 验证新的定期备份成功。恢复演练至少检查登录、加密变量、原节点身份及一项实际部署；不要在未隔离的演练环境中接入生产 agent。

允许归档的内容是 `berth.db`、`master.key`、`ca/ca.crt`、`ca/ca.key`，以及存在时的 `gate/signing.key`、`gate/previous.pub`、`acme/**`、`registry/credentials.json`、`route-seq`、`deploy-journal.json`。日志、二进制、加入令牌文件、更新回滚标记等不打包。归档最多 4096 个文件、总计 32 GiB；格式为分帧 XChaCha20-Poly1305，强制认证结束帧，拒绝截断、篡改、重复路径、符号链接及清单外文件。Linux 与 macOS 支持恢复目录原子发布，其他系统会明确报错。

## 4a. 计划内迁移 panel 到新机器

与故障恢复不同，旧 panel 仍在运行，可以先让节点知道新地址再切换：

1. 在新机器安装同版本 Berth，用最新 `.bdr` 执行 `restore`。要预检就用 `--standby`（或环境变量 `BERTH_STANDBY=1`）启动：standby 面板只打开数据库、监听 `--http`，readiness 返回 503 `standby`，其他请求一律 503，不绑定 gRPC 端口（节点会转去连现有面板）、不入 mesh、不跑任何后台循环，因此不会写入。**在旧 panel 停止前，绝不能不带 `--standby` 启动新 panel**。CA 来自备份，节点继续信任它。
2. 在旧 panel 的节点页（或 `PUT /api/v1/nodes/panel-endpoints`）添加新 panel 的 gRPC 地址，例如 `new.example.com:7001`。panel 把地址写入监听证书 SAN 并推送给所有节点；节点保存到 `panel-endpoints.json`，原来的 `--panel` 永远排在最后作为兜底。
3. 等节点页显示每个节点都已拿到新列表。显示“不支持”的节点 agent 太旧，先升级；否则它只会连原地址。在“备用面板 HTTP 地址”（`PUT /api/v1/nodes/panel-backends`，`{backends: [...]}`）提前填写新面板的直连 HTTP/HTTPS origin，例如 `http://100.64.0.9:7000`。地址必须由所有入口可达；不能指向最终又回到同一个中继的公网入口，以免循环。HTTP 只适用于受控 mesh/LAN：面板只接受指向回环、私网、链路本地或 tailnet 字面地址的 `http://` origin，主机名和公网地址必须用有正常证书校验的 HTTPS，否则保存被拒绝。确认每个入口 agent 已升级并保存中继配置、旧入口和新入口的业务证书均就绪。
4. 先冻结面板变更，再停止并隔离旧 panel，取得最终备份并恢复到新机器（恢复后可再以 `--standby` 启动确认能打开），避免在线预备快照之后的记录丢失。全程只能有一个 panel 写入；迁回时也必须从当前控制节点取得最新快照，不能直接启用旧机器上遗留的旧数据。
5. 如果同时迁移 Headscale/ingress，先确认 mesh 数据路径不依赖 Headscale 内置的唯一 DERP：它随 Headscale 停止，经 DERP 中继的节点对此期间断开，跨节点健康检查失败，副本只在另一节点上的服务会被撤出路由并返回 503。节点页的“relayed through DERP”警告只覆盖 agent 检查过的路径，需逐对（双向）核实直连 UDP，或有独立运行的中继；否则按维护窗口计划，不能承诺无中断（见 [HANDOFF.md](HANDOFF.md#mesh-data-path-during-a-control-node-move)）。再恢复 Headscale 状态与配置、启动 Headscale 和目标 Traefik，并核对目标的域名 SNI、证书及 Headscale API 可达。可用 `curl --resolve` 指向目标 IP 做证书验证，不能用 `-k` 绕过失败。确认目标路由已加载后再启动新 panel；否则首次 mesh 同步会失败，等待下一轮同步与 agent 退避重连，扩大面板不可用窗口。
6. 确认旧 panel 已停止后，去掉 `--standby` 重启新 panel（提升），先定向验证面板 HTTPS、两个节点重连、路由确认、现有业务域名及数据库读取，再同步 DNS（面板域名、ingress）、Headscale 和镜像仓库地址；它们不随此流程自动迁移。旧入口要继续转发到新控制节点直到旧 DNS TTL 过期，并验证权威解析与实际客户端连接的 IP，再撤除旧入口。不能让已停用的旧 panel 因主机重启再次启动。
7. 新 panel 稳定后，可把列表改成只含新地址，并在节点的 `/etc/berth/agent.env` 中更新 `--panel`。恢复临时监听、路由与节点角色时，核对两侧实际配置和面板记录一致；验证既有业务容器、数据与下一轮 Cron 后再完成收尾。

控制面始终只有一个 SQLite 写入者。升级后的入口 agent 内置 HTTP 中继：旧 panel 停止前先报告 readiness 503，中继在没有健康面板时短暂排队，待新面板 `/api/v1/healthz` 返回 200 后发送。中继只在面板明确返回非 200、或连续三次连不上时才把它移出轮转，单次连接抖动不会把请求送到备用面板；`--standby` 的面板始终返回 503，不会被选中。它不会重放已经尝试发送的写请求；队列容量、等待预算、客户端超时或连接中断仍会导致真实错误。两个 DNS IP 可以在缓存过渡期共存，前提是两个入口都继续把请求转发给当前面板；DNS 本身不会提供健康检查，也不能让两个 panel 同时写入。现有业务容器仍运行，但公网可用性还依赖入口、证书及 mesh。应分别记录控制面、业务和 mesh 探测结果。

对于计划内短暂切换，可预先部署独立的 [HTTP handoff proxy](HANDOFF.md)，在排空旧请求后暂存新请求，等新面板就绪再发送。该工具不复制数据库、不切换 DNS，也不保护 Headscale TLS 或 Agent 内的预览代理；仍需遵守单写入者约束、队列时限和完整回退流程。

迁移工作节点（而非 panel）时：使用节点页“下线节点”，再次输入节点名确认。它先禁止新调度，再迁移服务；支持的有状态服务会停止写入、复制卷、更新卷与外部端口位置，然后在目标节点重新部署。源卷保留。必须等状态为 `offline`、逐项报告成功并核对数据库读取后再关闭旧机器；`failed` 需要处理失败项，不能当作全部迁走。多副本数据库和其他不支持自动迁移的服务明确列出原因。原有 drain 仍只排空无状态服务。

## 5. Cron、Queues 与 KV 的持久性边界

- **Cron 命令**：SQLite 在派发前保存执行目标；agent 将执行凭据写入本地 journal，并保留容器和结果直到 panel 确认。断线或重启后进入 `recovering`，接回原任务；明确找不到或旧 agent 不支持查询时进入 `result_unknown`，不会盲目重跑。恢复后不重放原始 Docker 日志，以免丢失旧脱敏上下文后泄露变量。agent 离线时无法执行超时终止，重启后按原始截止时间立即处理过期任务。永久的 run tombstone 防止旧 ID 再执行，目前需要随任务量监控 journal 的磁盘与启动开销。
- **HTTP Cron**：冷启动时若目标 agent 尚未连接，任务保持 `queued`，重连后再派发，等待中可以取消。派发后没有可靠响应时是 `result_unknown`，HTTP 接收方可能已完成外部操作；包括底层断线重连在内都不自动重试。应用应自行使用稳定业务标识实现幂等。
- **Cron 记录与清理**：每个任务/环境保留最近 50 条记录，并额外保留所有 `queued`、`running`、`recovering` 和 `result_unknown` 元数据。`result_unknown` 是终态；其元数据保留到所属任务/环境删除，以免丢失原节点和执行 ID。反复出现未知结果会增加数据库占用，日志仍按最近 20 条/7 天限制清理。预览归档/删除会按原租户、节点和 run ID 主动清理包括旧迁移记录在内的残留任务，不依赖下一次 Hello；无法确认清理时保持归档中，清理成功也不改变未知执行结果。
- **Queues / Alarms**：成功返回前在同一 Valkey 连接等待本机 AOF fsync。失败返回 `durability_unknown` 并带 `x-should-retry: false`，表示可能已经写入，客户端不能盲目重试；发送者应保留稳定 `dedup_id` 并先核对结果。仍然是至少一次投递，业务处理需幂等。
- **直接 Redis KV**：保持 `appendfsync everysec`，没有逐请求落盘确认。KV、队列、闹钟仍共用项目内存配额，KV 写满可能影响任务写入。
- **存储故障**：SQLite `synchronous=FULL`、agent journal 和任务 AOF 确认都只保证本地持久化，不提供磁盘或节点丢失时的副本。S3 灾备的可恢复时间点是最后一份成功备份；项目 Valkey 和应用数据需要单独备份。

## 6. 已执行的恢复验证

测试覆盖真实 SQLite 登录状态、变量解密和原节点证书信任；错误密钥、损坏/截断归档、符号链接、重复恢复与权限；真实 S3 上传读回、下载恢复和 CA 前缀内保留清理。S3 测试使用 VaultS3，保留测试仅模拟对象时间，读写删除都是真实请求；其他 S3 服务需在启用时跑一次上述上传演练。

真实 Docker 测试还覆盖 Valkey 强杀后消息/ACK/重试/闹钟状态恢复、AOF 关闭和磁盘写满拒绝成功；Linux DinD 测试覆盖执行中的 panel 强杀重启后接回同一 Cron 容器，以及恢复后的取消，外部副作用计数保持一次。这些验证不等同于生产切换或整机灾难演练。
