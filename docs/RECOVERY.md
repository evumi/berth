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
| `--dr-exclude-telemetry` | `BERTH_DR_EXCLUDE_TELEMETRY=1`，跳过 3 年温层遥测分片，仅备份控制面 |
| `--dr-include-hot-telemetry` | `BERTH_DR_INCLUDE_HOT_TELEMETRY=1`，同时快照活跃热层 `hot.db` 与 `otel/<slug>/{metrics,traces}.db` |
| `--dr-include-cold-archive` | `BERTH_DR_INCLUDE_COLD_ARCHIVE=1`，同时纳入本地 `<DataDir>/archive/` 冷层 Parquet（适合 `local` 模式） |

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

允许归档的内容（`.bdr` Format v2，完全向下兼容 v1；清单中附带 `telemetry: {warm, hot, cold, warm_files, hot_files, cold_files}` 分层摘要）包括：`berth.db`、`master.key`、`ca/ca.crt`、`ca/ca.key`，以及存在时的 `gate/signing.key`、`gate/previous.pub`、`acme/**`、`registry/credentials.json`、`route-seq`、`deploy-journal.json`，以及默认纳入的 **3 年温层遥测汇总分片**（`telemetry/system/stats-<YYYY>.db`、`telemetry/orgs/<slug>/stats-<YYYY>.db`、`otel/<slug>/stats-<YYYY>.db`、`otel/<slug>/warm-state.json`）。定时 DR 备份在打快照前会自动执行一次预刷新（将已结束自然日的节点/服务/HTTP/Edge/WAF/OTel 热数据汇总写入温层分片，并重试未完成的已删服务冷归档清理；预刷新异常仅记警告，不会阻断控制面备份）。手动与定时备份还支持 `--exclude-telemetry`（或 `--dr-exclude-telemetry`）、`--include-hot-telemetry`（或 `--dr-include-hot-telemetry`；`backup --final` 与 `panelmove` 最终快照默认自动开启，一并快照 `hot.db`、`otel/<slug>/metrics.db` 与 `otel/<slug>/traces.db`，确保迁移后实时曲线、近期 Trace 与错误追踪状态零断档）以及 `--include-cold-archive`（或 `--dr-include-cold-archive`；纳入本地 `<DataDir>/archive/orgs/<slug>/` 冷层 Parquet 与 `manifest.json`；若检测到本机存在冷层 Parquet 但未传 `--include-cold-archive`，CLI 会在 `stderr` 给出明确提示）。已封存的往年分片直接高速拷贝并在恢复后还原 `0400` 权限；恢复校验会对每个遥测与 OTel SQLite 分片（含 `metrics.db`/`traces.db`）执行 `PRAGMA quick_check` 并核对 `telemetry_meta.org_id` / `otel_meta.org_id` 与 `berth.db` 组织归属一致，对冷归档核对 `manifest.json` 归属、`pending_purges` 合法性以及每个本地 Parquet 分区的存在性与 SHA-256 一致性，拒绝跨租户或内容篡改。默认备份不包含热层库与冷归档；`-wal`/`-shm`、日志、二进制与加入令牌文件永不进入 `.bdr`。归档最多 16384 个文件、总计 32 GiB；格式为分帧 XChaCha20-Poly1305，强制认证结束帧，拒绝截断、篡改、重复路径、符号链接及清单外文件。Linux 与 macOS 支持恢复目录原子发布，其他系统会明确报错。

对于 **冷层 Parquet 原始明细归档**（`<DataDir>/archive/orgs/<slug>/`），生产推荐配置 S3/R2 增量同步而不重复打入每日 `.bdr`；同时提供运营者 CLI：
- `berth-panel archive status --data-dir <dir>`：查看各组织冷归档分区数与本地/远端字节占用。
- `berth-panel archive export --data-dir <dir> --org <slug> --dataset otel-traces|waf-events --from YYYY-MM-DD --to YYYY-MM-DD --out <dir>`：导出解密后的标准 `.parquet` 文件，供本地 DuckDB 等外部工具分析。
- `berth-panel archive sync-down --data-dir <dir>`：从 S3/R2 拉回缺失的冷归档分区到本地目录。
- `berth-panel telemetry-backup` / `telemetry-restore`：专供 PostgreSQL 面板（或需要单独备份遥测时）对本地 3 年温层分片执行独立加密备份与恢复，不依赖 `berth.db`。
- 在线 `panelmove` 迁移面板时，旧面板还会通过带 bearer 认证的 `/api/v1/panel-move/archive/` 只读接口提供本地冷归档分片的增量校验预拷贝。

## 4a. 计划内迁移 panel 到新机器

与故障恢复不同，旧 panel 仍在运行，可以先让节点知道新地址再切换。

**单写入者由三层机制保证，不再只靠操作顺序：**

- **数据目录锁**：一个数据目录同一时刻只有一个写入的 panel 进程（`<data>/panel.lock`，进程退出即释放）。standby 不持锁。
- **退役标记**：`berth-panel backup --final` 先把数据目录标记为退役（`<data>/retired.json`），运行中的 panel 数秒内停止写入并退出，之后才生成最终快照；标记不进入备份。退役目录上的 panel 再启动（旧机重启、systemd 拉起）只会回答 503 `retired`，不绑定 gRPC、不打开数据库、不跑任何后台循环。备份失败时退役自动撤销。
- **面板代次（epoch）**：`restore` 给恢复出的数据一个新代次（归档里的代次加一）。用比上一次恢复或迁移更早的备份恢复时，这个代次会低于节点已经跟随的代次，恢复出的面板会被节点拒绝并自行退役；此时用 `restore --min-epoch N` 指定代次下限（取被拒面板日志里的 `newer` 值加一）。节点记住自己跟随过的最高代次及其 CA 签名证明（`panel-epoch.json`），连接时出示；代次更低的 panel 在保存或下发任何内容之前拒绝该节点，并把自己的数据目录标记为退役。证明由 CA 私钥签名，节点无法伪造。旧版本 agent 不出示代次，只受前两层保护，迁移前先升级 agent。

恢复出的 panel 首次启动后 `--restore-grace`（默认 30 分钟）内不会对尚未重连的节点做故障转移，路由和东西向代理也保留这些节点的后端：恢复的 panel 无法区分「还没找到新面板的节点」和「真的离线的节点」，对仍在运行的节点做故障转移会启动第二份实例并提升数据库副本。确有节点在迁移期间宕机时，等保持期结束或以 `--restore-grace 0` 重启。

### 在节点页迁移（推荐）

节点页的「迁移面板到其他节点」把下面的手工步骤编排起来（`internal/panel/panelmove`，`/api/v1/nodes/panel-move`）。面板机继续作为节点保留。镜像仓库的镜像随面板复制到目标节点；与面板同机、按部署文档以容器运行的 Headscale 也随面板迁到目标节点（见下文「Headscale 随面板迁移」），迁移后旧机在 mesh 域名的 DNS 改完之后可以下线。

操作者只做两件事：选择目标节点，就绪后确认切换。其余由面板和目标节点的 agent 完成，目标机上不需要执行任何命令。

1. **准备**（选择目标节点后自动进行）：面板把新面板的 gRPC 地址（目标的 mesh 地址）加入所有节点的端点列表，把它的 HTTP origin 加入入口中继的后端列表，生成预备快照，并通过 agent 的 mTLS 流把迁移令牌、面板程序的 SHA-256 和面板地址发给目标节点的 agent（`PanelMoveIn`）。令牌不经过 API、不落在旧面板上（旧面板只保存它派生出的认证值的哈希和快照密钥）。
2. **目标节点自行准备**：agent 以 root 从旧面板取回面板程序，校验摘要后安装到 `/opt/berth/berth-panel`，把令牌存入自己数据目录下的 600 文件，并以独立的 systemd 临时单元 `berth-panel-move-in` 启动 `berth-panel move-in --auto`（agent 重启或旧面板停止都不影响它）。它取回旧面板的运行配置（启动参数、`BERTH_*` 环境变量、参数引用的密钥文件，整体加密），创建服务用户，写入 `berth-panel.service` 与 `/etc/berth/panel.env`，恢复预备快照并以 standby 启动。启动参数沿用旧面板，只改本机相关的几项：`--data-dir`、`--advertise-grpc`（目标的 mesh 地址）、`--public-ip`（目标的公网地址）；旧面板的 `--http` 是回环地址时改为目标的 mesh 地址，使入口中继和旧面板的就绪探测能访问到它。
3. **等待就绪**：节点页显示目标节点的进度、每个节点是否已保存新地址、agent 是否支持面板代次，以及目标 standby 是否就绪。全部通过才允许切换；`force` 可以跳过，未就绪的节点会失联到手工修改它的 `--panel` 为止。页面同时列出不随面板迁移的内容（见下）。
4. **切换**：在节点页输入目标节点名确认。旧面板写入迁移状态后立即退役并停止；重启后只提供最终快照（在写入进程退出、拿到目录锁之后生成）。旧面板的 `--http` 是回环地址时，快照路径另外在它的 mesh 地址上提供，因为入口中继此时已没有就绪的面板可转发。
5. **目标节点自行接管**：`move-in --auto` 一直在等待最终快照，取到后恢复到正式数据目录（面板代次加一），停掉 standby，改写服务配置为正式目录并启动。节点按端点列表连到新面板并记住新代次。
6. **完成**：新面板的节点页显示「面板已迁移到这台机器」和已重连的节点数。把面板域名的 DNS 指向新机（或确认入口仍在转发），节点全部重连后点击完成。

**镜像仓库随面板迁移。** 面板内置仓库（`--registry`）的镜像存放在面板机的 Docker 卷 `berth-registry-data` 里，不在面板数据目录内，快照只带仓库凭据（`registry/credentials.json`），所以要单独复制：

- 传输方式：旧面板在 `/api/v1/panel-move/registry/v2/...` 以只读方式转发自己仓库的 Registry API（只接受 GET/HEAD，鉴权用迁移令牌派生的 bearer，仓库自己的口令由旧面板补上，不出旧机）。目标节点的 `move-in` 逐个仓库、逐个 tag 比对 manifest 摘要，缺的才复制；blob 从旧仓库的响应体直接流进新仓库的上传请求，不落临时文件、不进内存，由新仓库校验摘要。
- 预拷贝（准备阶段）：standby 起来后，`move-in` 用恢复出的面板 CA 和旧仓库的口令在目标机的 mesh 地址上启动仓库容器（与面板自己启动的是同一个容器名和数据卷），开始全量复制。节点页显示进度；复制完成前「切换」被拦住（`force` 可跳过）。
- 增量（切换之后）：新面板先启动，随后 `move-in` 从已退役的旧面板再比对一遍，只补准备之后新构建的镜像，所以停写窗口不因仓库变长。这一步最多重试 30 分钟，结果显示在新面板的节点页；期间目标节点重启则不再续传，缺的镜像重新构建即可。
- 失败与重试：复制中断后重跑即续传（已有的 tag 和 blob 跳过），单个 blob 失败自动重试 3 次，整体每 30 秒重试。仓库复制失败不会让 `move-in` 退出，面板照常迁移。
- 镜像地址：部署记录里的镜像名带旧仓库地址（`<旧机 mesh IP>:5000/<org>/<service>:<deployment>`）。最终快照恢复后、新面板启动前，`move-in` 把这些记录改成新仓库地址，新面板才会带凭据去拉。新面板的 `--registry-addr` 固定写成目标机的 mesh 地址。
- 取消迁移：目标节点的 agent 调用 `berth-panel move-in --undo-registry` 删除仓库容器；数据卷只有在是本次迁移创建的时候才删除。旧版本 agent 不会做这一步，需手工 `docker rm -f berth-registry` 和 `docker volume rm berth-registry-data`。
- 磁盘：目标机需要与旧仓库等量的空间。旧机上的仓库容器和数据卷不会被删除，确认新面板正常后手工清理。
- 其他节点从新仓库拉镜像要经过 mesh 策略放行新控制节点的仓库端口，这依赖新面板能管理 Headscale（见下）。

**Headscale 随面板迁移。** 迁移后旧机可能下线，而没有控制面的 mesh 不再接纳任何节点，所以与面板同机运行的 Headscale 跟着面板走。节点不需要重新入网：数据库、noise 私钥、DERP 私钥、API key 原样带到新机，节点看到的是同一个 Headscale。

- 适用的部署方式：[部署文档 §8.3](DEPLOYMENT.zh-CN.md) 的做法，即面板机上名为 `berth-headscale` 的 Docker 容器（名字不同时用 `--headscale-container` / `BERTH_HEADSCALE_CONTAINER` 指定），配置、TLS 证书、数据库和密钥都在它挂载的宿主机目录里。Berth 不安装 Headscale，所以迁移照搬这个容器：镜像、运行方式（命令、挂载、发布端口、tmpfs、只读根、重启策略）和挂载的目录。用 Docker 卷存数据、接在自定义网络上、privileged、挂载目录互相嵌套（一个挂载在另一个里面）、目录里有符号链接、目录超过 64 MiB，或者 Headscale 根本不是这个容器（systemd 服务等）时，迁移做不了这件事，节点页会在准备前就列为拦截项并说明原因；`force` 切换等于把 Headscale 留在旧机（旧机此后不能下线，新面板按下文「Headscale 留在旧机」的规则管理它）。
- 谁来做：读取 Headscale 的密钥和停容器都需要 root，面板自己做不到。旧面板通过 agent 命令 `PanelMoveHeadscale` 让**面板机上的 agent** 以 root 运行 `berth-panel move-headscale`（agent 先校验 `/opt/berth/berth-panel` 的 SHA-256 就是面板正在运行的程序，按 argv 执行，不经过 shell）；目标机上由已有的 `move-in --auto` 完成。面板机上没有 agent、agent 未连接或版本过旧时列为拦截项。信任模型与 `PanelMoveIn` 相同：agent 信任面板，要执行的程序的摘要由面板给出，agent 只保证执行的就是面板正在运行的那个程序。反过来，这个 root 进程不信任面板用户可写的数据目录：在其中写文件、改属主时不跟随符号链接，封存哪些目录以它自己向 Docker 查询到的容器挂载为准，不看目录里的 `headscale.json`；停止与启动用文件锁串行。
- 镜像（准备阶段）：`move-headscale --op image` 用 `docker save` 把容器的镜像存到面板数据目录的 `panel-move/headscale-image.tar`，目标节点经 `/api/v1/panel-move/headscale-image`（迁移令牌派生的 bearer）取回，核对 SHA-256 后 `docker load`。不联网拉取。目标机上已有同名容器、Headscale 的目录已存在、镜像加载后 ID 对不上时，`move-in` 在这一步失败，节点页显示原因，此时取消迁移不留下任何东西（已加载的镜像除外）。镜像就绪前「切换」被拦住。按 ID 加载的镜像没有名字也没有容器引用，节点清理会把它当作无用镜像删掉，所以加载后打上 `berth-panel-move/headscale:<迁移 ID>` 的名字，清理保留这个仓库名下的镜像；切换后创建容器前再确认一次，镜像不在就从已退役的旧面板重新取回，取不到则不写任何 Headscale 数据。
- 数据（切换时）：顺序固定为「旧面板写入切换状态 → 停旧 Headscale 并封存数据 → 旧面板退役 → 最终快照 → 目标恢复最终快照 → 目标写入 Headscale 目录并启动容器、等它应答 → 启动新面板」。停容器前先把它的重启策略清掉（Docker 重启或机器重启都不会再把它拉起来），停稳后把挂载目录打包，用迁移令牌派生的密钥加密成 `panel-move/headscale-final.sealed`；已退役的旧面板只在切换之后才提供它（`/api/v1/panel-move/headscale`）。新 Headscale 只从这份封存启动，所以任何时刻只有一个 Headscale 在服务。目标机上容器启动后要等到 Headscale 的 `/health` 返回 200 才启动新面板：面板访问它用的是本机地址（回环，或 hosts 里指到回环的域名）时按面板的方式探测，否则探测容器发布的每个本机 TCP 端口；只是容器在运行不算就绪。从旧 Headscale 停止到新 Headscale 应答之间（通常一分钟以内）mesh 没有控制面：节点间已有的直连不受影响，经内置 DERP 中继的节点对在此期间断开。
- 面板怎么访问它：新面板的 `--headscale-url`、`--headscale-login-server`、`--headscale-tls-backend` 与旧面板完全相同。旧面板把访问 Headscale 用的域名解析到回环地址时（部署文档 §8.4 的做法），`move-in` 在目标机的 `/etc/hosts` 补上同一条，并在启动面板前从本机探测该地址的 `/health`。判断依据是面板进程自己看到的 hosts，而不只是宿主机的 `/etc/hosts`：面板的 systemd 单元用 `BindReadOnlyPaths=<文件>:/etc/hosts` 给面板挂了一份专用 hosts 时也能识别（目标机上统一写进宿主机 `/etc/hosts`）。
- 失败与回退：旧机上的容器、目录和密钥始终原样保留，只是停止。不变量是任何失败或中断结束后，要么旧 Headscale 在运行，要么新 Headscale 在运行且旧的已停。
  - 切换请求中途断开（浏览器关闭、代理超时）不影响停容器这一步，它不随请求取消。
  - 停容器或封存失败：旧 Headscale 立即被重新启动，旧面板不退役，迁移回到「准备好」。重新启动也失败时（常见原因是面板机的 agent 恰好在重启或断线），面板在后台每 5 秒重试，agent 一回来就恢复，不需要人介入；这期间节点页顶部有单独的红色告警「mesh 控制面（Headscale）当前已停止，面板正在自动恢复」，切换被拦住。
  - 面板在停掉 Headscale 之后、退役之前崩溃或被重启：重新启动的面板同样自动把 Headscale 拉起、把迁移退回「准备好」。
  - 所有恢复旧 Headscale 的路径（自动重试、取消迁移、`retire --undo`）都会把容器的重启策略恢复成迁移准备时记录的原值；容器已经被手工 `docker start` 起来时也会补回策略，否则旧机下次重启后 Headscale 不会自动起来。
  - 切换之后目标机上 Headscale 起不来，`move-in` 以失败结束且**不启动新面板**。此时旧面板已退役，没有任何界面可看，按下面的步骤处理。

  **切换后目标机没有接管（面板域名打不开、节点页不可用）时的处理步骤：**

  1. 在目标机看失败原因：`journalctl -u berth-panel-move-in -n 100`，以及 agent 数据目录下的 `panel-move-status.json`（`step` 为 `failed`，`error` 和 `headscale.error` 是原因；常见的是镜像取不到、端口被占、容器退出、`/health` 不通，后两种再看 `docker logs berth-headscale`）。
  2. 能就地修复（释放端口、修正配置）就修复，然后在目标机重跑。失败的 `berth-panel-move-in` 是一次性单元，结束后就不存在了，不能用 `systemctl restart` 重跑；目标机的 agent 在启动时会接着做没做完的迁入，但会跳过已标记为失败的。所以重跑的方法是删掉失败标记再重启 agent：`rm <agent 数据目录>/panel-move-status.json && systemctl restart berth-agent`（重启 agent 不影响节点上正在运行的服务）。随后 `systemctl is-active berth-panel-move-in` 应为 active，进度仍看同一个状态文件。已创建的容器不会重建，已在运行的 Headscale 的数据不会被覆盖；成功后新面板自动启动，流程结束。
  3. 修不了、决定放弃迁移（**仅当新面板从未启动过**，即目标机 `systemctl is-active berth-panel` 不是以正式数据目录在运行）：先在目标机确认 Headscale 副本没有在运行并删掉它：`docker ps -a --filter name=berth-headscale`，列出了就 `docker rm -f berth-headscale`。
  4. 在旧机以 root 执行 `berth-panel retire --undo --start-headscale --data-dir <旧面板数据目录>`。`--start-headscale` 是你对第 3 步的确认。命令先看旧机的 Headscale 容器：已经在运行（你手工启动过）就只补回重启策略并撤销退役；没在运行时，如果从旧机探测到目标机上有 Headscale 在应答 mesh 域名就拒绝（回到第 3 步），否则撤销退役并按原重启策略启动旧 Headscale。
  5. 在旧机重启旧面板：`systemctl restart berth-panel`（退役的面板进程仍在运行，只是不提供服务，也不会自己发现退役已撤销，所以必须是 restart，`start` 不起作用）。确认 `docker ps --filter name=berth-headscale` 显示它在运行，节点陆续重连。
  6. 打开节点页，迁移卡片会显示目标节点失败的原因；点「取消迁移」。取消会让目标机的 agent 删除本次迁移在目标机上留下的东西（Headscale 容器、目录、hosts 行、镜像名，以及 standby 与面板配置），然后删除旧机上的迁移文件。目标机连不上或它的 agent 版本过旧时取消会被拒绝并给出手工步骤，照做后重试。

  关于第 4 步的探测：它用 mesh 域名作 SNI 连接目标机公网 IP 的 443。经入口透传的部署里它**通常探测不到**：目标机的 Traefik 只有在新面板运行并下发路由之后才会把这些域名送到本机的 Headscale，而这个场景下新面板恰恰没有启动；没有透传域名或目标没有公网 IP 时则根本无从探测。所以实际的依据是第 3 步的人工确认，探测只在能看到时多拦一道。
- mesh 域名的 DNS（由操作者修改，流程只检查和提示）：
  - 节点页在迁移前和迁移后都会列出 `--headscale-public-host`、`--derp-host` 以及登录地址中的域名当前解析到哪里。解析用的是公共 DNS（`--dns-check-resolvers`，默认同时询问 Cloudflare、Google、Quad9、OpenDNS、阿里 DNS、DNSPod，并把它们的答案合在一起看：只要还有一家返回旧机地址，就仍显示指向旧机，全部返回新机地址才算已改完），不用面板机自己的解析器：部署文档让面板机的 `/etc/hosts` 把 mesh 域名指到 `127.0.0.1`，迁移又会在目标机补上同一条，本机解析的结果说明不了节点会被带到哪里。公共 DNS 里没有记录的域名是拦截项；查不到结果（解析器不通、只得到回环地址、只能退回本机解析器）时显示「无法从公共 DNS 读出」，并一律按**仍指向旧机**处理，这一项不消失就不能下线旧机。
  - 域名经入口透传（`--headscale-public-host` / `--derp-host`）且指向旧机：切换不会断。控制节点以外的入口节点会把这些域名的 TLS 原样转给**新控制节点入口的公网地址:443**，再由它透传到本机回环上的 Headscale。所以切换后只要旧机在线且仍是入口节点，节点照常连得上；随后把记录改到目标机，等旧记录的 TTL 过期后旧机才可以下线。这要求目标节点本身是入口节点，并且面板知道它的公网 IP（agent 探测到的，或管理员填写的公网地址是 IP），否则迁移在准备时就被拒绝。某个控制节点的 Traefik 确认过面板下发的路由之后，其他入口节点才会被下发指向它的转发；这个「已确认」按控制节点记在面板数据库里，面板重启或升级后沿用，不会因为重启而暂时撤掉其他入口上的转发。只有控制节点换了机器（面板迁移、异地恢复）之后的第一次确认之前才不转发：切换刚完成时新控制节点手里还是旧面板给它的「转给旧机」的路由，若先让旧机转给新机，两台机器会互相转发成环。STUN（UDP 3478）不经过这条转发：记录改掉之前，节点拿不到内置 DERP 的 STUN 应答，打洞能力下降但 DERP 中继可用。
  - 域名直接指向 Headscale 自己发布的端口（没有经入口透传）：旧机上没有东西能转发，从切换到 DNS 生效之间节点连不上控制面（已有连接保持）。切换后立即改记录。
  - 登录地址是 IP：Headscale 换了机器，每个节点的控制面地址都要改，漏掉的节点无法挽回，流程不做这件事，列为拦截项。先给 Headscale 配域名并把登录地址换成域名，再迁移。
- 不随迁、需要在目标机上另行准备的：mesh 域名 TLS 证书的续期任务（例如 certbot 及其 hook，以及把这些域名的 `/.well-known/acme-challenge/` 转给它的入口路由；证书文件本身在挂载目录里，已经带过去，但到期前要在新机上建立续期；证书已交给 Berth 续期时不需要，新面板会接着续）、宿主机防火墙（UDP 3478 等 Headscale 发布的端口），以及容器之外把 `--headscale-tls-backend` 转到容器端口的转发（例如 TLS 后端是 `127.0.0.1:8085`、容器却发布在 `127.0.0.1:18085`，中间由 systemd socket 单元转发）。最后这种情况准备阶段会单独提示：切换前在目标机上建好同样的转发，否则切换后 mesh 域名在目标机上无处可去，节点失去控制面和内置 DERP。
- **旧机何时可以下线**：新面板的节点页不再列出任何 mesh 域名的 DNS 提示，包括「仍指向旧机」和「无法从公共 DNS 读出」（并且旧记录的 TTL 已过；建议再从外部网络 `dig` 核对一次）；面板域名和应用域名的 DNS 同样已改或不再经过旧机；镜像仓库的增量复制显示完成；旧机上不再有需要的工作负载和数据卷（节点下线流程）；新机上的证书续期已就绪。下线时删除旧机上的 Headscale 目录和已停止的容器，里面有 mesh 的私钥。迁移成功后目标机会通知已退役的旧面板删除封存的 Headscale 数据、镜像和迁移密钥；通知没送到时（旧面板当时不可达）手工删除旧面板数据目录下的 `panel-move/headscale-final.sealed`、`panel-move/headscale-image.tar` 和 `panel-move.key`，整个 `panel-move/` 目录与 `panel-move.json` 在旧机不再需要回退后也可以删除。
- 面板迁回旧机：旧机上还留着上一次的 `berth-headscale` 容器和目录，准备会失败并提示先移走它们（`docker rm berth-headscale`，把目录改名），不会覆盖。

**托管的 Headscale。** 交给 Berth 管理的 Headscale 用同样的方式随面板迁移，托管状态和 API 密钥也一起带过去，新面板直接继续管理。升级留下的旧版本容器 `berth-headscale-prev` 和 `/var/lib/berth/headscale-backups` 里的备份不随迁，所以迁移后不能回滚到迁移前的版本；它们含有 mesh 的私钥，旧机下线时一并删除。

升级或证书更换中途断电、重启时不用处理：agent 启动后会自动接着做完或换回旧版本。需要手工查看时，看 `journalctl -u berth-headscale-op` 和 `/var/lib/berth/headscale-ops` 里的记录。

**Headscale 留在旧机**（它不在面板机上，或无法随迁而选择了 `force`）。迁移只决定新面板怎么继续访问它：

- `--headscale-url` 本来就是其他机器可达的地址：新面板原样使用。
- `--headscale-url` 是回环地址，而节点的登录地址是 `https://`（或私网/mesh 的 `http://`）地址：新面板的 `--headscale-url` 改成登录地址，`--headscale-login-server` 保持不变，API key（`BERTH_HEADSCALE_API_KEY`）随加密的配置包带过去。目标节点在准备阶段从本机探测该地址的 `/health`（不带 key），不通则「切换」被拦住。
- `--headscale-url` 是回环地址且没有别的可用地址：新面板无法管理 mesh（增删节点、mesh 策略、向其他节点放行新面板的仓库端口），已有连接不受影响；把该参数改成目标机可达的地址后恢复。
- mesh 的公网域名由控制节点的 Traefik 透传到回环地址而 Headscale 留在旧机：这些域名会被送到新控制节点，那里没有 Headscale，节点将连不上控制面和内置 DERP。
- 只要 Headscale 还在旧机上，旧机关机或被移除就等于 mesh 失去控制面：已建立的连接会维持一段时间，但节点无法加入或重新加入，重启过的节点回不到 mesh，密钥不再续期，mesh 策略无法修改；经内置 DERP 中继的节点对会立刻断开。

目标节点在准备期间重启时，agent 启动后会用保存的令牌和地址重新拉起 `move-in`；节点页同时检查该任务是否仍在运行，不在运行就不允许切换（否则旧面板退役后没有节点来取最终快照）。取消迁移时目标节点的 agent 停掉任务和 standby，并删除本次迁移在节点上写下的内容（standby 目录、`/etc/berth/panel.env`、密钥文件、unit、令牌）；迁移成功后同样清掉 standby 目录和令牌。目标机上如果已有同路径的面板数据目录（这台机器以前当过面板），准备会失败并提示先把它移走，不会在旧目录上启动面板。

目标机必须与旧面板同架构（面板程序从旧面板取得），其 agent 必须是支持 `PanelMoveIn` 的版本并以 root 运行在宿主机上。启动参数或环境变量里含空格、引号等无法写入环境文件的值时，自动准备会失败并在节点页给出原因，此时按下文手工迁移。

切换前可随时取消：地址列表还原，快照与密钥删除。切换后不能取消；旧面板的数据目录保持退役，除非新面板从未启动（`berth-panel retire --undo`；迁移带走了 Headscale 时它同时把旧机上被停掉的 Headscale 重新启动，执行前先确认目标机上没有在运行它的副本）。快照传输用令牌派生的密钥加密并认证，`http://` 只允许私网、mesh 或回环地址。

### 手工迁移

目标机必须已经加入 mesh（已入网的节点）。`.bdr` 不包含 Headscale 的数据库与密钥、`/etc/berth` 下的环境与密钥文件、镜像仓库数据卷；旧机继续作为节点保留时它们留在旧机，旧机要下线时需单独迁移（节点页的自动迁移会复制镜像仓库，手工迁移不会）。

1. 在新机器安装同版本 Berth，用最新 `.bdr` 执行 `restore`。要预检就用 `--standby`（或环境变量 `BERTH_STANDBY=1`）启动：standby 面板只打开数据库、监听 `--http`，readiness 返回 503 `standby`，其他请求一律 503，不绑定 gRPC 端口（节点会转去连现有面板）、不入 mesh、不跑任何后台循环，因此不会写入。**在旧 panel 停止前，绝不能不带 `--standby` 启动新 panel**。CA 来自备份，节点继续信任它。
2. 在旧 panel 的节点页（或 `PUT /api/v1/nodes/panel-endpoints`）添加新 panel 的 gRPC 地址，例如 `new.example.com:7001`。panel 把地址写入监听证书 SAN 并推送给所有节点；节点保存到 `panel-endpoints.json`，原来的 `--panel` 永远排在最后作为兜底。
3. 等节点页显示每个节点都已拿到新列表。显示“不支持”的节点 agent 太旧，先升级；否则它只会连原地址。在“备用面板 HTTP 地址”（`PUT /api/v1/nodes/panel-backends`，`{backends: [...]}`）提前填写新面板的直连 HTTP/HTTPS origin，例如 `http://100.64.0.9:7000`。地址必须由所有入口可达；不能指向最终又回到同一个中继的公网入口，以免循环。HTTP 只适用于受控 mesh/LAN：面板只接受指向回环、私网、链路本地或 tailnet 字面地址的 `http://` origin，主机名和公网地址必须用有正常证书校验的 HTTPS，否则保存被拒绝。确认每个入口 agent 已升级并保存中继配置、旧入口和新入口的业务证书均就绪。
4. 在旧机执行 `berth-panel backup --final --data-dir <旧目录> --key-file <key> --output final.bdr`：它先退役旧 panel 并等其停止写入，再生成最终快照，因此不需要手工冻结，快照之后不会再有写入。把 `final.bdr` 恢复到新机器的**新目录**（`restore` 拒绝已存在的目录；第 1 步预检用过的目录不能复用），并把 systemd 单元的 `--data-dir` 与 `ReadWritePaths` 指向它；恢复后可再以 `--standby` 启动，standby 启动时会校验主密钥、CA 与数据库。迁回时也必须从当前控制节点取得最新快照，不能直接启用旧机器上遗留的旧数据。
5. 如果同时迁移 Headscale/ingress，先确认 mesh 数据路径不依赖 Headscale 内置的唯一 DERP：它随 Headscale 停止，经 DERP 中继的节点对此期间断开，跨节点健康检查失败，副本只在另一节点上的服务会被撤出路由并返回 503。节点页的“relayed through DERP”警告只覆盖 agent 检查过的路径，需逐对（双向）核实直连 UDP，或有独立运行的中继；否则按维护窗口计划，不能承诺无中断（见 [HANDOFF.md](HANDOFF.md#mesh-data-path-during-a-control-node-move)）。再恢复 Headscale 状态与配置、启动 Headscale 和目标 Traefik，并核对目标的域名 SNI、证书及 Headscale API 可达。可用 `curl --resolve` 指向目标 IP 做证书验证，不能用 `-k` 绕过失败。确认目标路由已加载后再启动新 panel；否则首次 mesh 同步会失败，等待下一轮同步与 agent 退避重连，扩大面板不可用窗口。
6. 确认旧 panel 已停止后，去掉 `--standby` 重启新 panel（提升），先定向验证面板 HTTPS、两个节点重连、路由确认、现有业务域名及数据库读取，再同步 DNS（面板域名、ingress）、Headscale 和镜像仓库地址；它们不随此流程自动迁移。旧入口要继续转发到新控制节点直到旧 DNS TTL 过期，并验证权威解析与实际客户端连接的 IP，再撤除旧入口。旧机上的 panel 已退役，主机重启也只会以 `retired` 状态空转；旧机继续作为节点使用时保留 `berth-agent`，可以 `systemctl disable --now berth-panel`。迁移在提升前放弃时，在旧机执行 `berth-panel retire --undo --data-dir <旧目录>` 后重启旧 panel；新 panel 一旦提升过就不要撤销，旧 panel 会在第一个节点连上时再次自行退役。
7. 新 panel 稳定后，可把列表改成只含新地址，并在节点的 `/etc/berth/agent.env` 中更新 `--panel`。恢复临时监听、路由与节点角色时，核对两侧实际配置和面板记录一致；验证既有业务容器、数据与下一轮 Cron 后再完成收尾。

控制面始终只有一个 SQLite 写入者。升级后的入口 agent 内置 HTTP 中继：旧 panel 停止前先报告 readiness 503，中继在没有健康面板时短暂排队，待新面板 `/api/v1/healthz` 返回 200 后发送。中继只在面板明确返回非 200、或连续三次连不上时才把它移出轮转，单次连接抖动不会把请求送到备用面板；`--standby` 的面板始终返回 503，不会被选中。它不会重放已经尝试发送的写请求；队列容量、等待预算、客户端超时或连接中断仍会导致真实错误。两个 DNS IP 可以在缓存过渡期共存，前提是两个入口都继续把请求转发给当前面板；DNS 本身不会提供健康检查，也不能让两个 panel 同时写入。现有业务容器仍运行，但公网可用性还依赖入口、证书及 mesh。应分别记录控制面、业务和 mesh 探测结果。

对于计划内短暂切换，可预先部署独立的 [HTTP handoff proxy](HANDOFF.md)，在排空旧请求后暂存新请求，等新面板就绪再发送。该工具不复制数据库、不切换 DNS，也不保护 Headscale TLS 或 Agent 内的预览代理；仍需遵守单写入者约束、队列时限和完整回退流程。

迁移工作节点（而非 panel）时：使用节点页“下线节点”，再次输入节点名确认。它先禁止新调度，再迁移服务；支持的有状态服务会停止写入、复制卷、更新卷与外部端口位置，然后在目标节点重新部署。源卷保留。必须等状态为 `offline`、逐项报告成功并核对数据库读取后再关闭旧机器；`failed` 需要处理失败项，不能当作全部迁走。多副本的 PostgreSQL、MySQL、Redis/Valkey、MongoDB 和 libSQL（D2）按成员逐个迁出，单副本的这几种数据库通过复制迁出，客户端只等一次切换（做法和例外见 5a）；不支持自动迁移的服务明确列出原因。原有 drain 仍只排空无状态服务。

## 5. Cron、Queues 与 KV 的持久性边界

- **Cron 命令**：SQLite 在派发前保存执行目标；agent 将执行凭据写入本地 journal，并保留容器和结果直到 panel 确认。断线或重启后进入 `recovering`，接回原任务；明确找不到或旧 agent 不支持查询时进入 `result_unknown`，不会盲目重跑。恢复后不重放原始 Docker 日志，以免丢失旧脱敏上下文后泄露变量。agent 离线时无法执行超时终止，重启后按原始截止时间立即处理过期任务。永久的 run tombstone 防止旧 ID 再执行，目前需要随任务量监控 journal 的磁盘与启动开销。
- **HTTP Cron**：冷启动时若目标 agent 尚未连接，任务保持 `queued`，重连后再派发，等待中可以取消。派发后没有可靠响应时是 `result_unknown`，HTTP 接收方可能已完成外部操作；包括底层断线重连在内都不自动重试。应用应自行使用稳定业务标识实现幂等。
- **Cron 记录与清理**：每个任务/环境保留最近 50 条记录，并额外保留所有 `queued`、`running`、`recovering` 和 `result_unknown` 元数据。`result_unknown` 是终态；其元数据保留到所属任务/环境删除，以免丢失原节点和执行 ID。反复出现未知结果会增加数据库占用，日志仍按最近 20 条/7 天限制清理。预览归档/删除会按原租户、节点和 run ID 主动清理包括旧迁移记录在内的残留任务，不依赖下一次 Hello；无法确认清理时保持归档中，清理成功也不改变未知执行结果。
- **Queues / Alarms**：成功返回前在同一 Valkey 连接等待本机 AOF fsync。失败返回 `durability_unknown` 并带 `x-should-retry: false`，表示可能已经写入，客户端不能盲目重试；发送者应保留稳定 `dedup_id` 并先核对结果。仍然是至少一次投递，业务处理需幂等。
- **直接 Redis KV**：保持 `appendfsync everysec`，没有逐请求落盘确认。KV、队列、闹钟仍共用项目内存配额，KV 写满可能影响任务写入。
- **存储故障**：SQLite `synchronous=FULL`、agent journal 和任务 AOF 确认都只保证本地持久化，不提供磁盘或节点丢失时的副本。S3 灾备的可恢复时间点是最后一份成功备份；项目 Valkey 和应用数据需要单独备份。

## 5a. 托管数据库：节点计划下线和节点丢失

只讲运营动作。机制见 ARCHITECTURE.md §16b "Replicated databases" 和 §10 "Node roles"，接口见 API.md "Replicated database members" 与 "Forced promotion"。

**计划内：下线节点或改地域。** 节点页“下线节点”和服务的 `deployment_regions` 变更对 PostgreSQL、MySQL、Redis/Valkey、MongoDB 和 libSQL 都按成员移动，不丢数据：新成员先在目标节点复制，主节点用一次切换让位（PostgreSQL、MySQL 的代理暂存查询；Redis 客户端在切换时可能收到一次 `READONLY`，重连重试），再移除旧成员。**单副本数据库**也这样走，临时多一个成员，结束时仍是一个副本；真机测试里 100 MB 的 MySQL 迁移 0 次写失败、最长间隔 5 秒。还是复制卷（会停写，时间随数据量增长）的情况：数据库没在运行、本身不复制（单成员的项目 Valkey、没有副本的 D2）、没有成为过成员的容器、数据库在该节点上保留了外部访问端口（单副本 PostgreSQL 开了外部访问时 13–22 秒不可用，是这一类），以及第二个成员起不来（没有容量，或主节点只发布在回环上）；每一项的原因会写在该节点的下线报告里。`deployment_regions` 的第一项是首选主节点地域，每次部署后主节点回到那里（没有可用副本时留在原处并在事件里说明）。

**节点丢失（没有计划）：** 看谁的主节点在那台机器上。

| 数据库 | 会发生什么 | 要不要人工操作 |
|---|---|---|
| Redis / Valkey（复制） | 节点离线超过 `--offline-grace`（默认 2 分钟）后，面板提升数据最新的副本；写入在这段时间失败。只在所有可达副本都已断开主节点时提升 | 不用 |
| libSQL（D2，有副本） | 同上，在宽限后自动提升 | 不用 |
| MongoDB（副本集） | 副本集自己选举，真机上约 11 秒的间隔，0 次写失败 | 不用 |
| PostgreSQL、MySQL（复制） | **不会自己切换**：没有第三方见证，面板分不清节点丢了还是链路断了。写入在等：ProxySQL 暂存查询，PgBouncer 排队的写入等满约 2 分钟后失败 | 要。**所有者**强制提升一个副本，最早在 `--offline-grace` 之后 |
| 单副本（任何种类） | 节点回来之前不可用（真机上单副本 MySQL 直到节点回来才恢复） | 节点回来，或从备份、PITR 恢复到新数据库 |

**强制提升 PostgreSQL / MySQL 的步骤：**

1. 确认节点真的丢了（机器断电、销毁），而不是网络断了：面板里该节点显示离线，且 agent 没有连接。强制提升会丢掉原主节点没复制出去的写入，原主节点之后写的数据也会被丢弃。
2. 数据库页的成员卡片会列出每个副本的位置、落后多少和是否可达，并给出“提升副本…”。只有所有者能点，只有浏览器会话能调用（`GET`/`POST .../database/promotion`、`/database/promote`），OAuth 令牌和 CLI 不行。
3. 选数据最新的可达副本。选了落后的，要勾选接受丢失并输入对话框里给出的确认短语（`promote <slug> member <n>`，落后时是 `... and lose <n> <单位>`）。
4. 提示不能提升时读 `blockers`：节点还没超过宽限、有成员仍在从原主节点复制（它还活着，只是面板连不上）、有成员自称主节点、有部署或恢复占着这个服务。先解决，不要绕过。
5. 提升完成后：新主节点接管，原主节点和比它更新、或无法确认的成员被标成 `syncing`，之后会重新复制；`warnings` 列出没做完但不影响结果的步骤。真机测试：PostgreSQL 8 秒完成，0 字节丢失，PgBouncer 队列里的一个写在等满 2 分钟后失败，其余立即恢复；MySQL 0 个事务丢失，ProxySQL 暂存的写入完成。提升会先等最多 90 秒，让原主节点代理的健康检查放开服务的部署槽；已经有部署在运行时立即拒绝。
6. 提升之后的部署会跳过还没回来的成员，不会因为它们卡住（真机：57 秒，0 次写失败）。

**原主节点回来时的隔离。** 节点重新连上，面板先于一切处理：记录为副本或 `syncing`、却仍自称主节点的成员被隔离（PostgreSQL 拒绝并断开客户端连接，MySQL 设 `super_read_only`，Redis 被降级为跟随者），它所在节点的 PgBouncer 改指新主节点，并排一次部署用新主节点的数据重做这个成员。原主节点不会以主节点身份回来，它在失联期间收下的写入会被丢弃。真机上隔离在 agent 重连后约 3–9 秒内完成。如果某次提升已经执行、面板却没来得及记录（面板在两步之间停了），面板先补记，再隔离。

**已知限制。**

- PostgreSQL 和 MySQL 的强制提升只能人工做；没有自动版本。异步复制决定了丢失窗口。
- 同一种数据库的两个库不带前缀地连到同一个应用时，后连的覆盖 `<KIND>_URL`（和 `<KIND>_READ_URL`）。

**读地址。** PostgreSQL、MySQL、Redis/Valkey 的连接变量旁边有 `POSTGRES_READ_URL`、`MYSQL_READ_URL`、`REDIS_READ_URL`。它指向离应用最近的副本（同节点、同地域、任一副本，最后才是主节点），落后超过 `--db-read-max-lag`（默认 30 秒）或不复制的副本会被摘掉。刚写完就要读到的数据用主地址，读地址不保证读到自己的写入。单副本数据库也有这个变量，指向它的主库。节点丢失时它自然退到主库或剩下的副本，不需要操作。升级后要在数据库的下一次部署后才生效，见 [DEPLOYMENT.md](DEPLOYMENT.md) "Upgrades and offline installation"。

## 5b. 租户备份口令加密、一键恢复/下载与业务卷备份

除上述控制面 `.bdr` 灾备外，各组织可在「组织设置 → 备份存储」配置面向数据库、PostgreSQL PITR 与业务数据卷的租户级 S3 备份加密和恢复能力：

- **口令信封加密（`BERTHBK1`）**：组织所有者可通过 `POST /api/v1/orgs/{org}/backup-target/encryption`（或 `berth org backup-encryption-set --passphrase-file`）配置或轮换至少 16 位的备份加密口令。系统使用 Argon2id 派生 KEK 并以分帧 XChaCha20-Poly1305 加密所有后续数据库转储、PITR 基础备份/WAL 归档与业务卷归档；每次轮换递增 `key_version`，历史密钥版本保持可用以解密旧备份，且支持离线 CLI 解密。
- **一键数据库恢复与受审下载**：所有者可在服务的「备份」页或通过 `berth service backup-restore` 将成功的数据库备份一键恢复到**新数据库**（不覆盖原库）；也可通过 `berth service backup-download` 申请一次性短时下载令牌获取原始密文（`raw`）或服务端解密流（`decrypted`，需 `secrets:reveal` 权限与审计记录，流式校验失败时立即中止传输）。
- **应用数据卷备份与恢复**：挂载命名卷的普通服务支持在「备份 → 卷设置」配置一致性模式（`online` 在线备份或 `quiesce` 静默停写备份）及 `exclude_globs` 排除模式，并按计划或手动备份至组织 S3；恢复支持克隆为新服务（`clone`）或按代次切换的原地恢复（`in_place`，经 `service_volume_generations` 单调代次安全切换并在失败时回滚）。

## 6. 已执行的恢复验证

测试覆盖真实 SQLite 登录状态、变量解密和原节点证书信任；错误密钥、损坏/截断归档、符号链接、重复恢复与权限；真实 S3 上传读回、下载恢复和 CA 前缀内保留清理。S3 测试使用 VaultS3，保留测试仅模拟对象时间，读写删除都是真实请求；其他 S3 服务需在启用时跑一次上述上传演练。

真实 Docker 测试还覆盖 Valkey 强杀后消息/ACK/重试/闹钟状态恢复、AOF 关闭和磁盘写满拒绝成功；Linux DinD 测试覆盖执行中的 panel 强杀重启后接回同一 Cron 容器，以及恢复后的取消，外部副作用计数保持一次。这些验证不等同于生产切换或整机灾难演练。
