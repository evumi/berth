# Berth

一个轻量的自托管 PaaS。把 GitHub 仓库、Docker 镜像或 docker-compose 部署到自己的服务器上：不停机发布、自动 HTTPS、PR 预览、多服务器、多组织隔离。

- 控制面（`berth-panel`）是一个 Go 二进制：API、界面（内嵌的 TanStack Start SPA）、SQLite、部署编排、证书、节点 gRPC 服务。常驻内存约 30 MB。
- 每台服务器跑一个 `berth-agent`，通过 mTLS 连回控制面，操作本机的 Docker 和 BuildKit。
- 入口是 Traefik（file provider，由 agent 原子写入）；证书由控制面用 lego 统一签发。
- 多服务器之间用自建 Headscale + Tailscale 客户端组内网；UDP 被挡时走 HTTPS 443 中继。

设计和约定见 [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md)，接口见 [docs/API.md](docs/API.md)，硬性规则见 [AGENTS.md](AGENTS.md)。平台服务（Cron / Config / KV / Queues / Alarms，按项目开关）的一期、二期设计见 [docs/PLATFORM-SERVICES.md](docs/PLATFORM-SERVICES.md)。

## 能做什么

- **部署来源**：GitHub 仓库（有 Dockerfile 就用，没有就用 Railpack 自动识别）、Docker 镜像、docker-compose 导入、9 个开源应用模板（Umami、n8n、Uptime Kuma、Gitea、Ghost、Vaultwarden、Metabase、Memos、VaultS3）。
- **不停机**：所有类型都是"新版本健康检查通过后再切流量"，支持蓝绿（默认）、滚动、金丝雀；有状态服务用先停后起。失败自动回滚，可以一键回到任意历史版本。
- **PR 预览**：连上 GitHub App 后，每个 PR 一个独立环境和地址，PR 里自动评论链接；fork 来的 PR 要成员批准才部署；闲置自动休眠，有人访问再唤醒。预览变量独立，默认不继承生产变量。
- **数据库**：Postgres / MySQL / Redis / MongoDB / libSQL，部署项目时选择是否添加；凭据自动生成，连接地址注入到关联的服务；每天备份到 S3。
- **多组织隔离**：每个查询都带组织 ID；变量按组织信封加密、只写不读、日志自动脱敏；每个项目环境一个独立网络；存储卷名只由服务端 ID 组成；构建缓存按组织隔离；节点上用 iptables 禁止用户容器访问内网和宿主机；有 gVisor 时用户容器默认跑在 gVisor 里。
- **项目配置**：每个项目每个环境一份 JSON（功能开关、限额、地址等，不放机密），页面上看差异后保存、可回滚；应用通过注入的 `BERTH_CONFIG_URL` 和 `BERTH_CONFIG_TOKEN` 从本机 agent 读取，支持 ETag 和长轮询，控制面停了也能读；预览创建时复制生产的配置。
- **KV、队列和闹钟**：按项目开关，共用每个项目一个平台托管的 Valkey，预览和生产的数据互不可见。KV 用任意 Redis 客户端连 `BERTH_KV_URL`。队列用法照 Cloudflare Queues：发消息、推送（成批 POST 到服务，带签名，非 2xx 按退避重试，用完次数进死信，可在页面重放）或拉取；闹钟照 Durable Object 的 `setAlarm`，按 key 设置、覆盖、取消，到点 POST 给环境的闹钟目标。投递由各节点的 agent 直接做，控制面停了也照常投递。SDK：npm `@evumi/berth`、Go `sdk/go/berth`。
- **定时任务（Cron）**：项目设置里打开后，按 UTC 的 cron 表达式定时跑服务的命令（用当前线上镜像起一次性容器，变量、资源、gVisor 同服务，日志脱敏）或调用服务的 HTTP 路径（带 `Berth-Signature` 签名）；可在仓库根目录的 `berth.json` 里声明（随部署生效、回滚也回滚），兼容 `vercel.json` 的 `crons`；上一次没跑完就跳过、面板停机后最多补跑一次、可立即运行和取消。`berth.json` 的 `predeploy` 在切流量前用新镜像跑一次（比如数据库迁移），失败则旧版本继续服务。
- **运维**：实时日志、构建日志、CPU/内存/网络图表、通知（webhook / Slack / Telegram / 邮件）、配额、审计日志。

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

控制节点可以先用 IP 装起来，再在界面里绑定域名：

```sh
berth-panel --data-dir /var/lib/berth/panel --base-domain apps.example.com \
  --acme-email ops@example.com --http 0.0.0.0:7000 --grpc 0.0.0.0:7001 --public-ip <服务器公网 IP>
```

1. 打开 `http://<服务器 IP>:7000` 完成初始化（7000 端口只在装机时临时放开，绑好域名后建议防火墙关掉）。
2. 把域名（如 `berth.example.com`）的 A/AAAA 记录指向入口节点的公网 IP。
3. 「设置 → 平台 → 面板域名」填入域名：先检查 DNS（显示解析到的地址和期望的入口节点地址），保存后自动申请证书（Let's Encrypt HTTP-01，经入口节点的 Traefik；配了 `BERTH_CLOUDFLARE_TOKEN` 时预览通配符走 DNS-01）。
4. 证书签发后点「切换到 https://berth.example.com」。之后安装脚本、加入节点命令、预览登录跳转、GitHub 链接都用新地址；会话按域名区分，需要在新地址重新登录。节点连接的 gRPC 地址不变。安装脚本只通过 https 提供，所以用 IP 装的控制面要绑好域名后才能加入其他节点（本机第一个节点用 `bootstrap-join.env`）。
5. 可选打开「只允许通过域名访问」：用 IP 或 http 访问会跳转到域名（`localhost` / `127.0.0.1` 除外，供 SSH 隧道救急）。

在界面里创建了 GitHub App 的话，切换后到「设置 → 平台 → GitHub App」点「更新 Webhook 地址」（通过 GitHub API 自动改），再按提示到 GitHub 的 App 设置里把 Setup URL 和 Callback URL 改成新地址（GitHub 没有改这两项的 API），改完点「我已在 GitHub 上更新」。
域名填错把自己锁在外面时：停掉 panel，执行 `berth-panel --data-dir /var/lib/berth/panel --reset-panel-domain`，再启动，就回到 `--panel-url`（或 `--http` 地址）。

也可以一开始就用 `--panel-url https://berth.example.com --http 127.0.0.1:7000` 启动（界面里绑定的域名优先，`--panel-url` 一直保留可用）。

控制节点建议用 systemd 跑，自动升级依赖它在面板退出后重新拉起（`Restart=always`）。二进制所在目录要让服务用户可写，面板才能原地替换自己：

```ini
# /etc/systemd/system/berth-panel.service
[Unit]
Description=Berth panel
After=network-online.target docker.service
Wants=network-online.target

[Service]
User=berth
Group=berth
# /opt/berth 归 berth 用户所有：升级时新二进制写在旧的旁边再原子替换，旧的留作 berth-panel.prev
ExecStart=/opt/berth/berth-panel --data-dir /var/lib/berth/panel \
  --panel-url https://berth.example.com --base-domain apps.example.com \
  --acme-email ops@example.com --http 127.0.0.1:7000 --grpc 0.0.0.0:7001
# 可选：无界面安装时的 GitHub 令牌（界面里保存的优先）
# Environment=BERTH_UPDATE_GITHUB_TOKEN_FILE=/etc/berth/github-token
Restart=always
RestartSec=2

[Install]
WantedBy=multi-user.target
```

面板访问 Docker 需要 `berth` 用户在 `docker` 组里（或直接以 root 运行）。不在 systemd 下运行时，面板升级后会用 exec 原地重启自己。

其他节点：在界面「节点 → 添加节点」拿到一行命令（令牌只显示一次），在新服务器上以 root 执行：

```sh
curl -fsSL https://berth.example.com/install.sh | sh -s -- --panel berth.example.com:7001 --token <令牌> --ca-sha256 <指纹> [--ingress]
```

脚本会检查 Docker 和 `/dev/net/tun`，校验并安装 agent，注册节点，写 systemd 服务；入口节点还会启动 Traefik（80/443）。

多服务器需要再配：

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

## 发布

推送 `v*` 标签（如 `v0.0.1`）触发 `.github/workflows/release.yml`：

1. 跑测试：Go vet、`go test -race`、前端类型检查和单元测试、JS SDK 测试。
2. 构建 linux amd64 / arm64 的 `berth-panel`、`berth-agent`（内嵌前端，版本号取自标签），发 GitHub Release：
   - `berth_<版本>_linux_<架构>.tar.gz`：`berth-panel`、`berth-agent`、`agent-binaries/`（两种架构的 agent，供 `--agent-binaries` 给新节点下载）
   - 单独的二进制和 `SHA256SUMS`
3. 发布 npm 包 `@evumi/berth-config` 和 `@evumi/berth`，版本同标签：npmjs.org 一份（公开），GitHub Packages 一份（跟随仓库可见性）。带 `-` 的版本（如 `v0.1.0-rc.1`）标为预发布，npm 用 `next` 标签。

仓库需要配置的 Secret：

签名私钥（minisign）由维护者保存在 Bitwarden，仓库 Secret `MINISIGN_SECRET_KEY` 里是同一把；代码里只有公钥（`internal/panel/updates/verify.go`）。

- `NPM_TOKEN`：有 `@evumi` 作用域发布权限的 npm automation token。
- `MINISIGN_SECRET_KEY`：给 `SHA256SUMS` 签名（生成 `SHA256SUMS.minisig`），面板升级前用内置公钥（`internal/panel/updates.ReleasePublicKey`）验签。值是 minisign 私钥文件的完整内容；私钥加了密码时再配 `MINISIGN_PASSWORD`。没配时发布照常进行，但会打警告，这个版本面板不会自动升级，只能管理员手动确认「未签名的版本」后安装。签名工具 `tools/release-sign` 会拒绝公钥对不上的私钥。

用发布包部署控制节点：

```sh
sha256sum -c SHA256SUMS --ignore-missing   # 和 tar 包在同一目录
tar -xzf berth_v0.0.1_linux_amd64.tar.gz && cd berth_v0.0.1_linux_amd64
./berth-panel --data-dir /var/lib/berth/panel --agent-binaries ./agent-binaries \
  --panel-url https://berth.example.com --base-domain apps.example.com --acme-email ops@example.com
```

## 升级

面板每 6 小时（以及在「更新」页点「立即检查」时）查一次 npm 上 `@evumi/berth-config` 的最新版本（和面板同版本号），有新版本且 GitHub Release 的文件都传完了，平台管理员会在顶部看到「Berth vX 可用」。还在构建中的版本显示「发布中」，稍后自动重查。

1. **GitHub 令牌**：发布在私有仓库 `evumi/berth`，下载需要令牌。在 GitHub 建一个 fine-grained token，只选这个仓库，权限只给 Contents: Read-only，然后在「更新」页保存（只写不读，界面只显示后 4 位）。无界面安装也可以用 `BERTH_UPDATE_GITHUB_TOKEN` 或 `--update-github-token-file`。用 fork 或镜像时改 `--update-repo owner/name`。
2. **升级**：点「升级」。面板下载对应架构的 tar 包和 `SHA256SUMS`，验签名和每个文件的 sha256，跑一次新二进制的 `--version`，用 `VACUUM INTO` 备份数据库到 `<data-dir>/backups/`（保留最近 3 份），把新的 agent 放到 `/downloads/` 的目录（`--agent-binaries`，默认 `<data-dir>/agent-binaries`），然后原子替换自己的二进制（旧的留作 `.prev`）并重启。重启期间面板界面断开几秒到一分钟，应用不受影响。
3. **回滚**：新版本如果迁移失败、60 秒内没起来、或者连续崩溃 3 次，会自动换回 `.prev`、恢复数据库备份和 agent 文件，再由 systemd 拉起旧版本；「更新」页会显示失败原因，自动升级不会再试这个版本。
4. **节点**：面板升级成功后逐台升级 agent：普通节点每批 3 台，入口节点一台一台来，等它带着新版本重连、路由确认后才继续；任何一台失败就停下。离线的节点显示「待升级」（开了自动升级则重连时自动升级）；太老、不认识升级命令的 agent 显示「需要手动升级」和一行命令。
5. **自动升级**（默认关闭）：在「更新」页打开，并设置时间窗口（UTC，默认 03:00–05:00）。只自动安装有签名的稳定版；预发布版要另开「预发布」开关。

面板支持比自己旧一个版本的 agent（协议只做增量扩展），所以升级过程中新旧 agent 可以同时在线。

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
