# Berth 部署操作手册

[English](DEPLOYMENT.md) | **简体中文**

适用：当前仓库实现的 Linux + systemd + Docker 部署。供管理员实际操作，也供 AI 在获得目标机器、域名和部署授权后执行。本文不会自动部署任何环境；示例中的 `example.com`、`203.0.113.*`、`vX.Y.Z` 和 ID 都必须替换。发行版可能落后于当前源码，执行前记录实际版本，并核对该版本的 CLI `help`、安装器 `--help` 和 [API](API.md)。

本文的服务器命令使用 POSIX shell；在 Linux 上以有 sudo 权限的账号执行。Mac 上的 SSH / CLI 命令在本地执行；本地默认使用 fish 时，可先进入 `sh` 执行包含 `export`、`$(...)` 的示例。配置文件中的值不是 shell 命令，不要直接执行整个配置块。

## 0. 给 AI 的执行约定与输入表

先读本节与域名表，收集缺失信息，再选择单机或多节点路径。先检查目标机器现状，已有 Docker、反向代理、数据目录、DNS 记录时按现状合并配置；不要把已有业务机器当成空白机器重装。

| 输入 | 示例 | 用途 |
|---|---|---|
| 发布版本 | 从稳定索引读取后固定为 `vX.Y.Z` | 一次部署使用同一版本，记录版本与来源 |
| SSH 目标 | `root@203.0.113.10` | 控制节点；多节点逐台列出 |
| 控制 / 首入口公网 IP | `203.0.113.10` | 面板、首个 HTTP 入口 |
| 面板域名 | `berth.example.com` | 浏览器、CLI、GitHub 回调、安装器下载 |
| 生成域名基础域 | `preview.example.com` | panel 的 `--base-domain`，不带 `*.`、协议或路径 |
| 组织 slug | `team1` | 必须从实际组织记录读取，不是显示名称或 `org_…` ID |
| ACME 邮箱 | `ops@example.com` | 证书账户联系邮箱 |
| DNS Provider / zone | Cloudflare / `example.com` | 平台证书与 DNS 操作所用权限 |
| 节点角色 | 控制节点兼入口/运行；第二台运行节点 | 先决定哪些机器接公网 HTTP |
| 节点公网域名 | `node01.nodes.example.com`、`node02.nodes.example.com` | 每台机器自己的公网地址，主要供数据库外部连接使用 |
| gRPC 域名（可选） | `agent.example.com:7001` | agents 连接控制面；初始可沿用安装命令里的面板域名/IP |
| 跨节点网络 | 单机 / 私有 LAN / Headscale | 多节点必须能互访容器后端，只有 gRPC 连上不够 |
| Headscale 域名（可选） | `mesh.example.com` | 组网控制与内嵌 DERP；不属于应用 Preview 域名 |
| 备份目的地 | S3 endpoint、bucket、独立恢复密钥位置 | 控制面与业务数据分别规划 |

凭据通过受限文件、面板表单或授权的秘密管理工具输入。不要把 DNS Token、加入令牌、API Key、数据库密码或备份密钥写进仓库、执行报告或聊天记录。CLI 优先用 `--token-file`、`--key-secret-file`、`--value-file`。不要通过打印整个 env 文件来“核对配置”。

执行顺序：

1. 核对机器、版本、现有服务、域名和 DNS 权限。
2. 单机按 §1–6 部署；多节点先完成 §8 的网络前置条件，再按 §7 加入节点。
3. 每完成一阶段就验证该阶段，不把“命令退出 0”当作全部部署完成。
4. 应用健康、真实 TLS、Preview 和跨节点流量均通过后，按 §10 交付结果。
5. 不为排错执行清库、删卷、删除节点、`--purge`、取消 TLS 校验或对公网开放所有端口。

## 1. 先分清五类域名

假设基础域是 `preview.example.com`，实际组织 slug 为 `team1`：

| 名称 | DNS 应指向哪里 | 在 Berth 哪里设置 | 证书由谁处理 |
|---|---|---|---|
| `berth.example.com` | 控制节点入口，或已经验证可转发面板的入口 | 安装器 `--domain`；平台“访问域名” | 面板域名流程，通常 HTTP-01 |
| `web-production.team1.preview.example.com`、`web-pr-42.team1.preview.example.com` | **入口节点**，不是应用所在 worker | `--base-domain preview.example.com` 后由服务/环境生成 | 平台 DNS Provider，DNS-01 通配符 |
| `node02.nodes.example.com` | **node02 自己**的公网 IP | 节点 → 公网地址 | 设置字段本身不申请证书；数据库 TLS 单独处理 |
| `agent.example.com:7001` | **控制面 gRPC listener** 所在机器 | 节点页“面板地址”列表；安装时 `--panel` | Berth 内部 CA / mTLS，不是 Let's Encrypt |
| `mesh.example.com`（多节点可选） | Headscale 所在控制节点 | Headscale 配置和 panel 的 Headscale 参数 | Headscale 自己终止 TLS，Traefik 做 SNI 透传 |

一个节点可以兼任入口、运行和构建角色。应用即使运行在 node02，浏览器仍先访问入口，入口再通过私网转到 node02。把 Preview DNS 指到一个非入口 worker，不会自动让它具备 HTTP 入口能力。

**多租户部署的域名隔离建议**：HTTPS 下 Berth 已对面板认证 Cookie 启用 `__Host-` 前缀并拒绝重复的 session/CSRF Cookie。如在多租户或托管非完全信任应用的环境中运行，建议进一步将面板域名（`--domain`）与应用生成基础域（`--base-domain`）分属不同可注册主域（eTLD+1，例如面板用 `berth.example.com`、应用用 `apps.example.net`），避免租户应用与控制面共享同一父域。

### 1.1 DNS 记录示例

在 DNS 控制台中创建以下记录；这里的 Name 是完整域名，若控制台自动追加 zone 后缀，只输入相对部分，例如 `*.team1.preview`。

| 类型 | Name | 值 | 初始用途 |
|---|---|---|---|
| A | `berth.example.com` | `203.0.113.10` | 面板 |
| A | `*.team1.preview.example.com` | `203.0.113.10` | 这个组织的生产生成域名、PR / 手动 Preview、平台 HTTP 地址 |
| A | `node01.nodes.example.com` | `203.0.113.10` | 节点 1 自己的公网地址 |
| A | `node02.nodes.example.com` | `203.0.113.20` | 加节点 2 时创建 |
| A | `agent.example.com` | `203.0.113.10` | 需要独立 gRPC 域名时创建 |
| A | `mesh.example.com` | `203.0.113.10` | 启用 Headscale 时创建 |

初次部署使用 DNS only（Cloudflare 灰云），先直连验证。gRPC 7001、节点数据库 TCP 端口以及 Headscale/DERP 不应套用普通 HTTP CDN 代理配置。面板与应用以后若使用 CDN，需另行验证端口、源站 TLS、访问保护、客户端 IP、WebSocket 和缓存规则。

只有 IPv6 确实通到对应 listener、路由、防火墙均验证后才添加 AAAA。遗留 AAAA 指向旧服务器会造成部分客户端和证书验证失败。初始 TTL 可设 300 秒；不要删除无关记录。

**DNS 通配符与 TLS 通配符不是同一种匹配规则。** DNS 可能在不存在更具体记录时匹配更深的名字，但 TLS 的 `*.preview.example.com` 不覆盖 `web-pr-42.team1.preview.example.com`。本指南显式按组织创建 DNS 记录和 `*.team1.preview.example.com` 证书，避免依赖深层 DNS 通配符的隐式行为。通配符证书也不覆盖其根名 `team1.preview.example.com`。

## 2. 服务器前置检查与端口

控制节点要求 Linux amd64 / arm64、systemd；安装器支持已运行的 Docker Engine，或显式使用 `--install-docker` 安装。先执行：

```sh
uname -s
uname -m
ps -p 1 -o comm=
systemctl is-active docker
docker version
df -h / /var/lib/docker
free -h
ss -lntup
```

没有 Docker 时，`systemctl` / `docker` 命令失败是待安装项。已有 nginx、Caddy、其他 PaaS 或容器占用 80/443 时，先设计入口迁移；不要直接停掉未知业务。磁盘空间同时要容纳镜像、构建缓存、业务卷和备份；CPU/内存按实际应用与构建峰值规划。

同时检查云安全组、宿主机防火墙和 Docker 发布端口。不要只看 UFW 规则就认定 Docker 端口已被限制。

**按部署方式放行以下端口：**

| 端口 | 放行位置 | 用途 |
|---|---|---|
| TCP 22（或实际 SSH 端口） | 需要远程管理的服务器，仅管理来源 | SSH |
| TCP 80 | 对外入口节点 | HTTP、证书验证 |
| TCP 443 | 对外入口节点 | HTTPS |
| UDP 443（可选） | 对外入口节点 | HTTP/3（QUIC）；不放行时客户端会自动退回现有 TCP 443 上的 HTTP/2，关闭它不算故障 |
| UDP 41641（多节点组网） | Tailscale 节点，按实际监听端口 | 节点直连；不放行可能退回 DERP 中继 |
| UDP 3478（启用内嵌 DERP） | Headscale / DERP 所在节点 | STUN |

单机不需要组网用的 UDP 端口（41641、3478）；UDP 443 在任何部署方式下都是可选的。7000、7001 不需要向全公网开放。使用 Headscale mesh 时，节点加入 mesh 后 agent 会把控制连接切到面板自己的 mesh 地址（§8.6），因此 TCP 7001 只需在节点注册期间对该节点来源 IP 可达。没有 mesh 时 7001 优先走私网；首次注册尚无私网时仅放行新节点来源 IP。数据库外部访问仅放行实际选用的端口及客户端来源。Berth 不会修改任何防火墙。

**宿主机防火墙（ufw、firewalld）。**

- *网关端口不需要你放行。* 容器通过自己网桥的网关地址访问 agent：项目 config（7300）、KV（7301）、KV 读（7302）、对象存储网关（7305）及其读端口（7306），以及预览数据库网关（7310 起）。agent 在自己的 `BERTH-ISO-IN` 链里装这些规则，本版本起它们是 `ACCEPT` 而不是 `RETURN`，所以 INPUT 默认丢弃的主机（Docker 节点上 ufw 的默认值、firewalld 的 zone）不再丢掉它们。不要把这些端口对网络开放：它们只在网桥网关上应答。升级前，这样的节点上容器访问 7300–7306 会超时（见 §12）。
- *数据库 multi-ingress。* 被选为数据库入口的节点（`database_ingress`）在宿主机上监听该数据库的外部端口，和 80/443 一样。在宿主机防火墙放行该端口（`sudo ufw allow <端口>/tcp`，或 `firewall-cmd --permanent --add-port=<端口>/tcp && firewall-cmd --reload`；Podman 节点见 §7.5）。Berth 的白名单只收窄来源，打不开防火墙已关的端口。multi-ingress 的 DNS 需要平台基础域名、开启了“数据库证书”的 DNS 提供商和 `*.db` 泛域名证书（§9）；sslip.io / nip.io 做不到。

## 3. 安装控制节点

### 3.1 固定版本并取得安装器

在控制节点执行：

```sh
curl -fSLo /tmp/berth-latest.json https://releases.evumi.dev/berth/latest.json
```

读取 JSON 的 `tag_name`，记录实际值后替换下面所有 `vX.Y.Z`。不要把示例字符串原样执行，不要从任意第三方脚本地址安装。公开 R2 只提供发行产物，无需 GitHub Token；私有业务仓库授权在后面的 GitHub App 流程完成。

```sh
curl -fSLo /tmp/berth-install.sh https://releases.evumi.dev/berth/vX.Y.Z/install.sh
sh /tmp/berth-install.sh --help
```

检查该版本脚本。安装器会验证发行包的 SHA256；安装了 minisign 时会验证签名，生产安装推荐加 `--require-signature`，此时没有 minisign 或签名验证不通过都会停止。最初安装器的信任来自官方 HTTPS 地址或已核验的仓库源码；需要独立验证它时，按 [发行说明](R2-RELEASES.md) 获取签名清单，使用仓库固定发布公钥验证后再执行。

### 3.2 单入口安装

先确认 `berth.example.com` 解析到控制节点。执行：

```sh
sudo sh /tmp/berth-install.sh --version vX.Y.Z \
  --require-signature \
  --domain berth.example.com \
  --base-domain preview.example.com \
  --public-ip 203.0.113.10 \
  --acme-email ops@example.com \
  --http 127.0.0.1:7000
```

若尚未安装 Docker，可在上述命令增加 `--install-docker`。`--base-domain` 只填写 `preview.example.com`，不是 `*.preview.example.com`，也不是组织的 `team1.preview.example.com`。

默认安装 panel、本机 agent、Traefik 和 gVisor；**不自动安装 Headscale、Tailscale、私有 registry 或 DNS A 记录**。gVisor 配置可能需要重启 Docker；现有容器的影响应先核对，不要对已有业务机器盲目加 `--yes`。gVisor 失败可回退 runc，须在交付报告中说明实际运行时。

安装结果：

| 路径 / 服务 | 内容 |
|---|---|
| `/opt/berth/berth-panel` | panel 二进制，`/usr/local/bin/berth-panel` 指向它 |
| `/usr/local/bin/berth-agent` | 节点 agent |
| `/usr/local/bin/berth-builder` | 按需构建助手（构建时由 `berth-agent` 拉起，空闲自动退出） |
| `/var/lib/berth/panel` | SQLite、主密钥、CA、证书及控制面状态 |
| `/var/lib/berth/agent` | 本机节点身份、路由和运行状态 |
| `/etc/berth/install.env` | 安装器重跑时沿用的非秘密安装选项 |
| `/etc/berth/panel.env`、`agent.env` | systemd 环境，权限应为 0600 |
| `berth-panel.service`、`berth-agent.service`、`berth-dataplane.service` | 系统服务（dataplane 承载 Agent 转发器的连接，见 §11） |
| `berth-traefik` | 本机入口容器 |

### 3.3 初始化与健康检查

在管理员自己的电脑上建立隧道：

```sh
ssh -N -L 17000:127.0.0.1:7000 root@203.0.113.10
```

打开 `http://127.0.0.1:17000` 完成第一个账号与组织初始化，记录实际组织 ID 和 slug。首个组织的 owner 是平台管理员；slug 决定生成域名，显示名称不能代替它。首次初始化前还应限制外部访问面板域名的来源，避免别人抢先完成初始化。

控制节点验收：

```sh
systemctl is-active berth-panel berth-agent berth-dataplane
curl -fsS http://127.0.0.1:7000/api/v1/healthz
sudo docker ps --filter name=berth-traefik
sudo journalctl -u berth-panel -u berth-agent -u berth-dataplane --since '10 minutes ago' --no-pager
```

预期：三个服务 active，healthz 返回成功，Traefik 运行，面板“节点”中本机在线、角色包含入口与运行节点。分享日志前脱敏；不要导出 env 或密钥文件。

## 4. 面板域名和 CLI 授权

1. 平台设置 → **访问域名**，确认 `berth.example.com`。如果安装时没填 `--domain`，在这里输入。
2. 执行 DNS 检查，应解析到在线入口地址。默认不要跳过检查；错误时先修正 DNS、AAAA、CDN 代理状态或节点公网地址。
3. 保存后等待证书签发。HTTP-01 要求公网 TCP 80 能到入口；只开放 443 不够。
4. 证书已签发后点击“切换到 https://berth.example.com”。保存域名与切换面板 URL 是两个动作；读取实际状态，不要假定安装完成就已切换。
5. 在新域名重新登录。确认安装器、Preview 登录回调、CLI 和 GitHub 链接使用这个地址，再打开“只允许通过域名访问”。

外部机器验证（不用 `-k`）：

```sh
dig +short A berth.example.com
dig +short AAAA berth.example.com
curl -fsS https://berth.example.com/api/v1/healthz
curl -fsS https://berth.example.com/install.sh -o /tmp/berth-node-install.sh
```

`/install.sh` 必须可下载，才继续添加其他节点。它是**节点安装器**，不是 R2 的控制节点安装器。

### CLI 登录

本地 Mac 可使用 `brew install evumi/berth/cli`；其他平台从同一版本发行目录取得对应 CLI 并验证。首次初始化仍在面板完成，随后：

```sh
berth login --panel https://berth.example.com --scopes platform:admin
berth platform panel-domain
berth node list --table
berth platform orgs
```

上述授权用于平台配置。组织/应用命令需要另外授权对应组织及 `projects:read`、`services:read`、`deploy` 等 scope；浏览器授权页是最终权限来源。无浏览器使用 `--device`。不要为自动化读取浏览器 Cookie 或复制账号密码。

等价的平台操作（根据当前状态按顺序执行，不要在已切换时重复 switch）：

```sh
berth platform panel-domain-dns-check --domain berth.example.com
berth platform panel-domain-set --domain berth.example.com
berth platform panel-domain
# 确认返回的证书状态 issued 后：
berth platform panel-domain-switch
berth platform panel-domain-set --domain berth.example.com --https-only
```

已配置 GitHub App 时，切换面板 URL 后在 Git 设置检查 Webhook、Setup URL、Callback URL。不要只修改 DNS 而保留旧回调地址。

### 先用一个 HTTP 服务打通链路

可先用已核验的 HTTP 容器镜像验收入口，避免同时排查 GitHub、构建和网络。创建项目不会自动部署服务；记录每次响应中的实际 ID，再进行下一步。重新执行时先 list/get，复用已有测试项目，不重复创建。

```sh
# 登录时选择目标组织并授予这些权限，平台管理员能力按需要保留：
berth login --panel https://berth.example.com \
  --scopes platform:admin,projects:read,projects:write,services:read,services:write,deploy
berth project create --org org_actual --name deployment-check
berth environment list --org org_actual --project prj_actual
berth service create --org org_actual --project prj_actual --name web \
  --image '<已核验的HTTP镜像@sha256:实际摘要>' \
  --port 80 --public --health-path / --replicas 1
berth deploy --org org_actual --service svc_actual --env env_actual --wait
berth service instances --org org_actual --service svc_actual --env env_actual
berth domain list --org org_actual --service svc_actual --env env_actual
```

`env_actual` 选择返回的 production 环境 ID。镜像、端口、健康路径与 CPU/内存预算必须符合实际测试镜像，不能拿示例 digest 或端口原样执行。接着配置 §5 的 DNS/证书，并访问最后一条命令返回的实际 hostname。构建路径另用真实 Git 仓库验收。

## 5. 配置泛域名 Preview

### 5.1 先确认实际域名层级

当前生成规则是：

```text
<service slug>-<environment name>.<organization slug>.<base-domain>

生产：web-production.team1.preview.example.com
PR：  web-pr-42.team1.preview.example.com
证书：*.team1.preview.example.com
```

“Preview 基础域名”也用于生产环境的**平台生成域名**，不是只有 PR 才使用。服务名、环境名可能截断或为避免冲突增加后缀，所以**始终复制服务域名页/API 返回的实际 hostname**，不要用示例拼出连接地址。

在平台 DNS Provider 页检查返回的 `base_domain` 是 `preview.example.com`。当前没有单独的 `--preview-domain` 参数；它对应 panel 的 `--base-domain`。若未设置，回到控制节点，用同版本安装器补上 `--base-domain preview.example.com`；重跑会沿用其他保存选项。已有生成域名不会因此全部自动重写，已部署平台更换基础域必须单独安排迁移。

### 5.2 配 DNS，再配证书

1. 在权威 DNS 为实际组织增加 `*.team1.preview.example.com` → 入口 IP 的 A 记录。
2. 平台设置 → **DNS Provider**，添加 Cloudflare、阿里云 DNS、腾讯云 DNSPod 或百度智能云 DNS。
3. 填入受限凭据并保存、测试连接，确认显示的 zone 覆盖 `example.com`。测试只验证读取，不证明创建/删除 TXT 的权限。
4. 选择该 Provider 作为**自动签发 Provider**。存在生成域名后，系统按其父域建立通配符申请；新组织后续也会自动建立对应申请。
5. 需要提前准备时，在平台证书申请里显式申请 `*.team1.preview.example.com`。不要只申请 `*.preview.example.com`。
6. 等待证书状态完成签发并下发入口，查看平台“证书”列表和服务域名的 TLS 状态，再做真实握手。

| Provider | Berth kind | 凭据与需要的权限 |
|---|---|---|
| Cloudflare | `cloudflare` | 目标 Zone 的 API Token；Zone Read、DNS Edit |
| 阿里云 DNS | `alidns` | AccessKey ID / Secret；列 zone，增加、读取、删除目标区域记录 |
| 腾讯云 DNSPod | `tencentcloud` | 云 API SecretId / SecretKey；DescribeDomainList、CreateRecord、DescribeRecordList、DeleteRecord |
| 百度智能云 DNS | `baiducloud` | IAM 子用户 Access Key ID / Secret Access Key；ListZone、ListRecord、CreateRecord、DeleteRecord（平台 A 记录另需 UpdateRecord） |

腾讯云这里不是旧版 DNSPod ID/Token。若 `_acme-challenge` 做了 CNAME 委派，还必须能够写委派目标的 zone。详细权限、续期、共享规则见 [HTTPS 指南](PROJECT-HTTPS.md)。

平台保存 Provider **不等于自动创建 Preview 的 A/AAAA 记录**；它主要自动维护 ACME 挑战 TXT 与证书。增加组织时也要配置该组织的 DNS 入口记录。不要把数据库专用 DNS 对账能力误认为所有域名都会自动配置。

CLI 示例，令牌预先存入操作者自己的 0600 文件：

```sh
berth platform https-provider-set --name preview-dns --kind cloudflare \
  --token-file /secure/cloudflare-token
# 从返回 JSON 读取真实 provider ID，替换 prov_actual：
berth platform https-provider-test --provider prov_actual
berth platform https-default-provider --provider prov_actual
berth platform https-request --provider prov_actual --names '*.team1.preview.example.com'
berth platform https
```

阿里云、DNSPod 和百度智能云用 `--key-id`、`--key-secret-file`，kind 见上表。不要把 `prov_actual` 当真实 ID，也不要重复创建多个同 zone Provider；编辑已有 Provider 用其 `--id`。已有申请时先读状态，需要时调用 retry，而非反复下单。

### 5.3 DNS 与 TLS 分别验收

取一个**已经存在于 Berth 服务域名列表**的实际 hostname：

```sh
dig +short A web-production.team1.preview.example.com
dig +short AAAA web-production.team1.preview.example.com
curl -I https://web-production.team1.preview.example.com/
openssl s_client -connect web-production.team1.preview.example.com:443 \
  -servername web-production.team1.preview.example.com -verify_return_error </dev/null
```

预期 DNS 到入口，TLS 验证成功、证书 SAN 覆盖实际 host；HTTP 返回应用预期响应或明确的访问保护响应。受保护 Preview 重定向到登录页是预期行为，不能因此说应用 200 验收通过；使用成员登录后继续验证。

多入口时，每个入口单独测试 SNI 和证书，不依赖 DNS 随机选择：

```sh
curl -I --resolve web-production.team1.preview.example.com:443:203.0.113.10 \
  https://web-production.team1.preview.example.com/
curl -I --resolve web-production.team1.preview.example.com:443:203.0.113.20 \
  https://web-production.team1.preview.example.com/
```

第二条只在 node02 已配置成入口时执行。这里的 `--resolve` 保留了正确的 Host 和 SNI，**不要改成访问 IP 再加 `-k`**。没有实际路由的随机子域可能拿到默认 TLS 证书或 404，不能用它证明已部署服务的证书不可用。

### 5.4 真正触发一次 PR Preview

1. Git 设置中创建/配置 GitHub App，安装到目标账号与仓库，组织完成连接。
2. 创建 Git 服务，设置正确端口、健康检查与构建方式，先完成一次生产部署。
3. 项目设置 → Preview，检查功能开关、数量限制、回收策略和访问保护。
4. 单独配置 Preview 变量。不要假定生产密码自动继承；数据库使用共享 Preview 或独立实例时，按服务实际模式验证数据隔离。
5. 打开一个测试 PR；fork PR 按提示由成员批准。确认 webhook 收到、构建成功、实例健康、环境存在且服务返回实际 Preview URL。
6. 使用实际 URL 验证 DNS、TLS、成员登录/分享访问、应用功能；检查 GitHub 评论链接指向当前面板/Preview。
7. 关闭测试 PR 后确认环境状态符合配置。不要拿唯一业务数据做回收测试。

## 6. 自定义业务域名

例如 `www.example.net`：在**服务 → 域名**选择环境并添加，然后将 A/AAAA 或 CNAME 指向入口，检查 DNS 与 TLS。

- 平台生成域名归平台管理；业务自定义域名的 Provider 在**组织设置 → HTTPS 证书**管理。
- 项目设置 → HTTPS 证书只负责申请/展示本项目证书，不再保存独立 Provider。
- 可使用已有组织 Provider，或平台管理员共享给该组织的 Provider。用共享 Provider 签发前，先把自定义域名加到该组织服务上。
- 未使用 DNS Provider 的普通非通配符域名可按面板的 HTTP-01 流程签发，但仍须让域名与 TCP 80 正确到达入口。
- 自定义域名不能占用面板、mesh 或平台生成域名保留空间。

验证方法同 §5.3。DNS 指向入口、证书签出、服务实例健康是三个独立条件。

## 7. 节点域名与加入流程

### 7.1 “节点公网地址”怎么设置

为 node02 创建 DNS only A 记录 `node02.nodes.example.com` → `203.0.113.20`。确认 DNS 后，在节点列表的操作菜单进入**公网地址**，填 `node02.nodes.example.com`，不带 `https://`、端口或路径。

CLI 等价操作：

```sh
berth node list --table
berth node update --node node_actual --public-address node02.nodes.example.com
berth node list
```

这个字段主要覆盖数据库外部连接显示的 host。**不会**改机器 hostname、创建 DNS、部署 Traefik、迁移数据库、改 agent 的 `--panel`，也不会创建域名 HTTPS 首页。运行节点没有 HTTP 服务监听 443 时，访问 `https://node02.nodes.example.com` 不成功是正常的。

留空恢复使用 agent 检测到的公网 IP：

```sh
berth node update --node node_actual --public-address ''
```

若数据库已对外开放，改域名后须检查该数据库 TLS 主机名是否包含新域名；不要只改连接字符串就假定证书已更新。平台证书模式下数据库使用固定的服务域名，详见 §9。

### 7.2 agent 连接的域名怎么设置

安装时的 `--panel host:7001` 指向**控制面**。`--domain berth.example.com` 会让控制节点安装器把该域名写进新节点的 advertised gRPC 地址；它需要直达 7001。后来仅在 UI 切换面板网页域名，不会自动替换全部已安装 agent 的连接配置。

要独立使用 `agent.example.com`：

1. 创建 DNS only A/AAAA，指向当前控制面，验证节点能连接 TCP 7001。
2. 在节点页“面板地址”增加 `agent.example.com:7001`，**保留已有可用地址**。
3. 保存会更新 listener 证书 SAN，并下发给在线 agent。逐台确认列表已收到、保持连接；离线或旧 agent 另行处理。
4. 所有节点验证通过前不删除旧地址、不关闭旧 listener。

```sh
berth node panel-endpoints
# 这是整体替换；把上一步返回的现有地址保留在列表中：
berth node panel-endpoints-set --endpoints 'agent.example.com:7001,203.0.113.10:7001'
berth node panel-endpoints
```

agents 会先按列表尝试，再尝试安装时的 `--panel`。不要把每台 worker 的公网域名放进这张表；除非那台机器真的运行可用的控制面。这个设置也不等于“备用面板后端”（HTTP origin），更不会复制面板数据。

### 7.3 加入一个运行节点或入口节点

前提：已完成 §8 的私网配置；新节点安装 Docker；mesh 模式下已安装并启动 Tailscale，且 `/dev/net/tun` 存在。**不要先手动登录 tailscale.com**，Berth 会安排加入自己的 Headscale。

1. 面板 → 节点 → 添加节点。只运行应用选普通节点；确实承接公网 HTTP 才选入口。
2. 创建加入令牌（只显示一次，有有效期）。复制返回的完整命令到目标机器以 root 执行，确认 `--panel` 和 CA 指纹来自当前面板。
3. 指定该节点真实 `--public-ip`；`--hostname` 是节点显示名称，不会创建 DNS。在私有 LAN 模式附加 `--backend-ip <本机可达私网IP>`；mesh 模式通常由 Berth 自动设置后端 IP。
4. 添加入口时，令牌的 ingress 授权与安装命令 `--ingress` 都需要；后者启动节点上的 Traefik。不要只给普通节点命令手动附加 `--ingress` 就认为权限已经改变。

命令形状（不是真实令牌）：

```sh
curl -fsSLo /tmp/berth-node-install.sh https://berth.example.com/install.sh
sudo sh /tmp/berth-node-install.sh \
  --panel berth.example.com:7001 \
  --token '<面板刚返回的一次性令牌>' \
  --ca-sha256 '<面板返回的CA指纹>' \
  --hostname node02 \
  --public-ip 203.0.113.20
```

节点安装器当前使用 `--token` 接收一次性令牌，内部注册 agent 时改用环境变量；复制这条命令时避免写入共享终端记录或报告。手动执行 `berth-agent enroll` 的高级流程可用 `BERTH_JOIN_TOKEN`，不能假设节点安装器本身支持 `--token-file`。仅使用面板返回的短期令牌，用完不保留。

CLI 生成命令：普通节点 `berth node join-token`，入口节点 `berth node join-token --ingress`。不要将返回值原样贴进公开日志。

节点端检查：

```sh
systemctl is-active docker berth-agent berth-dataplane
sudo journalctl -u berth-agent -u berth-dataplane --since '10 minutes ago' --no-pager
# 仅入口节点：
sudo docker ps --filter name=berth-traefik
```

面板确认节点 online、资源和版本已上报、实际角色正确；mesh 模式还要等私网就绪、没有排除调度的提示。然后设置 §7.1 的公网域名，再部署一次实际落在该节点的测试服务，证明入口可以到达它。

只有以上测试通过，才将该入口 IP 加进 Preview DNS 或外部负载均衡。多条 A 记录只是分流，不会自动剔除故障入口。

### 7.4 将现有 Worker 升级为入口

不要重新注册节点，也不要重跑节点安装器。先把面板与 Agent 升级到支持“升级为入口节点”的版本；
启用的防火墙、JavaScript 插件需要匹配的正式发布版本。节点需已检测到公网 IPv4/IPv6，或填写实际公网 IP 覆盖值；
Agent 已上报公网 IP 时，现有节点域名覆盖值可保留。确认 80/443 空闲（如需 HTTP/3，UDP 443 也空闲——此为可选项，不放行时客户端会退回 HTTP/2）、私网正常，新节点能访问控制节点的私网
HTTP listener（§8）。此时保持原 DNS 不变。

1. 打开 **节点 → 节点菜单 → 升级为入口节点 → 准备入口**。
2. 等待 Berth 安装仅监听回环地址的 Traefik，仅重启 Agent 来启动 Edge 与面板转发器，准备已开启的
   插件，然后确认路由和证书。现有 Worker/构建角色、应用容器和数据保留；准备中的节点不会加入正式入口列表。
3. 准备完成后才开放入口，再次确认路由，并从面板直连新节点公网 IP，以当前面板域名验证 HTTPS/SNI
   和节点身份。443 必须允许面板的探测来源；如果仅允许 Cloudflare 源 IP，需要同时允许该探测来源。
   不要关闭 TLS 校验来绕过错误。
4. 显示“入口已就绪”后，在 **入口与 DNS** 查看记录。清单包括面板域名、Preview 泛域名、已部署公共
   HTTP 服务的自定义/主域名和公开存储域名。数据库 TCP 域名仍指向数据库实际所在节点。
5. 在 DNS 服务商添加需要切换的 A/AAAA 记录，保留仍在使用的旧入口，直到业务检查通过。独立域名记录
   会覆盖泛域名，需要逐条核对。**检测 DNS** 检查的是这台新节点，不是任意一个 Berth 入口；也要清理过时 AAAA。
6. Cloudflare 复制命令仅用于**新建直连记录**，先在本地终端设置 `CF_ZONE_ID` 和 `CF_API_TOKEN`。
   已有同名记录请在控制台修改内容，不要直接重复创建。需要橙云时在控制台开启，TLS 使用 Full (strict)。
   “Cloudflare 代理”只说明启用了代理，无法证明源站指向了新节点，必须核对记录内容。
7. 通过新入口实际检查面板登录、已部署服务、Preview、TLS 与跨节点请求；自动就绪探测不代表每个业务都已验收。

检查命令示例（替换为真实域名/IP；IPv6 的 resolve 目标需用方括号）：

```sh
dig +short app.example.com A
dig +short app.example.com AAAA
curl --fail --resolve 'app.example.com:443:203.0.113.20' https://app.example.com/
curl --fail --resolve 'berth.example.com:443:203.0.113.20' https://berth.example.com/api/v1/healthz
```

如果平台的访客 IP 策略（插件 → 防火墙）选的自定义请求头是 X-Forwarded-For 或 X-Real-IP，每个
入口节点（包括刚提升的这个）都会重建一次 Traefik 来信任配置的网段，该节点会有几秒停机；
CF-Connecting-IP、True-Client-IP、Fastly-Client-IP 不需要重启（见 WAF.md "Visitor IP and
Cloudflare"）。Agent 会把信任的网段持久化到数据目录，在该节点重新运行 `install.sh` 也会保留。

失败时保留 Worker 并显示阶段与原因。处理端口冲突、插件下载、私网或 TLS 问题后点击“重新准备”。
公网验证失败会触发回退：Agent 会删除自己创建的 Traefik 容器和持久化的“ingress-enabled”标记，
下次 Agent 重启时该节点会以普通 Worker 身份启动。即使 Agent 断连，临时公网容器也会在两分钟加五秒
终止宽限内自行退出，重连后继续回退。一次因确认丢失而重试并最终成功提交的操作，不会被回退撤销——
这个判断在 Agent 本地完成，不只依赖面板侧状态。

本次尝试中这个 Agent 进程已经启动的 Edge、面板转发器和防火墙/JavaScript/GeoIP 插件管理器，回退
不会停止它们；它们会继续运行（仅绑定回环地址），直到 Agent 进程下次重启。如果希望立即清除而不是
等下一次常规重启，可在升级失败后手动重启 Agent（例如 `systemctl restart berth-agent` 或对应部署
方式的等价命令）。这只是资源与暴露面的清理步骤：在此之前节点仍然是普通、未对外暴露的 Worker。

验证和正式接管完成前不要改 DNS。关闭弹窗不会取消任务，面板重启会恢复未完成的操作。这项操作不提供自动 DNS 回滚。

新入口可以转发面板请求，方便后续迁移，但不会迁移数据库，也不会自动形成面板高可用。控制面迁移需另外
处理 SQLite 与密钥备份恢复、单写者切换、Headscale/镜像仓库数据、面板 HTTP 后端和 Agent gRPC 端点。
迁移验收完成前保留旧控制节点。参见 [HANDOFF.md](HANDOFF.md)。

### 7.5 Podman 节点（可选）

运行节点或入口节点可以使用 rootful Podman 代替 Docker。Docker 仍是默认引擎；Podman 需要显式启用，
属于新功能，请先在非生产节点上试用。

前提条件由节点安装脚本检查。缺少任何一项时脚本会说明原因并退出；它不会安装 Podman，也不会回退到 Docker：

- Podman 6.0 或更高版本，在运行安装脚本之前通过发行版软件包安装好。Podman 5 会被拒绝：它不会像
  Docker 和 Podman 6 那样，把 Berth 的网络与节点上其他容器网络隔开。
- rootful 系统服务：`podman.socket`，监听 `/run/podman/podman.sock`。不接受 rootless Podman。
- cgroup v2。
- `iptables` 命令（安装 `iptables-nft` 即可，netavark 使用 nftables 时同样需要）。
- `nft` 命令，以及支持 `inet` 族 nftables `fib` 表达式（`nft_fib_inet`）的内核。netavark 发布容器端口需要这两者；
  发行版自带内核都支持，部分精简或自定义内核不支持。
- §7.3 中的常规节点前提（私网配置、mesh 模式下的 Tailscale）。节点上不需要 Docker。

安装：使用 §7.3 的加入命令，并加上 `--engine podman`（或设置 `BERTH_ENGINE=podman`）：

```sh
curl -fsSLo /tmp/berth-node-install.sh https://berth.example.com/install.sh
sudo sh /tmp/berth-node-install.sh \
  --panel berth.example.com:7001 \
  --token '<面板刚返回的一次性令牌>' \
  --ca-sha256 '<面板返回的CA指纹>' \
  --hostname node03 \
  --public-ip 203.0.113.30 \
  --engine podman
```

检查节点：

```sh
systemctl is-active podman.socket berth-agent berth-dataplane
systemctl is-enabled podman-restart.service
sudo journalctl -u berth-agent --since '10 minutes ago' --no-pager
# 仅入口节点：
sudo podman ps --filter name=berth-traefik
```

与 Docker 节点的区别：

- **systemd 单元。** `berth-agent.service` 带 `--container-engine podman` 运行，并排在
  `podman.socket` 之后；安装脚本会启用 `podman.socket`，同时启用 `podman-restart.service`：
  没有它，带重启策略的容器在主机重启后不会自动恢复。
- **Registry CA。** 面板 registry 的 CA 信任目录是 `/etc/containers/certs.d`，不是
  `/etc/docker/certs.d`。
- **gVisor。** 没有 `daemon.json`。安装脚本通过 drop-in 文件
  `/etc/containers/containers.conf.d/50-berth-runtime-runsc.conf` 注册 `runsc`，并重启
  `podman.service` 使其生效；这次重启不会停止正在运行的容器。只有这个 drop-in 存在时 agent 才会
  使用 `runsc`，即使 Podman 在自己的搜索路径上能找到 `runsc` 也一样：安装脚本在 gVisor 检查通过后
  写入它，检查失败时删除它。网桥 DNS 由 aardvark-dns 在网桥网关上
  应答（不存在 `127.0.0.11`），安装脚本的 gVisor 检查也经由它解析。`--no-gvisor` 和
  `--gvisor-only` 的用法与 Docker 节点相同。
- **firewalld（Fedora、RHEL）。** 作为数据库 multi-ingress 入口的节点在宿主机本机监听数据库的外部端口，
  firewalld 的 zone 也要放行该端口，和 80/443 一样：
  `sudo firewall-cmd --permanent --add-port=<端口>/tcp && sudo firewall-cmd --reload`。Berth 在 `iptables`
  INPUT 里的白名单链只收窄来源，打不开 firewalld 已关的端口。
- **防火墙。** Berth 针对转发流量的隔离链位于 `mangle` 表。
- **SELinux。** Traefik 的配置目录以 `z` 选项挂载，由 Podman 为容器重新打标签。目前尚未在
  enforcing 模式的主机上实测。
- **Agent forwarder 与它的 DNS。** forwarder 在 Podman 节点上与 Docker 节点一样运行（复制型 Redis
  不再用 HAProxy，读端口有延迟阈值，按就近后端排序，外部 TLS 端口由 dataplane 提供）。aardvark-dns 仍占用
  每个网桥网关的 53 端口并继续作为容器的解析器；agent 的 DNS 为每个环境网络额外监听一个地址，该地址取自
  `--vip-range`，位于 `berth-vip` 接口上，容器创建时把它设为 DNS 服务器，aardvark-dns 从宿主机把
  不认识的服务名和公网域名转发到这个地址。容器无法自己查询这些地址（Berth 的网桥丢弃整个地址段）。
  宿主机防火墙无需为此放行：aardvark-dns 的查询是宿主机本地流量，容器发往网关的查询由 Berth 自己的
  INPUT 规则放行（`ACCEPT`，所以 ufw 和 firewalld 的默认策略不会丢弃它们）。agent 更新前创建的容器仍用
  引擎自带的 DNS，重新部署前都算旧容器；见第 12 节“Podman 节点上的 forwarder”。
- **卸载。** `scripts/uninstall.sh` 从 `berth-agent.service` 读取引擎，然后通过 `podman` 清理，
  不触碰 Docker。如果该单元已被删除，请加上 `--engine podman`。

当前限制：

- Podman 节点上的 agent forwarder 无法运行时（非 root、`--vip-range` 与主机网络重叠、dataplane 无法
  提供服务），agent 会在日志中记录原因并作为 `db_forwarder_off_reason` 上报，东西向流量仍像以前一样
  使用 HAProxy env proxy。
- 控制节点仍然需要 Docker（面板 registry 和 Headscale 运行在其上）；`scripts/install.sh` 没有
  Podman 选项。
- 不支持原地迁移。安装脚本拒绝切换已安装节点的引擎（两个方向都拒绝）：先排空节点、从面板移除、
  卸载，然后重新安装。
- 低于 6.0 的 Podman、rootless Podman 和 cgroup v1 主机都会被拒绝。

## 8. 多节点私网与镜像分发

单机可跳过本节。添加第二台机器之前，选定以下一种网络；公网地址、节点在线和私网互通不是同一件事。

### 8.1 已有可信私有 LAN

所有节点必须能从私网访问彼此的后端地址。新节点安装命令增加 `--backend-ip <该节点私网IP>`；控制节点本机 agent 的 `BERTH_AGENT_EXTRA_ARGS` 也需要指向本机私网地址。默认 loopback 只适合单机。

保留原有额外参数后，在 `/etc/berth/agent.env` 中合并，例如：

```ini
BERTH_AGENT_EXTRA_ARGS=--backend-ip 10.10.0.10
```

在没有活跃部署时重启该 agent。已有实例的发布地址可能仍是旧值，需通过可控重部署验证；不能只看到新 Hello 就认定所有旧容器已迁移。

多入口还必须能访问控制面 HTTP。把 panel 改为监听控制节点的私网 IP（如 `10.10.0.10:7000`），通过同版本控制节点安装器的 `--http` 保存；允许入口私网访问、拒绝公网。重绑后本地 healthz 和 SSH 隧道目标也应改为这个私网 IP。

### 8.2 Headscale 模式：职责与前置条件

**只有一个节点的平台可以直接在页面启用**：节点 → 组网 →「启用组网」。Berth 会在控制节点安装 Headscale、签发并续期证书、创建并轮换 API 密钥；你只需准备 DNS 记录、防火墙规则（UDP 3478 和 41641）和 Tailscale 客户端。面板不再需要 `BERTH_HEADSCALE_*`；`panel.env` 里的设置始终优先于页面上的设置。这样启用时跳过 §8.3，以及 §8.4 里的 API 密钥和环境变量部分。分步指南在面板文档的 `/docs/platform/mesh`。

本节其余内容用于自己安装 Headscale。装好后也可以再交给 Berth 管理（§8.4）。

Berth 自动负责节点注册、发放 Headscale 预授权和管理 ACL；**Headscale 服务、TLS、Tailscale 客户端和主机防火墙由部署者准备**。不要把一个正在服务其他团队的 Headscale 直接交给 Berth 覆写 ACL，使用专用实例。

仓库 Docker 集成测试固定 Headscale `0.29.9`，镜像 digest 见 [mesh_docker_test.go](../internal/panel/mesh/mesh_docker_test.go)。下面沿用该版本的配置结构；升级 Headscale 要对照对应版本配置和 API 重新验证，不盲目拉 `latest`。

可复用已经正确部署的专用 Headscale；继续前必须取得：REST URL、公开登录 URL、API Key、`policy.mode: database`，以及客户端信任的完整 TLS 证书链。

### 8.3 在控制节点部署专用 Headscale（可选示例）

此路径使用 `mesh.example.com` 同时承载控制协议与内嵌 DERP，减少一个域名。它的 DNS 指向控制节点；Traefik 透传其 443 到本机 `127.0.0.1:8085`。如果另用 `derp.example.com`，还要设置 DERP 公布地址、加入该域名的证书 SAN 和对应透传，不是只创建 DNS 就完成。

**先准备证书。** mesh 域名不是平台 Preview 证书申请对象。本例用独立 DNS-01 客户端管理它的 TLS；不占用已经给 Traefik 使用的 80/443。以 Cloudflare / Certbot 为例，先按系统安装 Certbot 和 dns-cloudflare 插件，再在 0600 文件 `/etc/berth/mesh-cloudflare.ini` 保存 `dns_cloudflare_api_token = <受限Token>`，执行：

```sh
sudo certbot certonly --dns-cloudflare \
  --dns-cloudflare-credentials /etc/berth/mesh-cloudflare.ini \
  --cert-name berth-mesh -d mesh.example.com \
  --email ops@example.com --agree-tos --non-interactive
```

其他 DNS Provider 用该 ACME 客户端支持的对应插件；不要把 Cloudflare 示例参数原样用于阿里云。证书客户端行为见 [Certbot dns-cloudflare](https://certbot-dns-cloudflare.readthedocs.io/en/stable/)。

创建仅 root 可写的目录并复制证书；下面针对首次配置，已有文件先备份、核对所属服务：

```sh
sudo install -d -m 0700 /etc/berth/headscale /var/lib/berth/headscale
sudo install -m 0644 /etc/letsencrypt/live/berth-mesh/fullchain.pem /etc/berth/headscale/tls.crt
sudo install -m 0600 /etc/letsencrypt/live/berth-mesh/privkey.pem /etc/berth/headscale/tls.key
```

写 `/etc/berth/headscale/config.yaml`：

```yaml
server_url: https://mesh.example.com
listen_addr: 0.0.0.0:8085
metrics_listen_addr: 127.0.0.1:9090
grpc_listen_addr: 127.0.0.1:50443
noise:
  private_key_path: /var/lib/headscale/noise_private.key
prefixes:
  v4: 100.64.0.0/10
  v6: fd7a:115c:a1e0::/48
  allocation: sequential
derp:
  server:
    enabled: true
    region_id: 999
    region_code: berth
    region_name: Berth
    stun_listen_addr: 0.0.0.0:3478
    private_key_path: /var/lib/headscale/derp_server_private.key
    automatically_add_embedded_derp_region: true
  urls: []
  paths: []
  auto_update_enabled: false
disable_check_updates: true
database:
  type: sqlite
  sqlite:
    path: /var/lib/headscale/db.sqlite
tls_cert_path: /etc/headscale/tls.crt
tls_key_path: /etc/headscale/tls.key
policy:
  mode: database
dns:
  magic_dns: false
  override_local_dns: false
  nameservers:
    global: []
unix_socket: /var/run/headscale/headscale.sock
unix_socket_permission: "0770"
log:
  level: info
logtail:
  enabled: false
```

将 `100.64.0.0/10` 与现有 VPN/路由冲突情况纳入检查。以下是管理员维护的基础设施容器，不是 Berth 用户服务，目录挂载仅用于它自己的配置和状态：

```sh
sudo docker run -d --name berth-headscale --restart unless-stopped \
  --read-only --tmpfs /var/run/headscale \
  -v /etc/berth/headscale:/etc/headscale:ro \
  -v /var/lib/berth/headscale:/var/lib/headscale \
  -p 127.0.0.1:8085:8085 -p 3478:3478/udp \
  headscale/headscale:0.29.9@sha256:283bc78297214ae91da36c90ac0ee71c81a98afc2d47e0f4bd1eecde049ae1c8 serve
sudo docker logs --tail 100 berth-headscale
curl -fsS --resolve mesh.example.com:8085:127.0.0.1 https://mesh.example.com:8085/health
```

若同名容器/数据已存在，先检查并复用，不先删除。配置出错先停止此阶段。Headscale 容器与 TLS 字段参考 [官方站点容器指南](https://headscale.net/stable/setup/install/container/) 和 [TLS 指南](https://headscale.net/stable/ref/tls/)，本例的字段基于仓库固定版本，外部指南不代表已在目标节点验证。

容器名、`/etc/berth/headscale` 与 `/var/lib/berth/headscale` 这两个宿主机目录的挂载方式，也是「迁移面板到其他节点」把 Headscale 一并迁走的前提（见 [RECOVERY.md](RECOVERY.md) 的「Headscale 随面板迁移」）：数据放在 Docker 卷里、接自定义网络或以 systemd 服务运行的 Headscale 不能自动随迁。容器改了名字时在 panel 上设置 `BERTH_HEADSCALE_CONTAINER`。证书续期任务和防火墙规则不随迁，换机后要在新机上重新配置。

配置独立的证书续期任务：成功续期后把 `/etc/letsencrypt/live/berth-mesh/fullchain.pem`、`privkey.pem` 更新到上述受限路径，再重启 `berth-headscale` 加载新证书；安排维护窗口并复查 `/health`。保留 Certbot 原凭据文件，并验证续期定时器与 `certbot renew --dry-run`。不要只复制一次证书然后遗漏续期。除非把证书交给 Berth（§8.4），Berth 不会续期它，只在到期前 14 天告警。

### 8.4 连接 panel 与 Headscale

在每个节点（含控制节点）安装官方 Tailscale Linux 客户端，启动 `tailscaled`，检查 `/dev/net/tun`。不要执行登录 tailscale.com 的命令。当前安装入口见 [Tailscale Linux](https://tailscale.com/download/linux)。

安装 Berth 测试过的版本并锁定，避免日常 `apt upgrade` 把它升走：

```sh
curl -fsSL https://tailscale.com/install.sh | sudo TAILSCALE_VERSION=1.104.7 sh
sudo apt-mark hold tailscale
```

**先把 Headscale 升到 0.29.8 或更高，再让任何节点使用 Tailscale 1.106 或更高版本。** 旧版 Headscale 会把对端的版本报错（[juanfont/headscale#3724](https://github.com/juanfont/headscale/pull/3724)）：1.106 的节点因此使用旧版本节点不会应答的握手方式，两者之间完全不通。常见现象是跨节点服务报 `ECONNRESET`，`tailscale status` 里对端只有发送、没有接收。恢复方法是升级 Headscale，或把该节点退回 1.104.7：

```sh
sudo apt-get install --allow-downgrades --allow-change-held-packages tailscale=1.104.7
```

控制节点的 Headscale 达到 0.29.8 后，可以解除锁定（`sudo apt-mark unhold tailscale`），每次只升级一台，确认它与其他节点互通后再升下一台。弹性节点和黄金镜像会安装并锁定同一版本。镜像里已带 Tailscale 的节点会沿用镜像中的版本，因此用旧脚本制作的黄金镜像需要重新制作。

节点安装脚本会在改动机器之前检查这一点。面板已知 Headscale 低于 0.29.8 时，脚本拒绝 Tailscale 1.106 或更高版本的机器加入，并给出上面的降级命令；0.29.8 或更高时不提示；面板不知道版本时只给出警告。

**把 Headscale 交给 Berth 管理**：在节点页点「交给 Berth 管理」，之后就能在页面上升级、重启和回滚。这一步不改动机器：容器不重启，节点不重新加入，点「交还」即可撤销。升级时先备份数据，再用副本试运行新版本，约 10 秒完成切换；节点没有恢复时会自动换回旧版本。「证书设置」和「由 Berth 保存 API 密钥」可以把这两项也交给 Berth，之后请停掉自己的续期任务。启动方式与 §8.3 不同的容器可能不能接管，页面会说明原因。

继续自己管理时，从较早的 0.29 版本升级 Headscale，先备份 `/etc/berth/headscale` 和 `/var/lib/berth/headscale`，再用上面的镜像和相同挂载重建容器；停机期间不要重启节点。Berth 不支持 Headscale 0.30，它会对数据库做不可逆的修改。

在控制节点生成 Headscale API Key，把 stdout 重定向到 root-only 文件，避免显示出来：

```sh
sudo sh -c 'umask 077; docker exec berth-headscale headscale apikeys create --expiration 2160h > /etc/berth/headscale-api-key'
```

用安全编辑方式把该值保存到 `/etc/berth/panel.env` 的 `BERTH_HEADSCALE_API_KEY`。到期前轮换（或按上文交给 Berth 保存）。保留已有设置，添加以下环境项：

```ini
BERTH_HEADSCALE_URL=https://mesh.example.com:8085
BERTH_HEADSCALE_LOGIN_SERVER=https://mesh.example.com
BERTH_HEADSCALE_PUBLIC_HOST=mesh.example.com
BERTH_HEADSCALE_TLS_BACKEND=127.0.0.1:8085
BERTH_HEADSCALE_API_KEY=<上一步生成的API Key>
```

`BERTH_HEADSCALE_URL` 是 panel 自己访问 REST 的地址，必须能访问并通过 TLS 验证；本文让它使用证书匹配的 hostname，避免 `https://127.0.0.1` 名称不匹配。为控制节点本机配置 `/etc/hosts` 的 `127.0.0.1 mesh.example.com` 条目（保留其他条目），从而通过 loopback 访问 8085；其他节点仍通过公共 DNS 的 443 登录。执行前确认这种本机覆盖与现有网络规划相容。

先验证本机 `https://mesh.example.com:8085/health`，再重启 panel / 本机 agent 使配置生效。Berth 将创建 mesh 用户、维护 ACL，并通过节点连接下发加入命令；无需手工逐节点 `tailscale up`。

```sh
sudo systemctl restart berth-panel
sudo systemctl restart berth-agent
sudo journalctl -u berth-panel -u berth-agent --since '5 minutes ago' --no-pager
tailscale ip -4
tailscale status
```

从另一台机器检查公开的 `https://mesh.example.com/health`。证书错误、HTTP 代理升级协议错误或 443 不通时，不继续加业务节点。

**多入口 HTTP 可达性**：mesh 就绪后，让 panel 监听控制节点实际 mesh IP 的 7000，或监听 `0.0.0.0:7000` 并用主机和云侧规则只允许可信入口访问。单机的 `127.0.0.1:7000` 不能给远程入口使用。用同版本安装器的 `--http` 持久化，更新本地健康检查/应急隧道目标；如果只绑定 mesh IP，还要保证系统启动时该地址先于 panel 可用。

按 §7 加入第二台节点后，检查双方 `tailscale status`、实际 peer 的 `tailscale ping <mesh-IP>`，再部署跨节点应用验证 HTTP。显示 DERP 中继表示直连未建立，应查 UDP、NAT 和安全组；中继可工作，但吞吐与延迟需按业务实测。

### 8.5 私有 registry 与独立构建节点

没有 registry 时，构建出的本地镜像留在构建机器，构建必须落在可运行服务的节点；仅把机器标为 builder 不会解决镜像分发。

需要跨节点复用构建镜像时，panel 可启用 `--registry`。它需要访问本机 Docker，安装器默认的 `berth` 用户没有这项权限：

```sh
sudo usermod -aG docker berth
```

在 `/etc/berth/panel.env` 的 `BERTH_PANEL_EXTRA_ARGS` **合并** `--registry`，不要覆盖已有参数。无 mesh 的 LAN 模式同时设置 `--registry-addr 10.10.0.10:5000`；mesh 模式默认使用控制节点 mesh IP 的 5000。重启 panel 后验证 registry 只绑定该私网地址，agent 信任内部 CA，完成一次实际 push/pull，再启用独立 builder。

不同 CPU 架构的构建还需要匹配构建目标及 binfmt/QEMU 支持；“节点 online”不代表所有跨架构构建都会成功。多节点网络、镜像和调度契约见 [架构 §10](ARCHITECTURE.md#10-multi-node-p1)。

### 8.6 控制连接走 mesh

agent → panel 的 gRPC（TCP 7001，mTLS）在节点加入 mesh 后改走 mesh：面板把自己的 tailnet 地址（形如 `100.64.x.y:7001`，以节点页显示为准，不要猜）下发给能理解它的 agent；agent 先验证这条路径（控制节点是在线的 tailscale peer、TCP 能连通、严格 TLS 握手通过且证书覆盖该 mesh 地址、gRPC 有响应），再把控制流切过去，切换期间公网连接继续服务。之后每次重连都先拨 mesh 地址，所以 agent 或 panel 重启后仍走私网；mesh 不可用时回退公网，并按退避重试 mesh。细节见 [CONTROL-PLANE-OVER-MESH.md](CONTROL-PLANE-OVER-MESH.md)。

前提：

- **面板主机自己必须是 mesh 成员。** 只运行 Headscale 的机器没有 tailnet 地址；这时节点页“面板地址”卡片会提示“控制面没有 mesh 地址”，所有 agent 继续走公网。把控制节点加入 mesh（控制节点上的 agent 会做，或手动对你的 Headscale 执行 `tailscale up`），等下一次 mesh 同步即可。
- gRPC 监听必须覆盖 mesh 地址：保持安装器默认的 `--grpc 0.0.0.0:7001`，或者同时绑定 mesh IP。
- panel 和 agent 都是带这个功能的版本。旧 agent 继续走公网，行为不变；节点页显示为“公网”。

上线顺序：

1. 先升级 panel，再升级 agent。节点页上每个在线节点都显示控制连接路径（mesh 或公网）、面板看到的对端地址，以及切换失败时的原因（“上次切换到 mesh 地址失败：…”）。
2. 逐台确认显示 mesh，**并且**确认重连后仍是 mesh：重启该节点的 agent（或等一次自然重连）后再看一次。
3. 之后才能对这台节点的来源关闭公网 7001；所有节点都确认后再全局关闭。即将注册的新节点来源 IP 仍要放行：首次注册时还没有 mesh。
4. 切换一直失败的节点会保持公网连接；先按页面显示的原因处理（手动改过的 ACL 少了控制节点规则、面板主机退出了 mesh、证书早于 mesh SAN 则由 panel 自动重签），再考虑关端口。

对仍显示“公网”或尚未确认重连的节点关闭 7001 会让它离线；重新放行端口即可恢复。

## 9. 数据库外部访问：节点域名与平台证书

数据库在服务内部网络可用，不代表已经对外开放。打开服务“连接”页的外部访问，设置允许的客户端 CIDR，保存后读取**实际 host、port、TLS 模式和运行状态**，按该节点开放对应端口。

### 默认自签模式

主机名可使用 §7.1 配置的节点公网地址；从连接页取得 CA，客户端同时验证 CA 与主机名。不要用 `sslmode=disable` 或关闭证书校验来证明成功。改节点域名后重新核对证书包含的 TLS hosts 和生效状态。

### 平台公共证书模式

1. 平台已设置 `--base-domain` 和默认 DNS Provider。
2. 平台 DNS Provider 页开启“数据库证书”，或执行 `berth platform https-db-certificate --enabled`。
3. 等待 `*.db.preview.example.com` 签出。这个通配符与 `*.team1.preview.example.com` 不同。
4. 数据库外部访问选择“平台通配符证书”，再保存。`certificate_pending` 表示尚未满足条件，不是已开启成功。
5. 从响应/页面读取服务的实际专用域名，形如 `<org-slug>-<service-dns-label>.db.preview.example.com`；不要自己拼接 ID。
6. 系统为该模式的数据库域名对账 A 记录，指向**数据库所在节点**；执行页面 DNS 检查。不能把这批数据库域名统一指到 HTTP 入口。
7. 用实际数据库客户端从允许的外部地址发一次连接/只读查询；检查证书校验、端口和 CIDR 均生效。

此模式不使用节点公网域名作为最终连接 host，服务域名在节点移动后保持稳定。MongoDB、libSQL 当前不提供该外部 TLS 监听能力，不能照抄 Postgres/Redis 的流程。具体引擎与接口见 [数据库 TLS 说明](DNS-PROVIDERS-AND-DB-TLS.md) 和 [API](API.md)。

数据库外部端口是 TCP，**不会因此获得 HTTP QPS/状态统计**。

## 10. 最终验收与交付

| 项目 | 检查方式 | 通过条件 |
|---|---|---|
| 进程 | systemd、容器、版本 | panel/agent 正常，预期节点在线，版本记录明确 |
| 面板 | 外部 HTTPS healthz + 登录 | 无跳过 TLS 校验；域名已切换，CLI / 安装脚本地址正确 |
| 资源 | 节点资源页、磁盘、实际运行时 | 容量可用，知道是否启用 runsc，没有假定无限构建余量 |
| 生成域名 | 实际生产 hostname 的 DNS + TLS + 应用请求 | 到达入口，SAN 正确，应用健康 |
| Preview | 测试 PR 或手动 Preview | 环境与 URL 真实存在，变量/访问保护符合预期 |
| 多入口 | 对每个 IP 执行 `curl --resolve` | 每个入口都有证书和路由，能访问远程 worker |
| 节点域名 | 逐个 dig、节点 API 回读 | 各自指向对应机器，没有把 worker 写成面板 endpoint |
| mesh / registry（如启用） | peer 通信、跨节点部署、实际 push/pull | 不止 agent 连接成功，真实数据流和镜像分发也成功 |
| 数据库外部访问（如启用） | 允许来源的客户端只读操作 | 正确 host/port/TLS/CIDR，不使用跳过校验 |
| HTTP 监控 | 对测试 HTTP 服务请求后等采样落盘 | 监控 Tab 有 QPS/状态；数据库/内部服务仅资源监控 |
| 备份 | 按恢复文档执行验证 | 控制面独立密钥可恢复；数据库/业务卷另有方案 |

HTTP 监控复用 Traefik 的 Prometheus scrape，无需额外安装 Traefik 插件或逐请求运行 MoeJS。入口应启用 `--metrics.prometheus=true`、`--metrics.prometheus.addrouterslabels=true`，agent 使用 `--traefik-metrics http://127.0.0.1:8083/metrics`（标准安装器已配置）。panel 与入口 agent 都需要支持新协议；第一次只建立基线，通常需等待至少一个完整分钟及落盘宽限，短暂无数据不等于零流量。保留周期为 7 天，按现有小时清理任务执行；API 查询也限制到 7 天。

AI 的最终交付至少包含：实际版本/安装来源、各节点 ID/角色/IP/域名、面板 URL、基础域与组织 slug、DNS 变更表、证书状态与到期时间、网络模式、一次真实部署/Preview 的验收结果、备份与恢复位置、尚未通过的检查。只写凭据的位置或引用，绝不输出其值。未实测的项目明确标为未验证。

## 11. 日常维护、升级与应急

### 参数持久化

安装器重跑读取 `/etc/berth/install.env`，并重写 `BERTH_PANEL_ARGS`、`BERTH_AGENT_ARGS`。自定义 flags 放对应 `BERTH_*_EXTRA_ARGS`，独立秘密环境项放自己的行。编辑前备份文件、保留权限，合并而不是覆盖。不要把 systemd 的 EnvironmentFile 当成可随意 `source` 的 shell 脚本。

修改 env 内容后重启对应服务；修改 unit/drop-in 后先 `systemctl daemon-reload`。agent 重启前等活跃构建结束，panel 重启与 Headscale/registry 调整均需观察连接恢复。重跑安装器升级与修复会影响服务进程，不要在没有核对状态时并发执行。

### Dataplane（`berth-dataplane.service`）

Agent 转发器的监听、已转发的连接（east-west 流量、复制版 Redis）以及复制版 Redis 的外部 TLS
端口都在 `berth-agent dataplane` 里，它是单独的 unit。重启、升级或停止 `berth-agent` 不会碰它，
所以这些连接能挺过 Agent 重启和自更新；二进制变了时 Agent 会原地升级 dataplane（连接交接过去，
外部 TLS 会话重连一次）。`systemctl restart berth-dataplane`（或它崩溃）会断开所有转发中的连接，
客户端几秒内重连；维护时不要重启它，安装脚本也只启动、从不重启它。Agent 的 `--forwarder off`
会清空它（回退到 HAProxy envproxy）；手动退回到比 dataplane 更早的 Agent 二进制前，先执行
`systemctl disable --now berth-dataplane`、`rm /etc/systemd/system/berth-dataplane.service` 和
`systemctl daemon-reload`（`berth-agent.service` 带 `Wants=berth-dataplane.service`，开机时会把
已禁用的 unit 再拉起来，而旧二进制没有 dataplane）。dataplane 不响应的节点会在节点页显示警告。

### 回退到没有 dataplane 的版本（v0.1.12）

旧版面板不会重新拉起本版本停掉的 Redis 代理。按以下顺序回退：

1. 在每个节点的 `BERTH_AGENT_EXTRA_ARGS` 里加上 `--forwarder off`，然后重启 `berth-agent`。
2. 等每个复制版 Redis 重新跑起 HAProxy 代理。面板会在几分钟内为每个库排一次重新部署；看它的部署记录确认。
3. 在每个节点执行 `systemctl disable --now berth-dataplane`、
   `rm /etc/systemd/system/berth-dataplane.service` 和 `systemctl daemon-reload`。
4. 先降级面板，再降级 agent。

如果先回退面板，每个复制版 Redis 都会没有路由和名字，直到手动重新部署。

回退会重新运行 HAProxy（envproxy 和 Redis proxy），每个节点都需要固定版本的 HAProxy 镜像：节点清理从不删除它（无论叫什么名字），但从未有过该镜像且访问不了 Docker Hub 的节点需要先手工导入（见“升级后部署仍使用 HAProxy”）。

### 重启 Docker，以及手动停止容器

Docker 重启、升级或崩溃后，Berth 会把之前在运行的内容恢复：Agent 启动本节点的 Traefik，面板启动服务实例，并在对应部署的时间线上写明。Docker 恢复响应后几秒内完成（数据库需要先恢复数据时会更久），不需要操作。已暂停和休眠的服务保持停止。

正在进行的备份会以 “interrupted” 失败。定时备份会自动重试，连同第一次最多三次，每次间隔十分钟；手动备份请自己重新发起。

你自己停掉的容器（`docker stop` 或 `podman stop`）会保持停止，重启 Docker、Agent 或面板都不会把它拉起来：

- `berth-traefik`：在你执行 `docker start berth-traefik` 之前，本节点上的所有站点都无法访问。
- 服务实例：控制台显示 “Stopped outside Berth”。重新启动该容器，或重新部署服务。想长时间停掉一个服务，请在控制台里暂停它。

**Docker 下的例外：** 只有 `berth-agent` 正在运行并且连着 Docker 时，Berth 才能看到你的停止操作。如果你在 Agent 停止期间停掉容器（或者停掉容器后马上停止 Docker），Agent 无法判断是谁停的，会把它重新启动。请在 Agent 运行时再停一次。如果要让 Traefik 在任何情况下都不启动，请修改它的重启策略：

```bash
sudo docker update --restart=no berth-traefik
```

要恢复，改回 `--restart=unless-stopped` 并启动容器。Podman 会自己记录你的停止操作，没有这个例外。

### 升级与离线安装

- 带内存预留的版本：团队内存配额改按每个服务的预留计算。预留默认等于整个上限，不调低就没有变化。节点内存用完时停容器的先后顺序需要新 agent，并且在创建容器时才设定。升级前创建的容器会**最后**才被停，排在重新部署过的数据库之后，所以 agent 升级完后要**把所有服务重新部署一次，数据库也包括在内**（见 ARCHITECTURE “Memory reservations and OOM priority”）。
- 带读地址的版本（`POSTGRES_READ_URL`、`MYSQL_READ_URL`、`REDIS_READ_URL`）：PostgreSQL 和 MySQL 的代理脚本变了，所以**升级后每个 PostgreSQL 和 MySQL 数据库的第一次部署会替换一次代理**。这些数据库的客户端在旧代理排空时重连一次，由代理持有的外部端口在新代理健康前拒绝外部连接；请安排好这次部署（见 ARCHITECTURE §16b "Read entries"）。先升级 panel 再升级 agent；`--db-read-max-lag`（默认 30 秒）决定落后的副本何时离开读入口。Redis 读端口由 agent forwarder 提供；仍用 HAProxy 的数据库由 HAProxy 代理提供（没有延迟阈值）。
- 区域服务、对象存储集群、数据库迁移和 Podman forwarder 的版本（v0.2.1）。先升级 panel，再升级每个 agent；大多数功能需要新 agent，旧 agent 保持旧行为（没有网关、没有区域单元、没有读热备），控制台会按节点说明。
  - **Podman 节点：** agent 升级后 forwarder 开始运行（§7.5）。升级前创建的容器仍用引擎自带的 DNS，算旧容器：**把应用重新部署一次**（数据库在下次部署时）才会切到 forwarder。在那之前复制型 Redis 仍用 HAProxy。
  - **使用对象存储的应用：** `BERTH_S3_INTERNAL_ENDPOINT`，以及有热备提供读之后的 `BERTH_S3_READ_*`，只在部署时注入：在装了新 agent 的节点上把它们重新部署一次。在那之前它们走公开端点，仍能工作。
  - **区域 KV 和队列：** 先升级所有 agent，再把项目切到 `regional`。旧 agent 仍收到 home 单元，行为和 `single` 一样。
  - **WAF：** 发布包现在带 `berth-waf` 插件，`install.sh`（和面板自更新）按 `SHA256SUMS` 校验并装到 `<data-dir>/plugins/bundled/<version>/`。没有任何插件的节点显示 `rules_only`，仍执行自定义规则和限流。
  - **带 ufw 的 Docker 节点：** 升级后的 agent 自己装上 `ACCEPT` 规则，不需要改 ufw。
- 带 Headscale 管理功能的版本：不需要任何操作。现有 Headscale 保持原样运行，在你交给 Berth（§8.4）之前仍由你管理；面板会开始显示它的状态并发送告警。交给 Berth 之前，先升级控制节点的 agent。
- 面板更新使用公开 R2，默认每 6 小时检查；也可手动检查。先 panel 后 agents，确认全部完成，离线节点另行追踪。
- 带 Redis 内存上限的版本（v0.5.29）：新建的 Redis 和 Valkey 数据库把数据限制在容器内存的三分之一到一半左右（`REDIS_MAXMEMORY=auto`，有 gVisor 时更低），写满时拒绝写入，而不是被系统杀掉。已有数据库不变。节点使用 gVisor 时，请把已有数据库的内存上限调到 `used_memory`（`redis-cli INFO memory`）的两倍再加 76 MB 以上，然后添加变量 `REDIS_MAXMEMORY=auto` 并重新部署。旧版本做的 Redis 和 MongoDB 备份可以用这个版本还原；Redis 的修复在 Agent 里，所以 Agent 也要升级。
- 带 Traefik v3.8.3 的版本：agent 升级后会自己替换本节点的 `berth-traefik`，不需要手动操作。它会先下载镜像，所以每个入口节点要能访问 Docker Hub。替换时该节点的 80/443 会中断几秒；只有一个入口节点时，请选空闲时段升级。新容器起不来时，agent 会退回原来的镜像，并记录日志 `traefik upgrade: could not replace container`。下载失败时旧 Traefik 继续服务，agent 会自动重试。用 `sudo docker ps --filter name=berth-traefik` 检查（Podman 节点用 `podman`）。你自己运行的 Traefik（`--no-traefik`）不会被改动。
- 可选 WAF/MoeJS 使用匹配版本的独立签名资产；普通业务服务不需要添加插件依赖。
- 通过同版本安装器重跑可修复安装；升级使用新版本脚本与 `--version`。不要无意降级。
- 离线时准备版本对应的 tar.gz、`SHA256SUMS`、签名和安装器，执行 `sudo sh install.sh --from-dir <目录> --require-signature`。
- 升级备份不代替异地灾备。按 [RECOVERY](RECOVERY.md) 保存独立恢复密钥、验证归档、测试恢复；计划控制面迁移另读 [HANDOFF](HANDOFF.md)。

### 应急恢复面板域名

保留 SSH。如果域名配置导致无法登录，先用 SSH 隧道连接实际 HTTP listener。需要清除面板域名时，在控制节点停止 panel 后执行：

```sh
sudo systemctl stop berth-panel
sudo -u berth /opt/berth/berth-panel --data-dir /var/lib/berth/panel --reset-panel-domain
sudo systemctl start berth-panel
```

路径需按实际安装调整。该命令清除数据库里的域名设置；还需检查安装参数中 `--panel-url` 的回退值，必要时用同版本安装器 `--domain ''` 清除安装器保存值。它不会自动把 loopback listener 改成公网监听。通过 SSH 隧道重新登录后修复；不要删 SQLite、master key 或 CA。

### 卸载

按 [UNINSTALL](UNINSTALL.zh-CN.md) 操作：先在面板中移除每个节点（排空、下线、删除），再用 [scripts/uninstall.sh](../scripts/uninstall.sh) 卸载 worker 与 ingress 节点，最后卸载控制节点。脚本不加 `--yes` 时只演练；`--keep-data`（默认）保留数据目录、配置和卷以便重装，`--purge` 一并删除。在控制节点上，`--purge` 还会删除 Headscale 容器、升级后保留的旧版本（`berth-headscale-prev`）及其数据、配置和备份（`/var/lib/berth/headscale-backups`）：仍在 mesh 中的节点会永久失去组网控制面，脚本在演练时也会给出警告。无法识别的 Headscale 容器会连同数据一起保留。执行前先备份（[RECOVERY](RECOVERY.md)）。DNS 记录和服务商 Token 需在服务商处手工删除。

## 12. 排错表

| 现象 | 优先检查 | 下一步 |
|---|---|---|
| 安装器报端口占用 | `ss -lntup`、Docker 已有入口 | 找到所属业务，规划迁移或自管 Traefik；不要直接杀进程 |
| 空闲节点上 Berth 内存偏高 | 节点内存分解、`/proc/<pid>/status` 中 `berth-panel` / `berth-agent` 的 `RssAnon` | 与 [IDLE-FOOTPRINT.md](IDLE-FOOTPRINT.md) 的基线对比；用 `--pprof` 采样；在服务的环境文件中调整 `GOMEMLIMIT` / `GOGC` |
| 面板 DNS 检查不通过 | A/AAAA、CDN 代理、在线 ingress、公网 IP | 修正记录或节点实际地址，重新检查 |
| Preview 能解析但 TLS 错误 | 实际 hostname 层级、SAN、每个入口的证书 | 申请组织层的通配符；不能用上层通配符替代 |
| DNS Provider 测试成功但签发失败 | TXT 写权限、zone/CNAME 委派、传播、ACME 错误 | 修权限，等待退避或对失败申请 retry |
| 新组织 Preview 不通 | 新组织的 DNS wildcard 是否存在 | 新增对应组织入口记录；自动签证书不等于自动建 A 记录 |
| `/install.sh` 返回 503 | 面板有效 URL 是否 HTTPS、agent 下载文件是否齐全 | 先完成面板域名切换并检查版本文件 |
| node online 但跨节点 502/503 | backend IP 是否仍 loopback、mesh ACL、后端端口、健康状态 | 先验证入口到实际后端，再重部署测试服务 |
| 非控制入口的面板/Preview 登录失败 | panel HTTP 是否仅绑定 `127.0.0.1` | 改为入口可达的私网 listener，并限制防火墙 |
| agent 连不上新域名 | `:7001`、DNS only、endpoint SAN、旧节点支持情况 | 保留旧地址，修复新链路后逐台确认 |
| 节点重启后容器在运行，但访问不到 | `docker inspect -f '{{json .NetworkSettings.Networks}}' <容器>` 输出 `{}`；Docker 为 29.0 至 29.9 | agent 连上面板后 Berth 会自动补回网络（见部署时间线）；把 Docker 升级到 29.10.0 或更高 |
| 节点公网域名没有网页 | 节点角色、是否存在 HTTP router | 该字段不是网站；按数据库 TCP 或真正服务域名验证 |
| mesh 一直未就绪 | tailscaled、TUN、Headscale API Key/ACL、TLS | 检查 panel/agent 日志；不要绕过 mesh 检查强行调度 |
| 只有 DERP、速度慢 | UDP 41641、STUN、NAT、云安全组 | 修直连并实测；不是换一个域名就能解决 |
| 镜像/构建下载失败 | 失败的 registry、DNS、架构、信任链、授权 | 按 §13 分别处理 Docker / BuildKit / GitHub 下载 |
| 数据库显示外部设置但连不上 | 实际生效状态、port、节点 DNS、CIDR、证书 hosts | 用真实客户端逐层检查，不要把“保存成功”当可连接 |
| HTTP 指标一直为空 | 是否有公共 HTTP domain、agent 版本、scrape、实际请求 | 等首分钟，查入口指标；数据库/内部服务无此统计是预期 |
| 升级后数据库部署仍在使用或拉取 HAProxy | 部署时间线里点名节点和原因的那条事件 | 见下文“升级后部署仍使用 HAProxy” |
| Podman 节点：容器里服务名解析不了，或其 Redis 仍用 HAProxy | `podman exec <ctr> cat /etc/resolv.conf`、`ip -4 addr show dev berth-vip`、`ss -lunp 'sport = :53'` | 见下文“Podman 节点上的 forwarder” |
| ufw 或 firewalld 节点上的容器访问 KV、队列、config 或 S3 网关（7300–7306）超时 | agent 版本；`iptables -S BERTH-ISO-IN \| grep 'dport 73'` 每个网桥是否都是 `-j ACCEPT` | 升级 agent（旧版写的是 `RETURN`，之后被宿主机的丢弃策略丢掉）；不要把这些端口对网络开放 |
| 数据库 multi-ingress 节点一直不就绪，或客户端经它连不上 | 数据库外部访问页里该节点的状态和原因；`ss -ltn` 看端口；宿主机防火墙 | 在该节点防火墙放行外部端口（§2、§7.5）；agent 没有 forwarder 的节点是 `agent_too_old`；DNS 在几秒内跟随就绪状态，已解析的客户端会按 60 秒 TTL 保留旧地址 |
| PostgreSQL 或 MySQL 主节点所在机器没了，写入挂起或失败 | 数据库页的成员卡片，`GET .../database/promotion` 的 `blockers` | 不会自动切换。过了 `--offline-grace`，由所有者提升一个副本，见 [RECOVERY](RECOVERY.md) §5a。Redis、libSQL 和 MongoDB 自己恢复 |
| PostgreSQL 部署失败，提示 “open transactions would have made every query behind its proxies wait” | 错误里的数据库名、阶段和时长；是哪个服务一直开着这个事务（通常是租约或 advisory lock） | 没有暂停也没有重启任何东西。在该服务的设置页暂停它，让它自己停下并释放事务，再部署数据库，最后恢复该服务。不要在服务器上直接断开它的连接：它可能正在保护进行中的工作。见 ARCHITECTURE §16b “Before a pause” |
| 节点回来后，原来的数据库主节点拒绝写入 | 服务时间线里的隔离和排队的复制事件 | 预期行为：原主节点被隔离，并从新主节点重新复制；等面板排的那次部署完成 |
| 对象存储集群返回 503 或显示 `no_quorum` | 存储页的成员列表和 `storage_*` 告警 | 必须有多数成员在线。把节点恢复，或替换节点已永久丢失的成员；选举期间落到旧 leader 的写入会得到一次 503，由 SDK 重试 |
| 公开桶域名返回旧对象 | 桶的缓存设置；响应里的 `X-Berth-Cache` | 覆盖和删除不会自动清除缓存：等 TTL 加 stale-while-revalidate，或在存储页按前缀清除；见 [EDGE-CACHE](EDGE-CACHE.md) |
| 区域队列的消息一直没到 | 队列页里每个地域的积压和消费者 | 带 `region` 发出的消息只由运行在该地域的消费者接收；在那里起一个，或不带 `region` 发送 |
| 城市请求头（`X-Berth-Client-City`）不出现 | 平台 geo 设置里的 `city`、节点的 geo 状态（`city`、`city_database`）、节点日志里的 `GeoIP city database download failed` | City Lite（约 130 MB）是第二个下载，失败会按退避重试；国家请求头不依赖它。见 [GEO-ROUTING](GEO-ROUTING.zh-CN.md) |
| WAF 节点显示 `rules_only` | 平台 WAF 页的节点状态和原因 | 没有插件可部署：用带 `berth-waf` 的发布包，或与面板版本一致的签名发布；期间自定义规则和限流仍然生效 |
| 用户被两步验证拦在登录外 | 他们的恢复码；审计日志 | 用恢复码登录（每个只能用一次）。平台管理员可以为他们关闭两步验证（用户的“重置两步验证”，即 `DELETE /platform/accounts/users/{user}/two-factor`，需二次验证）；用户会收到邮件，并可再次开启 |
| 容器带卷、内存上限接近 1 GiB，启动后不久被杀（`container.oom`），容器内 `free` 显示的已用内存比上限还多 | 服务的内存上限；应用是否映射大文件（LMDB：Meilisearch 及捆绑它的应用） | 调高内存上限（Meilisearch 给 3 GiB）；见下文“已知的 gVisor 行为” |
| .NET 应用在 Docker 节点上启动即失败，报 `NetworkInformationException (95)` / `NetworkChange.CreateSocket` | 节点的容器引擎（Docker，不是 Podman） | 关闭应用的网络变化检测（Jellyfin：`JELLYFIN_DetectNetworkChange=false`）；见下文“已知的 gVisor 行为” |
| OpenSearch 每隔几秒记录 `FSService IoStats Or DeviceStats are Missing` | 节点运行 gVisor（沙箱没有 `/proc/diskstats`） | 无害，无法隐藏；见下文“已知的 gVisor 行为” |
| 卷上的 OpenSearch / Elasticsearch 被杀（`container.oom`）或内存显示虚高 | 是否设置了 `node.store.allow_mmap=false` | 添加变量 `node.store.allow_mmap=false`；见下文“已知的 gVisor 行为” |

### 升级后部署仍使用 HAProxy

所有节点都运行 forwarder（v0.1.13 及以后）且服务都重新部署过之后，多副本 Redis/Valkey 应当不再有 HAProxy proxy，
外部 TLS 端口由节点的 dataplane 提供，任何节点都不再需要 `haproxy:3.4.7-alpine@sha256:2caaf8b1…`。
HAProxy 只是回退路径（`--forwarder off` 或旧 agent）。如果部署仍然启动、保留或拉取 HAProxy，时间线里会有一条事件说明原因：

- `The database starts|keeps its HAProxy proxies (…) instead of the agents' forwarders: node X runs container(s) of this environment created before the agent resolver, …: service "app", job run run_…`
  —— 这些容器在升级前（或 forwarder 关闭期间）创建，仍通过 HAProxy 解析 Redis 名称。逐个重新部署点名的服务；点名的 job run 结束或重跑即可。
  其他数据库的成员和连接池（PgBouncer、ProxySQL）不计入。“the panel does not know” 的容器是残留，到该节点 `docker rm -f <id>`。
- `… the agent on node X does not forward databases itself (<原因>)` —— 该节点 forwarder 未开启，括号里是 agent 自己给出的原因
  （非 root、`--forwarder off`、VIP 段 `198.18.0.0/15` 被 TUN 代理的 fake-IP 占用（换一个 `--vip-range`）、dataplane 未响应、53 端口被通配解析器占用）。修好后重启 `berth-agent`。
- `… cannot serve the database's external TLS port itself` —— 升级该节点的 agent。
- `the decision is still pending: …` —— 部署已等待 25 秒；节点在线、dataplane 正常（`journalctl -u berth-dataplane`）后再部署一次。

在节点上自行查看遗留容器：

```sh
docker ps --filter label=berth.managed=1 \
  --format '{{.ID}} {{.Names}} instance={{.Label "berth.instance"}} job={{.Label "berth.job"}} resolver={{.Label "berth.resolver"}} system={{.Label "berth.system"}}'
```

运行中、带 `instance` 或 `job`、`resolver` 为空且 `system` 为空的行就是遗留容器。

### Podman 节点上的 forwarder

Podman 节点上的容器通过网络网关上的 aardvark-dns 解析，它把不认识的名字交给 agent 的 DNS，后者监听在该网络专属的
地址上（`berth-vip` 上的一个 `/32`，取自 `--vip-range`）。按顺序检查：

1. 节点报告了 forwarder：节点页面（或 `journalctl -u berth-agent | grep forwarder`）显示 `agent forwarder on`，
   或给出关闭原因（非 root、`--vip-range` 与主机网络重叠、dataplane 未响应、53 端口被通配解析器占用）。修好后重启 `berth-agent`。
2. `ip -4 addr show dev berth-vip` 除服务的虚拟 IP 外，每个环境网络还有一个地址；`ss -lunp 'sport = :53'` 显示
   `berth-dataplane` 监听在这些地址上，aardvark-dns 监听在各网关（`10.89.x.1`）上。缺少 DNS 地址说明该网络还没在节点上，或
   agent 添加失败（看它的日志）。
3. 在容器里：`cat /etc/resolv.conf` 是网关加 `search agent.berth.internal` 与 `ndots:15`；
   `podman inspect <ctr> --format '{{.HostConfig.Dns}} {{index .Config.Labels "berth.resolver"}}'` 第一个是该网络的 DNS 地址，
   标签是 `agent-search`。没有该标签的容器是在 agent 更新前（或 forwarder 关闭期间）创建的：重新部署它。
   相对名字可用（`nslookup redis`）；在宿主机上 `dig @<该网络的 DNS 地址> redis.<env>.berth.internal` 同样能应答。
4. `iptables -S BERTH-ISO-IN | grep 'dport 53'` 对每个环境网关列出一条来自自己网桥的 `ACCEPT` 和一条 `DROP`；
   没有规则点名 DNS 地址，且 `-d 198.18.0.0/15 -j DROP` 在它们之前。
5. 只有公网域名失败：agent 的 DNS 把它们转发到宿主机解析器（`/etc/resolv.conf`，否则 `/run/systemd/resolve/resolv.conf`）；
   用 systemd-resolved 时 `resolvectl status` 必须有上游。dataplane 停止期间 aardvark-dns 超时后会改用宿主机解析器，所以只有 Berth 名字失败。

在 Podman 节点上查看遗留容器：用 `podman ps`，参数与下面相同。

**节点访问不了 Docker Hub。** agent 会直接使用节点本地已有的 Berth 固定代理镜像（按 digest 固定的 `haproxy`、`edoburu/pgbouncer`、`proxysql/proxysql`），
不再询问 registry：无论是原引用、经镜像站拉取（同 digest 不同名称），还是 `docker load` 导入的（任何名字，哪怕只是一个普通 tag）。只认节点架构对应的那份镜像，节点清理也会保留它。手工导入方法（在能拉取的机器上，选节点的架构）：

```sh
docker pull --platform linux/amd64 haproxy:3.4.7-alpine@sha256:2caaf8b1a1ef67f3f1ea9b721f2821675d3ba4500fb518e23884fecb93e8dbaa
docker tag haproxy:3.4.7-alpine@sha256:2caaf8b1a1ef67f3f1ea9b721f2821675d3ba4500fb518e23884fecb93e8dbaa haproxy:3.4.7-alpine
docker save --platform linux/amd64 haproxy:3.4.7-alpine -o haproxy.tar   # 旧版 Docker 去掉 --platform
scp haproxy.tar node:/tmp/ && ssh node docker load -i /tmp/haproxy.tar
```

修复之前的 agent 对 digest 引用总会访问 registry（Docker 本身即使镜像已在本地也一样），所以旧版本上只能给节点 registry 访问能力：
在 `/etc/docker/daemon.json` 配可信的 `registry-mirrors`，或给 dockerd 配 HTTPS 代理（§13）。某个节点仍拿不到镜像时，数据库部署会保留该节点上正在运行的 proxy
（没有的话该节点的客户端经其他节点的 proxy 访问），并给出警告事件；一个 proxy 都不剩时失败，该节点的 PgBouncer 会保留与配置不同的连接池模式时也失败。

**升级前创建的 PgBouncer / ProxySQL。** 它们会在所属数据库的下一次部署中被替换一次（事件 `… is replaced (it was created before the agent resolver …)`）：
先启动新连接池，再暂停旧的（正在执行的查询跑完；仅限事务模式的 PgBouncer 和 ProxySQL，会话模式的 PgBouncer 不暂停，会话在停止时结束），然后停止；旧连接池上的空闲客户端连接重连一次。之后，等环境里的服务都重新部署过，
节点会在最后一个遗留容器消失 15 秒后撤掉该环境的 HAProxy envproxy。

### 已知的 gVisor 行为

节点有 gVisor（`runsc`）时，服务运行在它之下，有五处与普通 Docker 主机不同：

- **卷上的内存映射文件按整段映射计入内存上限。** 第一次访问卷上被映射的文件，就按整个映射长度计费，而不是按实际访问的页，所以映射大文件的数据库（LMDB：Meilisearch 及捆绑它的应用；Qdrant 的磁盘模式和 ClickHouse 程度较轻）需要比普通 Docker 更大的内存上限，容器内 `free` 的数字也会虚高。卷上的 Meilisearch 空闲时 1 GiB 就会被杀，建索引时 2 GiB 也会被杀，3 GiB 能正常运行，建议给 3 GiB。宿主机为什么计入这么多内存尚未完全弄清；节点内存就是预算，小节点上每个节点放一个这样的服务。
- **Docker 节点收不到网络变化通知。** Docker 节点上 netlink 路由套接字不能订阅（Podman 节点可以），.NET 的 `NetworkChange` 因此失败。Jellyfin：设置 `JELLYFIN_DetectNetworkChange=false`。
- **ClickHouse 26.3** 需要设置 `skip_binary_checksum_checks`。
- **OpenSearch 每隔几秒记录 `FSService IoStats Or DeviceStats are Missing`**（带 `ValidationException` 堆栈的 WARN），因为沙箱没有 `/proc/diskstats`。无害，也无法隐藏。
- **卷上的 OpenSearch 和 Elasticsearch** 应设置 `node.store.allow_mmap=false`：它们会映射索引文件，而 gVisor 按整段映射计费（见第一条）。变量名含点号；变量名现在允许点号和连字符。

## 13. 下载受限环境

每台节点分别验证，不能以本地电脑能下载代替服务器结果。保持 HTTPS 和 digest/签名验证；不要把某次测速或第三方镜像站当成长期可用保证。

- **Docker Hub**：管理员将可信的 HTTPS `registry-mirrors` 合并到 `/etc/docker/daemon.json`，保留 `runtimes.runsc`、日志及其他字段；reload Docker 后用 `docker info` 和实际拉取验证。Berth 会传给独立 BuildKit，配置变化在其空闲重建后生效。
- **GHCR 的 Docker 拉取**：Docker containerd image store 的 registry hosts 配置与 Hub mirrors 不同；先确认 `docker info -f '{{ .DriverStatus }}'` 包含相应 snapshotter。仅在所用 Docker 版本支持时配置 `/etc/docker/certs.d/ghcr.io/hosts.toml`，普通公共镜像站只给 `pull`，保持 `skip_verify = false`。tag 解析仍可能需要官方 GHCR。不要为此直接切换现有 image store。
- **BuildKit 的 GHCR 拉取**：独立 BuildKit 不读取宿主机上述 hosts 文件；需要管理员在 agent 环境设置 `BERTH_BUILDKIT_GHCR_MIRRORS=https://<可信镜像服务>`，多个来源用逗号分隔。此配置授予 pull/resolve 语义，只应信任可为标签提供正确内容的服务；不会把不同 host 的仓库凭据转交镜像站。
- **mise 的公开 GitHub Release**：agent 可配置 `BERTH_GITHUB_RELEASE_MIRROR`；只影响固定公开资产，不代理 Git 克隆、私有仓库或 Berth 的 R2 更新。

这些环境项属于 **agent 进程**，不是项目构建变量。用 systemd drop-in 保存，daemon-reload 后在无活跃构建时重启 agent，再验证实际构建。失效时移除自己增加的配置、重载并回退官方源，保留原有其他设置。

## 14. 实现依据与延伸阅读

- 控制节点安装参数与行为：[scripts/install.sh](../scripts/install.sh)。
- 新节点安装器：[install.sh.tmpl](../internal/panel/install/install.sh.tmpl)。
- 卸载：[UNINSTALL](UNINSTALL.zh-CN.md) 与 [scripts/uninstall.sh](../scripts/uninstall.sh)。
- 域名生成与已有域名行为：[domains.go](../internal/panel/api/domains.go)。
- Headscale、registry 参数：[multinode.go](../cmd/berth-panel/multinode.go)；SNI 与 HTTP 后端：[eastwest.go](../cmd/berth-panel/eastwest.go)。
- 平台 / 组织证书与共享：[PROJECT-HTTPS](PROJECT-HTTPS.md)；接口与权限：[API](API.md)。
- CLI 的实际命令：[CLI README](../cli/README.md) 与 `berth help <group>`。
- DNS 通配符与代理行为：[Cloudflare wildcard DNS](https://developers.cloudflare.com/dns/manage-dns-records/reference/wildcard-dns-records/)、[Proxy status](https://developers.cloudflare.com/dns/proxy-status/)。

本文已按源码核对命令与配置入口；部署验收仍须在目标 Linux、实际 DNS zone、ACME、GitHub 和网络上执行，不把文档示例或本地 mock 当成已经部署成功。

## 应用部署元数据

环境类型、部署 ID、Git SHA、PR 编号和公网/生产 URL 无需手动配置，见[部署平台变量](DEPLOYMENT-VARIABLES.zh-CN.md)。此功能先升级 agent 再升级 panel，已有容器需重新部署才会获得新变量。


可选地域路由：先配置节点地域，再等待入口数据就绪，最后为服务开启。步骤见[地域路由部署说明](GEO-ROUTING.zh-CN.md)。DNS/CDN 入口仍由部署者配置。
