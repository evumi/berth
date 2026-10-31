# Berth

一个轻量的自托管 PaaS。把 GitHub 仓库、Docker 镜像或 docker-compose 部署到自己的服务器上：不停机发布、自动 HTTPS、PR 预览、多服务器、多组织隔离。

- 控制面（`berth-panel`）是一个 Go 二进制：API、界面（内嵌的 TanStack Start SPA）、SQLite、部署编排、证书、节点 gRPC 服务。常驻内存约 30 MB。
- 独立终端客户端 `berth` 位于 [`cli/`](cli/README.md)：浏览器 PKCE / 设备码登录、令牌自动刷新，`berth <组> <动作>` 命令覆盖面板的全部 CLI 路由（项目与环境、服务、部署与回滚（可等待并跟随构建日志）、运行日志流、交互终端、SQL 查询与交互提示符、变量与配置、数据库、Cron、KV、队列、存储、Worker、GitHub、节点与平台管理），`--table` 人类可读输出、签名校验的自更新和 JSON API；独立 Go 模块，通过公开接口连接面板。
- 每台服务器跑一个 `berth-agent`，通过 mTLS 连回控制面，操作本机的 Docker 和 BuildKit。
- 入口是 Traefik（file provider，由 agent 原子写入）；证书由控制面用 lego 统一签发。
- 多服务器之间用自建 Headscale + Tailscale 客户端组内网；UDP 被挡时走 HTTPS 443 中继。

设计和约定见 [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md)，接口见 [docs/API.md](docs/API.md)，硬性规则见 [AGENTS.md](AGENTS.md)。平台服务（Cron / Config / KV / Queues / Alarms，按项目开关）的一期、二期设计见 [docs/PLATFORM-SERVICES.md](docs/PLATFORM-SERVICES.md)。

## 能做什么

- **部署来源**：GitHub 仓库（有 Dockerfile 就用，没有就用 Railpack 自动识别）、Docker 镜像、docker-compose 导入、7 个内置模板（Blog、Image Studio、Evumi、Uptime Kuma、Vaultwarden、Memos、VaultS3），另支持远程模板目录。
- **不停机**：所有类型都是"新版本健康检查通过后再切流量"，支持蓝绿（默认）、滚动、金丝雀；有状态服务用先停后起。失败自动回滚，可以一键回到任意历史版本。
- **PR 预览**：连上 GitHub App 后，每个 PR 一个独立环境和地址，PR 里自动评论链接；fork 来的 PR 要成员批准才部署；默认 24 小时无成功访问后删除容器和数据，保留配置；点击恢复后重新创建空数据，访问链接不会自动分配资源。预览变量独立，默认不继承生产变量。
- **数据库**：Postgres / MySQL / Redis / MongoDB / libSQL，部署项目时选择是否添加；凭据自动生成，连接地址注入到关联的服务；每天备份到 S3。
- **多组织隔离**：每个查询都带组织 ID；变量按组织信封加密、默认隐藏、成员可逐项查看，日志自动脱敏；每个项目环境一个独立网络；存储卷名只由服务端 ID 组成；构建缓存按组织隔离；节点上用 iptables 禁止用户容器访问内网和宿主机；有 gVisor 时用户容器默认跑在 gVisor 里。
- **项目配置**：每个项目每个环境一份 JSON（功能开关、限额、地址等，不放机密），页面上看差异后保存、可回滚；应用通过注入的 `BERTH_CONFIG_URL` 和 `BERTH_CONFIG_TOKEN` 从本机 agent 读取，支持 ETag 和长轮询，控制面停了也能读；预览创建时复制生产的配置。
- **KV、队列和闹钟**：按项目开关，共用每个项目一个平台托管的 Valkey，预览和生产的数据互不可见。KV 用任意 Redis 客户端连 `BERTH_KV_URL`。队列用法照 Cloudflare Queues：发消息、推送（成批 POST 到服务，带签名，非 2xx 按退避重试，用完次数进死信，可在页面重放）或拉取；闹钟照 Durable Object 的 `setAlarm`，按 key 设置、覆盖、取消，到点 POST 给环境的闹钟目标。投递由各节点的 agent 直接做，控制面停了也照常投递。SDK：npm `@evumi/berth`、Go `sdk/go/berth`。
- **Cloudflare Queues REST 兼容**：在 Worker 之外用 Cloudflare Queues REST API 的代码（curl、fetch、官方 `cloudflare` SDK 的 push / bulkPush / pull / ack）只换地址和令牌就能用：平台内的应用用 `$BERTH_CONFIG_URL/client/v4` 和 `BERTH_CONFIG_TOKEN`，平台外用面板地址加 `/client/v4` 和项目设置里创建的 API 令牌（限定一个环境和发送 / 消费权限，可设过期、只显示一次、可吊销）。
- **定时任务（Cron）**：项目设置里打开后，按 UTC 的 cron 表达式定时跑服务的命令（用当前线上镜像起一次性容器，变量、资源、gVisor 同服务，日志脱敏）或调用服务的 HTTP 路径（带 `Berth-Signature` 签名）；可在仓库根目录的 `berth.json` 里声明（随部署生效、回滚也回滚），兼容 `vercel.json` 的 `crons`；上一次没跑完就跳过、面板停机后最多补跑一次、可立即运行和取消。`berth.json` 的 `predeploy` 在切流量前用新镜像跑一次（比如数据库迁移），失败则旧版本继续服务。
- **HTTPS 证书**：平台管理生成域名，项目管理自定义域名；两处均支持 Cloudflare、阿里云 DNS 和腾讯云 DNSPod，批量申请域名/通配符证书，自动续期和匹配复用；状态无需刷新即可更新。配置和权限见 [HTTPS 指南](docs/PROJECT-HTTPS.md)。
- **数据库 Data 页**：成员可在线分页浏览数据，只执行固定读取操作，不开放任意 SQL 或公共 Studio 端口。
- **运维**：实时日志、构建日志、CPU/内存/网络图表、通知（webhook / Slack / Telegram / 邮件）、配额、审计日志。
- **任务恢复与控制面灾备**：Cron 命令在断线/重启后查询原容器接回结果，不盲目重跑；队列和闹钟成功返回前确认本机 AOF 落盘。控制面可用独立密钥加密备份到 S3，上传前完整恢复验证，支持 CLI 恢复到新目录；配置与边界见 [恢复指南](docs/RECOVERY.md)。

### 平台变量只用于服务端

Config、KV、Cron、Queues、Alarms 和对象存储的绑定变量只在服务容器和一次性任务启动时注入，不会自动传入构建。`BERTH_CONFIG_TOKEN`、含密码的 `BERTH_KV_URL`、`BERTH_SIGNING_SECRET`、平台生成的 `CRON_SECRET` 和 `BERTH_S3_*` 访问凭据都用于服务端，普通变量的「查看」接口也不会返回它们。

浏览器需要 KV 数据时，由应用后端读取、校验访问权限，再返回所需字段；纯静态前端需要配套后端接口。KV 连接变量和密码不下发到浏览器。这个接入边界与 [Cloudflare Worker 内读取 KV](https://developers.cloudflare.com/kv/api/read-key-value-pairs/) 一致；[Vercel Redis](https://vercel.com/docs/redis) 通过集成向项目注入连接凭据。

`@evumi/berth-config` 和 `@evumi/berth` 用在服务端代码，包括服务端组件、API 路由或 Worker。不要把平台变量复制到 `NEXT_PUBLIC_*`、`VITE_*`、打包器 `define`/环境变量映射、HTML、响应 JSON 或客户端 props。用户自行配置的构建变量仍可能被应用打包进前端；标记为 BuildKit secret 只控制传输方式，不能阻止应用代码把值写进产物。

## 本地开发（单机）

需要 Docker。Go 用 `GOTOOLCHAIN=auto`（go.mod 固定了工具链版本），前端用 pnpm。

```sh
make web            # 构建前端并嵌入 panel
make build          # bin/berth-panel, bin/berth-agent
make dev-up         # 开发用 Traefik：:18080 / :18443，API 127.0.0.1:18082，metrics :18083

./bin/berth-panel --data-dir .berth/panel --http 127.0.0.1:7000 --grpc 127.0.0.1:7001 --no-acme
# 第一次启动没有节点时，会把加入令牌写到 .berth/panel/bootstrap-join.env
set -a; . .berth/panel/bootstrap-join.env; set +a
./bin/berth-agent enroll --panel 127.0.0.1:7001 --token "$BERTH_JOIN_TOKEN" --ca-sha256 "$BERTH_CA_SHA256" --data-dir .berth/agent
./bin/berth-agent run --panel 127.0.0.1:7001 --data-dir .berth/agent --traefik-api http://127.0.0.1:18082 --traefik-metrics http://127.0.0.1:18083/metrics
```

打开 http://127.0.0.1:7000 完成初始化。没有域名时，应用地址是 `<服务>-<环境>-<组织>.127.0.0.1.sslip.io`，本地访问用
`curl -k --resolve <host>:18443:127.0.0.1 https://<host>:18443/`。

前端单独开发：`cd web && pnpm dev`（代理到 :7000），或 `pnpm dev:mock` 不需要后端。

测试：

```sh
make test           # go test ./...
make test-docker    # 需要 Docker 的集成测试（BuildKit、Railpack、Headscale、MinIO、east-west 等）
cd web && pnpm typecheck && pnpm build && pnpm screenshots && pnpm e2e:real
```

## 服务器安装

安装脚本把一台新的 Linux 服务器（amd64 / arm64，systemd，已装 Docker Engine）装成控制节点：面板、本机 agent、Traefik 和 gVisor。构建产物公开存放在 R2，无需 GitHub 令牌；仓库仍可保持私有。从 `https://releases.evumi.dev/berth/latest.json` 查看稳定版本，将下面的 `vX.Y.Z` 替换为该版本：

```sh
curl -fSLo install.sh https://releases.evumi.dev/berth/vX.Y.Z/install.sh
sudo sh install.sh --version vX.Y.Z
```

脚本也列在签过名的 `SHA256SUMS` 里，可以先下载校验、阅读再执行。历史版本镜像保留当时的原始脚本；切换到 R2 之前发布的脚本仍走 GitHub，可使用 `--from-dir` 离线安装。

脚本按顺序：检查 root、架构、systemd、Docker、`/dev/net/tun`（只有多服务器组网需要，缺了只警告）、端口 80/443/7000/7001 和磁盘；下载最新发布（`--version vX.Y.Z` 指定版本），先校验 `SHA256SUMS` 的签名（装了 `minisign` 时，用内置的发布公钥；`--require-signature` 时没签名或没 minisign 就停）和每个文件的 sha256，校验通过之前不运行任何下载的程序；然后安装、启动并注册本机节点，最后打印面板地址。

- **离线安装**：把发布里的 `berth_<版本>_linux_<架构>.tar.gz`、`SHA256SUMS`（和 `SHA256SUMS.minisig`、`install.sh`）放到一个目录，`sudo sh install.sh --from-dir <目录>`。
- **参数**（都会记在 `/etc/berth/install.env`，重跑时沿用；传空值如 `--domain ''` 清掉）：`--domain berth.example.com`（一开始就绑面板域名，立即申请证书）、`--acme-email`、`--base-domain apps.example.com`、`--public-ip`（默认自动探测：默认路由的公网地址，否则云厂商元数据）、`--http`（默认 `0.0.0.0:7000`）、`--data-dir`（默认 `/var/lib/berth`）、`--no-traefik`（自带 Traefik 时）、`--no-gvisor`。没装 Docker 时加 `--install-docker`（用 get.docker.com）。
- **gVisor**：默认安装（Debian/Ubuntu 用 gVisor 官方签名的 apt 源，其他系统用官方发布包并校验 sha512），用 `berth-agent setup-runtime` 把 `runsc` 合并进 `/etc/docker/daemon.json`（保留原有配置，旧文件留作 `.bak`），重启 Docker 后用一个测试容器确认能跑。机器上已经有容器在跑而 Docker 没开 `live-restore` 时，重启 Docker 会让它们重启，脚本先问（`--yes` 不问；没有终端时跳过并说明怎么补做）。内核或虚拟化不支持 gVisor 时只警告，用户容器继续用 runc。已有节点补装：控制节点重跑安装脚本（`--gvisor` 取消之前的 `--no-gvisor`），其他节点执行 `curl -fsSL https://<面板域名>/install.sh | sudo sh -s -- --gvisor-only`。

装完后：

1. 打开 `http://<服务器 IP>:7000` 创建第一个管理员（在这之前，能访问这个端口的人都能抢先创建，所以装完马上做）。
2. 把域名（如 `berth.example.com`）的 A/AAAA 记录指向这台服务器。
3. 「设置 → 平台 → 面板域名」填入域名：先检查 DNS（显示解析到的地址和期望的入口节点地址），保存后自动申请证书（Let's Encrypt HTTP-01，经入口节点的 Traefik；配了 `BERTH_CLOUDFLARE_TOKEN` 时预览通配符走 DNS-01）。
4. 证书签发后点「切换到 https://berth.example.com」。之后安装脚本、加入节点命令、预览登录跳转、GitHub 链接都用新地址；会话按域名区分，需要在新地址重新登录。节点连接的 gRPC 地址不变。节点安装脚本只通过 https 提供，所以要绑好域名后才能加入其他节点。
5. 防火墙关掉 7000（或重跑安装脚本加 `--http 127.0.0.1:7000`）；可选打开「只允许通过域名访问」：用 IP 或 http 访问会跳转到域名（`localhost` / `127.0.0.1` 除外，供 SSH 隧道救急）。

在界面里创建了 GitHub App 的话，切换后到「设置 → 平台 → GitHub App」点「更新 Webhook 地址」（通过 GitHub API 自动改），再按提示到 GitHub 的 App 设置里把 Setup URL 和 Callback URL 改成新地址（GitHub 没有改这两项的 API），改完点「我已在 GitHub 上更新」。
域名填错把自己锁在外面时：`systemctl stop berth-panel`，执行 `sudo -u berth berth-panel --data-dir /var/lib/berth/panel --reset-panel-domain`，再 `systemctl start berth-panel`，就回到 `http://<IP>:7000`。

装好的东西：

| 位置 | 内容 |
|---|---|
| `/opt/berth/berth-panel` | 面板二进制，目录归 `berth` 用户：面板自升级时把新版本写在旁边再原子替换，旧的留作 `berth-panel.prev`。`/usr/local/bin/berth-panel` 链接到它 |
| `/usr/local/bin/berth-agent` | agent（root 运行，自升级同样留 `.prev`） |
| `/var/lib/berth/panel`、`/var/lib/berth/agent` | 数据（0700）；新节点下载的 agent 在 `panel/agent-binaries/` |
| `/etc/berth/panel.env`、`agent.env` | 启动参数（0600）。安装脚本每次重写 `BERTH_*_ARGS` 一行；自己加的参数写在 `BERTH_PANEL_EXTRA_ARGS` / `BERTH_AGENT_EXTRA_ARGS`，密钥（如 `BERTH_SMTP_PASSWORD=`）单独一行，重跑都会保留 |
| `berth-panel.service`、`berth-agent.service` | `Restart=always`（自升级后以退出码 75 退出，由 systemd 拉起新版本）。面板以 `berth` 用户运行，带 systemd 沙箱，只能写自己的数据和二进制目录；它单机时不需要 Docker（只有 `--registry` 用到，届时把 `berth` 加进 `docker` 组）。agent 要操作 Docker、iptables 隔离规则和 tailscale，所以是 root |
| 容器 `berth-traefik` | 固定版本的 Traefik，host 网络，80/443，API 和 metrics 只在 127.0.0.1 |

- **重跑**：同一条命令随时可以重跑，用于修复或升级：数据保留，版本变化时先停面板、把数据库备份到 `panel/backups/install-pre-*.db`（保留 3 份）再换二进制；没变的东西不重启。不会装比现有更旧的版本（`--allow-downgrade` 例外）。
- **日志**：`journalctl -u berth-panel -f`、`journalctl -u berth-agent -f`、`docker logs -f berth-traefik`。
- **卸载**：`sudo sh install.sh --uninstall` 停掉并删除服务、Traefik 和二进制，保留数据、设置、gVisor 和应用容器（再装一遍就接上）；加 `--purge` 连数据、Berth 的应用容器/网络/卷、以及安装脚本加的 gVisor 和 daemon.json 里的 runsc 一起删（先确认，`--yes` 不问）。

其他节点：在界面「节点 → 添加节点」拿到一行命令（令牌只显示一次），在新服务器上以 root 执行：

```sh
curl -fsSL https://berth.example.com/install.sh | sh -s -- --panel berth.example.com:7001 --token <令牌> --ca-sha256 <指纹> [--ingress]
```

脚本会检查 Docker 和 `/dev/net/tun`，校验并安装 agent，注册节点，装 gVisor（`--no-gvisor` 跳过），写 systemd 服务；入口节点还会启动 Traefik（80/443）。控制节点的 7001/tcp 要对它们开放。

多服务器需要再配（加在 `/etc/berth/panel.env` 的 `BERTH_PANEL_EXTRA_ARGS`，密钥写成单独的环境变量行）：

| 功能 | 参数 |
|---|---|
| 节点内网 | `--headscale-url`、`BERTH_HEADSCALE_API_KEY`、`--headscale-login-server`、`--headscale-public-host`、`--derp-host`；控制节点放行 UDP 3478 |
| 镜像仓库 | `--registry`、`--registry-addr` |
| 多个入口节点 | `--http <控制节点内网 IP>:7000` |
| 预览环境通配符证书 | `BERTH_CLOUDFLARE_TOKEN` |
| GitHub App | 不用参数：平台管理员在「设置 → 平台 → GitHub App」（或团队设置里没有 App 时的提示卡片）点「创建 GitHub App」，跳到 GitHub 确认后凭据自动加密保存，立即生效、不用重启。之后每个团队在「设置 → GitHub 连接」或新建服务时点「连接 GitHub」，选账号和仓库并确认 GitHub 身份即可。无界面安装也可以用参数指定已有的 App：`--github-app-id`、`--github-app-slug`、`--github-private-key`、`--github-webhook-secret-file`，再加 `--github-client-id` 和 `--github-client-secret-file`（或 `BERTH_GITHUB_CLIENT_SECRET`）开启连接时的 GitHub 身份验证；给了 `--github-app-id` 就以参数为准，界面只读。GitHub Enterprise 或本地模拟器用 `--github-api-url`、`--github-url` |
| 邮件通知 | `--smtp-host`、`--smtp-user`、`--smtp-from`、`BERTH_SMTP_PASSWORD` |
| 静态 git 克隆令牌（可选） | `BERTH_GIT_TOKEN` 或 `--git-token-file`，必须同时给 `--git-token-hosts`（逗号分隔，主机名精确匹配，含端口）和 `--git-token-orgs`（逗号分隔的组织 id）；只在仓库主机和组织都在名单里时才带上，否则匿名克隆。缺任一名单时令牌不生效。没走 GitHub App 的服务（包括 App 连接被移除的）也一样 |

所有密钥都从文件或环境变量读，不从命令行参数读。

### 国内服务器的下载配置

每个运行 agent 的节点都要配置自己的下载来源。Docker Hub、GHCR 和 GitHub Release 使用不同通道；镜像站能否访问、是否允许某个镜像、下载速度都应从实际节点验证，403 或超时时可移除失效来源、调整顺序或回退官方源。

**Docker Hub**：把 `registry-mirrors` 合并进现有 `/etc/docker/daemon.json`，保留 `runtimes.runsc`、`default-runtime`、`features`、日志等其他字段。下面只展示要合并的字段，示例站点在本次节点验证中可用，其他地域需单独测试：

```json
{
  "registry-mirrors": [
    "https://docker.1panel.live",
    "https://docker.m.daocloud.io"
  ]
}
```

保存后执行 `sudo systemctl reload docker`，用 `docker info` 检查 Registry Mirrors。此列表只用于 Docker Hub；移除该字段并 reload 可恢复官方源，保留原来的其他配置。Berth 当前会把这里的管理员 HTTPS Docker Hub mirrors 传给独立 BuildKit，用于构建时的 Docker Hub 基础镜像；配置变化在 BuildKit 空闲重建后生效，缓存保留。

**GHCR**：Docker 29.1.3 的 **containerd image store** 支持独立 registry 配置。先执行：

```sh
docker info -f '{{ .DriverStatus }}'
```

输出应包含 `io.containerd.snapshotter.v1`。旧的 overlay2 image store 不适用这个方法；切换存储后端会影响现有镜像/容器的可见性，应单独规划迁移。

在 `/etc/docker/certs.d/ghcr.io/hosts.toml` 写入以下配置；目录不存在时创建，已有同名文件先备份再合并，保留目录内原有证书。这个路径适用于安装器使用的系统 Docker：

```toml
server = "https://ghcr.io"

[host."https://ghcr.nju.edu.cn"]
  capabilities = ["pull"]
  skip_verify = false
```

原来的 `ghcr.io/owner/image:tag` 或 `@sha256:...` 引用保持不变。`pull` 只让镜像站提供已确定 digest 的 manifest 和 blobs，tag→digest 仍由官方 GHCR 解析；先尝试镜像，官方源保留为后备，切换仍受错误类型和请求时限影响。因此官方 tag 解析端点仍需可达；公共镜像配置不授予 `resolve` 或 `push`。本次节点对公开 libsql 镜像验证了 NJU 与官方 index digest 一致，512 KiB blob 样本约为 266 KiB/s，对照官方约 34 KiB/s；这只是当次结果，不保证持续速度，也不代表 NJU 的 Docker Hub 服务可用。

这个文件在新拉取时重新读取，**无需重启 Docker**。备份或移走自己新增的 `hosts.toml` 后，新拉取恢复官方源；已创建的请求不会因修改文件自动切换，以新一次拉取验证。保持 HTTPS 和正常证书验证，不添加 `insecure-registries`、认证 header 或客户端私钥。Docker 29 按 host 绑定 GHCR 的 RegistryAuth 凭据，不把它们提供给不同 host 的镜像站；公共镜像仍能看到请求的仓库路径和 digest。配置对整个 `ghcr.io` 生效，不能自动排除私有仓库，因此需要访问私有 GHCR 镜像的节点应使用官方源或受信任的内部镜像服务。

**BuildKit 的 GHCR 下载需要单独配置**：Berth 的独立 BuildKit 不读取宿主机的 `ghcr.io/hosts.toml`。在每个构建节点的 agent systemd drop-in 中设置：

```ini
# /etc/systemd/system/berth-agent.service.d/buildkit-ghcr-mirrors.conf
[Service]
Environment="BERTH_BUILDKIT_GHCR_MIRRORS=https://<trusted-ghcr-mirror>"
```

多个 HTTPS 来源用逗号分隔，按顺序尝试，官方 GHCR 保留为后备。执行 `systemctl daemon-reload`，等活跃部署完成后重启 `berth-agent`；下次构建会在组织的 BuildKit 空闲时更新配置，保留缓存卷。移除该环境变量、重新加载并重启 agent 后恢复官方 GHCR。配置只从 agent 进程读取，在项目构建变量里设置同名变量不会改变下载来源。该入口同时覆盖 Railpack frontend 和构建中的 `FROM ghcr.io/...`；不会改变镜像引用或固定 digest。

**BuildKit mirrors 具有 pull 和 resolve 权限**，能够为未固定 digest 的标签提供解析结果；其权限比上面的 Docker `pull` 配置更大，因此不会自动导入 Docker 的 GHCR hosts 文件。仅配置明确受信任的镜像服务。配置对整个 GHCR 生效，镜像站能看到仓库路径和 digest，不能自动排除私有仓库；不会把 GHCR 或推送仓库凭据转交给不同 host 的镜像站。保持 TLS 证书校验，不支持 URL 内凭据、查询参数或 insecure 设置。BuildKit 上游 resolver 的重定向仍可能降级到 HTTP，这个入口不承诺全链路 HTTPS。Docker 的独立权限语义见 [Docker 29 resolver](https://github.com/moby/moby/blob/docker-v29.1.3/daemon/hosts.go) 和 [containerd registry hosts 文档](https://github.com/containerd/containerd/blob/v2.2.0/docs/hosts.md)。

**mise 的 GitHub Release 下载**：在 `berth-agent.service` 的 systemd drop-in 中设置 `BERTH_GITHUB_RELEASE_MIRROR`，例如已验证可用的 HTTPS 前缀 `https://ghfast.top`。执行 `systemctl daemon-reload`，等活跃部署结束后再重启 agent；应用容器继续运行。该设置只影响固定的公开 mise 资产，下载仍校验 archive 和二进制的 SHA256，不代理 Git 克隆、私有 Berth Release 或容器镜像。移除 drop-in 后重新加载并重启 agent 可回退官方来源。完整配置示例和边界见 [架构文档：部署流程](docs/ARCHITECTURE.md#3-deploy-flow-zero-downtime-all-source-types)。

**项目 Valkey**：仍使用 `valkey/valkey:9.0.6-alpine`，由被调度节点的 Docker daemon 拉取，遵循同一份 Docker Hub mirrors；不改写镜像引用。镜像站返回 403 或速度不佳时需调整节点来源。两台华为云节点的只读抽样中，1Panel/DaoCloud 均返回同一 Valkey index digest；512 KiB 样本约 39–288 KiB/s，官方 Docker Hub 当次连接超时。这不保证持续速度，也不是完整镜像拉取验收。实例初始化失败会在项目功能开关处显示失败并可重试；各阶段预算是拉取 15 分钟、网络 5 分钟、启动 5 分钟、健康检查 120 秒、ACL 初始化 60 秒，不能把其中一个阶段误认为整次创建的总超时。关闭最后一项功能会删除该项目 Valkey 及数据。

## 发布

推送 `v*` 标签（如 `v0.0.1`）触发 `.github/workflows/release.yml`：

1. 前端和 JS SDK 分开校验、并行开始。前端类型检查、单元测试和构建只执行一次；两个 JS SDK 使用标签版本测试并打包一次，生成两处 registry 共用的 npm tarball。
2. 前端产物就绪后，Go 校验（包括两个 Go SDK）与 linux amd64 / arm64 二进制构建并行执行，复用同一份内嵌前端。`go test -race -vet=all` 在同一次编译流程中执行 race 测试和完整 vet 检查，避免先做普通编译的 vet、再做 race 编译。GitHub Release 等待前端、SDK、Go 校验和二进制构建全部成功后才发布：
   - `berth_<版本>_linux_<架构>.tar.gz`：`berth-panel`、`berth-agent`、`agent-binaries/`（两种架构的 agent，供 `--agent-binaries` 给新节点下载）
   - 单独的二进制、控制节点安装脚本 `install.sh`（`scripts/install.sh`）和覆盖它们全部的 `SHA256SUMS`
3. npm 包 `@evumi/berth-config` 和 `@evumi/berth` 只等待各自共享的 JS SDK 校验任务，不等待 Go 测试或二进制构建。npmjs.org（公开）和 GitHub Packages（跟随仓库可见性）并行发布同一份已测试 tarball，不重新安装依赖或构建 SDK。带 `-` 的版本（如 `v0.1.0-rc.1`）标为预发布，npm 用 `next` 标签。npm 可先于二进制发布；面板的公开 R2 更新源仅在全部产物上传并校验后公布新版本。

并行执行缩短等待时间，不会直接减少计费分钟；复用前端 / SDK 产物和合并 Go 校验编译才减少重复工作。race 测试仍实际执行（`-count=1`），不使用缓存测试结果替代验证。保留 setup-go 缓存，但 GitHub 的 tag 缓存互相隔离，不能假定下个版本能复用上个版本的缓存。中间产物保留 7 天，这段时间内可以只重跑失败的发布任务，复用已通过验证的产物；具体耗时以 Actions 记录为准。

如果发布脚本本身需要修复，旧 tag 的重跑仍会使用旧脚本。修复 main 后可在 Actions 手动执行「Publish existing SDK artifacts」，填写原标签和 Release run ID。它会确认原 run 对应该标签、SDK 校验成功且包名/版本匹配，再复用原 tarball 补发两处 registry；不会移动标签或重新构建。若 registry 的 latest / next 已是更新版本，会拒绝回退该标签。

仓库需要配置的 Secret：

签名私钥（minisign）由维护者保存在 Bitwarden，仓库 Secret `MINISIGN_SECRET_KEY` 里是同一把；代码里只有公钥（`internal/panel/updates/verify.go`）。

- `R2_ACCESS_KEY_ID` / `R2_SECRET_ACCESS_KEY`：仅限公开发布桶的对象读写凭据；账户、桶名和域名放 Actions 变量，配置见 [R2 发布说明](docs/R2-RELEASES.md)。
- `NPM_TOKEN`：有 `@evumi` 作用域发布权限的 npm automation token。
- `MINISIGN_SECRET_KEY`：给 `SHA256SUMS` 签名（生成 `SHA256SUMS.minisig`），面板升级前用内置公钥（`internal/panel/updates.ReleasePublicKey`）验签。值是 minisign 私钥文件的完整内容；私钥加了密码时再配 `MINISIGN_PASSWORD`。没配时发布照常进行，但会打警告，这个版本面板不会自动升级，只能管理员手动确认「未签名的版本」后安装。签名工具 `tools/release-sign` 会拒绝公钥对不上的私钥。

用发布包部署控制节点：见上面「服务器安装」（`install.sh`，离线时 `--from-dir`）。

## 升级

面板每 6 小时（以及在「更新」页点「立即检查」时）读取公开 R2 的 `latest.json`；开启预发布时也读取 `next.json`，按版本号选择较新版本。发布流程先上传并校验全部文件，再更新版本索引。有新版本时平台管理员会看到「Berth vX 可用」。安装脚本与 CLI 的 `berth update` 也默认走 R2。

1. **更新来源**：默认 `https://releases.evumi.dev/berth`，无需 GitHub 令牌。用 `BERTH_UPDATE_RELEASE_URL` 或面板参数 `--update-release-url` 指定其他可信 HTTPS 发布源。旧版 GitHub 下载及升级令牌配置已下线；数据库迁移会清除保存的升级凭证。旧面板需先升级一次到支持 R2 的版本，之后才会改用 R2。发布桶和 CI 配置见 [R2 发布说明](docs/R2-RELEASES.md)。
2. **升级**：点「升级」。面板下载对应架构的 tar 包和 `SHA256SUMS`，验签名和每个文件的 sha256，跑一次新二进制的 `--version`，用 `VACUUM INTO` 备份数据库到 `<data-dir>/backups/`（保留最近 3 份），把新的 agent 放到 `/downloads/` 的目录（`--agent-binaries`，默认 `<data-dir>/agent-binaries`），然后原子替换自己的二进制（旧的留作 `.prev`）并重启。重启期间面板界面断开几秒到一分钟，应用不受影响。
3. **回滚**：新版本如果迁移失败、60 秒内没起来、或者连续崩溃 3 次，会自动换回 `.prev`、恢复数据库备份和 agent 文件，再由 systemd 拉起旧版本；「更新」页会显示失败原因，自动升级不会再试这个版本。
4. **节点**：面板升级成功后逐台升级 agent：普通节点每批 3 台，入口节点一台一台来，等它带着新版本重连、路由确认后才继续；任何一台失败就停下。离线的节点显示「待升级」（开了自动升级则重连时自动升级）；太老、不认识升级命令的 agent 显示「需要手动升级」和一行命令。
5. **自动升级**（默认关闭）：在「更新」页打开，并设置时间窗口（UTC，默认 03:00–05:00）。只自动安装有签名的稳定版；预发布版要另开「预发布」开关。

面板支持比自己旧一个版本的 agent（协议只做增量扩展），所以升级过程中新旧 agent 可以同时在线。

## 远程模板

除了内置模板，面板默认还读取官方远程模板目录 `https://releases.evumi.dev/berth-templates/v1/latest.json`（由 `evumi/berth-templates` 发布）：启动时后台拉取，之后每 10 分钟刷新，校验大小和 sha256，并按内置模板的同一套规则加载。id 和内置模板冲突时内置优先；拉取失败时保留上一次成功的目录（缓存在 `<data-dir>/template-catalog/`），不影响面板启动和内置模板。用 `BERTH_TEMPLATE_CATALOG_URL` 或 `--template-catalog-url` 换成其他 HTTPS 目录，设为 `off` 只用内置模板。

## 目录

```
cmd/berth-panel, cmd/berth-agent   两个二进制
internal/core                      共享类型和接口
internal/panel/...                 控制面：api, store/sqlite, secrets, auth, deploy, routing, certs,
                                   agentsrv, scheduler, mesh, registry, install, github, previews,
                                   eastwest, compose, templates, databases, backups, notify, quota, webui
internal/agent/...                 节点：docker, build, health, traefik, redact, mesh, eastwest, backup
proto/agent/v1                     控制面 ↔ agent 协议
web/                               前端（TanStack Start SPA 模式）
docs/                              架构与 API
```

## 已知限制

- 没有用真实 GitHub App 跑过端到端（测试用的是模拟的 GitHub API）。fork PR 按 commit 构建依赖 GitHub 的 `refs/pull/*`，需要在真实环境确认。
- 多节点的组网、访问策略、跨节点代理和隔离规则在容器里验证过，还没在两台真实服务器上跑过完整部署。
- gVisor：检测到 `runsc` 就用；没装时用普通 runc，节点页会显示警告。
- 数据库备份只做了备份，恢复按 API 文档里的命令手动执行。
- 旧版本（存储卷名改成按 ID 生成之前）创建的卷不会迁移。


**DNS 配置归属**：Berth 自动生成的 preview 域名在「设置 → 平台 → 平台 Preview HTTPS」配置 Provider，由平台管理员统一签发和续期；实际层级如 `*.team1.preview.example.com`，不能用 `*.preview.example.com` 覆盖两层子域。业务项目自己的域名在「项目 → 设置 → HTTPS 证书」配置，两个作用域的凭据和申请独立，均支持 Cloudflare、阿里云 DNS、腾讯云 DNSPod。配置步骤见 [HTTPS 指南](docs/PROJECT-HTTPS.md)。

**轻函数 Worker**：新建项目选择 Worker，即可在浏览器中编辑 TS 函数、管理 npm 依赖、按文件路由调试、发布 preview 并晋升同一镜像到 production。每个项目环境一个 Bun 容器，支持 `@/` 导入、`__interceptor__` 请求入口与生命周期、SQLite/libSQL 文档查询 SDK；沿用现有 KV、Cron、Queues/Alarms 和 S3。用法与限制见 [轻函数指南](docs/WORKERS.md)，实测数据见 [文档数据库 benchmark](sdk/js-berth/bench/README.md)。
