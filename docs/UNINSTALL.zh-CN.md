# 卸载 Berth

[English](UNINSTALL.md) | **简体中文**

本文把 Berth 从 Linux 服务器上移除：先卸载 worker 与 ingress 节点，最后卸载控制节点（面板所在机器）。下文列出的路径、unit、容器标签、iptables 链和网卡都取自安装器（[scripts/install.sh](../scripts/install.sh)、[install.sh.tmpl](../internal/panel/install/install.sh.tmpl)、[gvisor.sh](../internal/panel/install/gvisor.sh)）和 agent（`internal/agent`）的实现。安装时用过 `--data-dir` 的，按实际路径替换。

[scripts/uninstall.sh](../scripts/uninstall.sh) 完成第 4–9 节中每台机器上的步骤。**不加 `--yes` 时只演练（dry run）**，先不加 `--yes` 运行一次，读完它要执行的每个动作再决定。

## 1. 选择模式

| | `--keep-data`（默认） | `--purge` |
|---|---|---|
| systemd unit、二进制 | 删除 | 删除 |
| Berth 容器（应用、数据库、Traefik、registry、BuildKit）与 `bth-*` 网络 | 删除 | 删除 |
| `BERTH-*` iptables 链、`berth-vip` 网卡 | 删除 | 删除 |
| Docker 卷（应用、数据库、registry、BuildKit 状态） | **保留** | 删除 |
| Berth 构建的镜像（`berth.org` 标签） | 保留 | 删除（仍被容器使用的不删） |
| `/var/lib/berth`（面板数据库、主密钥、CA、节点身份）、`/etc/berth` | **保留** | 删除，但保留 `/etc/berth/recovery/` 目录与 `recovery-exports/` |
| gVisor 与 `/etc/docker/daemon.json` 中的 `runsc` | 保留 | 由 Berth 安装的才删除（`--keep-runtime` 可保留） |
| `/etc/docker/certs.d` 中的 registry CA | 保留 | 删除 |
| mesh 登录（`tailscale` 连接 Berth 的 Headscale） | 保留 | 仅当 tailscale 仍连接 agent 记录的登录服务器时 `tailscale logout`（`--keep-mesh` 跳过） |
| `berth-headscale` 容器、升级后保留的旧版本（`berth-headscale-prev`）及其目录和备份 | 保留 | 删除；仍在 mesh 中的其他节点会失去组网控制面 |
| `berth` 用户 | 保留 | 是安装器创建的系统用户时才删除 |

需要在同一台机器上重装时选择保留数据：用相同的 `--data-dir` 重新运行安装器，再重新部署各服务。卷名由组织、服务和环境 ID 推导，重新部署会挂回原来的卷。不想留下任何东西时选择 purge。

两种模式都不会卸载 Docker、Tailscale 客户端，不会删除 Berth 拉取而非构建的镜像（Traefik、`registry:2`、BuildKit、HAProxy、应用镜像），不会动 DNS 记录和 DNS / 对象存储服务商那里的任何东西，也都不会重启 Docker。

## 2. 先备份

purge 无法撤销。执行前：

- 控制面：按 [RECOVERY.md](RECOVERY.md) 创建并验证归档（`berth-panel backup`，恢复密钥放在面板数据目录之外）。归档包含数据库、`master.key`、CA 与 ACME 状态；**不包含**应用卷、托管数据库、项目 Valkey 数据、registry blob、Headscale 数据库和 `/etc/berth`。
- 托管数据库：在数据库页面做一次备份，或用数据库自带工具导出，并复制到服务器之外。
- 应用卷：在卷所在的节点上（`docker volume ls`）逐个复制需要的 `berth-...` 卷，例如 `docker run --rm -v <卷名>:/data:ro -v "$PWD":/out busybox tar -C /data -czf /out/<卷名>.tgz .`。
- 想保留设置时，复制 `/etc/berth/panel.env`、`/etc/berth/install.env` 和 `/etc/berth/headscale/`。

脚本永远不会删除 `/etc/berth/recovery`（恢复密钥）和 `/var/lib/berth/recovery-exports`（本机归档）。复制到主机之外后再手工删除。

## 3. 在面板中移除节点

在动机器之前、面板仍在运行时，对每个 worker / ingress 节点执行。节点是平台级资源，需要平台管理员权限。在 **节点** 页面使用该节点的操作菜单，或使用 CLI：

1. **排空**（`berth node drain --node <节点 ID>`，`POST /nodes/{node}/drain`）：先 cordon，不再调度新服务到该节点，并把无状态服务迁到其他节点。节点上有卷的服务、在该节点占用数据库外部端口的服务会留下，并列为 blocked。
2. 仍有 blocked 服务时 **下线节点**（`berth node offline --node <节点 ID> --confirm <精确节点名>`，`POST /nodes/{node}/offline`）：它还会迁移受支持的有状态卷并生成迁移报告。等报告中没有失败项。最后一个 worker、最后一个在线且在役的 ingress 不能下线。
3. **删除**（`berth node remove --node <节点 ID>`，`DELETE /nodes/{node}`）：节点仍连接时，面板停止它上面的容器，把它上面的实例标为已停止（移出路由），释放外部端口与固定，清空其清理队列，**吊销节点证书**，**从 Headscale 中删除该节点**，并为在其上运行过的每个服务排队重新部署。机器上的数据卷不会被动；有卷的服务会在别处用新的空卷启动（并给出警告）。所以第 2 步要先做。

ingress 节点还在 DNS 中：删除前先把它的 IP 从通配符记录和面板 A 记录中去掉（第 8 节），避免访客被导向即将下线的机器。

除此之外，面板不会清理机器上的任何东西；其余内容见第 4–9 节。

## 4. 卸载 worker / ingress 节点

从仓库检出中复制脚本到节点，或按正在运行的版本下载（`https://raw.githubusercontent.com/evumi/berth/vX.Y.Z/scripts/uninstall.sh`），先阅读脚本，再执行：

```sh
sudo bash uninstall.sh              # 演练：列出 --keep-data 的全部动作
sudo bash uninstall.sh --purge      # 演练完整清除
sudo bash uninstall.sh --purge --yes
```

脚本从 `berth-dataplane.service`、`agent.env` 或 `berth-agent.service` 读取 agent 数据目录（可用 `--agent-data-dir` 覆盖）。以非 root 身份或在非 Linux 主机上加 `--yes` 时直接拒绝；机器上没有下文任何资源时，输出 “No Berth installation was found” 并退出。

## 5. 最后卸载控制节点

其他节点都按第 3 节移除之后，才卸载面板所在机器：仍处于已加入状态的节点会失去面板并不断重试。控制节点上同一个脚本也会处理面板及其本机 agent：

```sh
sudo bash uninstall.sh --purge          # 演练
sudo bash uninstall.sh --purge --yes
```

脚本从 `/etc/berth/install.env` 读取数据目录（`DATA_DIR`，默认 `/var/lib/berth`），从 `/etc/berth/panel.env` 读取面板的 `--data-dir`。面板是迁移过来的（RECOVERY.md「4a」）时，可能还有 `<面板数据目录>-standby`，purge 会一并删除。

控制节点安装器的 `sudo sh install.sh --uninstall [--purge --yes]` 仍然可用：它删除 unit、Traefik、二进制，`--purge` 时还删除带标签的容器、网络和卷以及数据与配置。但它不清理 iptables 链、`berth-vip`、无标签的服务卷、`certs.d` 中的 registry CA 和 mesh 登录，而且没有演练模式。优先使用 `uninstall.sh`。

## 6. 脚本逐步删除的内容

手工操作时按同样顺序：先停 agent，再删除它管理的东西，否则 agent 会把它们重新建出来。

### 6.1 systemd unit

| Unit | 写入者 | 文件 |
|---|---|---|
| `berth-agent.service` | 两个安装器 | `/etc/systemd/system/berth-agent.service` |
| `berth-dataplane.service` | 两个安装器，或 agent 自己 | `/etc/systemd/system/berth-dataplane.service` |
| `berth-panel.service` | 控制节点安装器，或 `berth-panel move-in` | `/etc/systemd/system/berth-panel.service` |
| `berth-panel-move-in.service` | agent 在面板迁移期间用 `systemd-run` 启动的临时 unit | 无 |
| `docker.service`（附加配置） | agent，仅 mesh 节点 | `/etc/systemd/system/docker.service.d/60-berth-mesh.conf` |

在 mesh 节点上，agent 还会写入 `/etc/sysctl.d/60-berth-mesh.conf`（`net.ipv4.ip_nonlocal_bind = 1`）。脚本会删除这两个文件；当前内核中的设置保留到下次重启。

```sh
sudo systemctl stop berth-panel-move-in     # 临时 unit：只能 stop，不能 disable
sudo systemctl disable --now berth-agent
sudo systemctl disable --now berth-dataplane
sudo systemctl disable --now berth-panel    # 仅控制节点
sudo rm -f /etc/systemd/system/berth-{agent,dataplane,panel}.service
sudo rm -rf /etc/systemd/system/berth-{agent,dataplane,panel}.service.d   # 你加过的 drop-in
sudo systemctl daemon-reload
```

`berth-agent.service` 带 `Wants=berth-dataplane.service`：两个 unit 文件都要删，否则被禁用的 dataplane 会在开机时再次启动。

### 6.2 按标签删除容器、网络、卷和镜像

Berth 给它创建的一切打标签；按标签选择，不要按镜像选择：

| 标签 | 位于 |
|---|---|
| `berth.managed=1` | 应用、任务、数据库、env proxy 容器；应用网络 |
| `berth.buildkit` | 每个组织的 `berth-buildkit-*` 守护进程及其网络和状态卷 |
| `berth.system` | `traefik`（`berth-traefik`）、`registry`（`berth-registry` 与卷 `berth-registry-data`）、`volume-helper` 容器与镜像 |
| `berth.volume-transfer` | 卷迁移创建的卷 |
| `berth.org` | 构建器产出的镜像 |

应用网络名为 `berth-<id>`，对应 Linux 网桥 `bth-<11 位十六进制>`。服务卷**没有标签**，名字是 `berth-<组织 ID>-<服务 ID>-<环境 ID>-<名称>`，例如 `berth-org_abc...-svc_def...-env_ghi...-data`。

```sh
for f in label=berth.managed=1 label=berth.buildkit label=berth.system; do
  docker ps -aq --filter "$f"; done | sort -u      # 核对后：docker rm -f <id>...
docker network ls --filter label=berth.managed=1   # 其他标签分别列出
docker volume ls --filter label=berth.managed=1    # 其他标签分别列出；服务卷：
docker volume ls -q | grep -E '^berth-[a-z]+_[a-z0-9]{1,64}-[a-z]+_[a-z0-9]{1,64}(_[a-z0-9]{1,64})?-[a-z]+_[a-z0-9]{1,64}(_[a-z0-9]{1,64})?-.+$'
docker image ls --filter label=berth.org
```

同一条 Docker 命令里的多个 `--filter label=` 必须同时满足，所以每个标签单独执行一次。先删容器，再删网络，最后（purge）删卷和镜像。

Headscale 容器（DEPLOYMENT.zh-CN.md 8.3）和升级时为回滚保留的旧版本 `berth-headscale-prev` 只在 `--purge` 时删除。识别依据是标签 `berth.headscale`（由 Berth 托管）或 `berth.panel-move`（由面板迁移创建），或者使用上述名字且镜像为官方 Headscale。容器用了其他名字时，脚本从 `/etc/berth/panel.env` 的 `BERTH_HEADSCALE_CONTAINER` 或 `--headscale-container` 读取；名字不同又没有标签的容器，还必须挂载 `/var/lib/berth/headscale` 或 `/etc/berth/headscale`，以免误删你自己的 Headscale。只要其中有容器被保留、删除失败，或者容器引擎没有应答，Headscale 的目录也会保留，并给出提示。

拉取的镜像会保留，不需要的自行删除，例如 `docker image rm traefik:v3.8.3 registry:2`；主机上没有其他需要镜像的东西时可用 `docker image prune -a`。purge 删除带多个 tag 的 Berth 镜像时，先逐个删 tag，再按 ID 删除。

安装器的 gVisor 检查会拉取 `busybox:1.37`，并创建随后删除的 `berth-gvisor-<tmp>` 网络。安装中断时该网络可能残留；它没有标签，脚本只列出不删除：`docker network ls | grep berth-gvisor-`，再 `docker network rm <名称>`。`busybox:1.37` 没有其他用途时也可删除。

### 6.3 iptables 链与跳转

agent 的东西向隔离（`internal/agent/eastwest`）拥有以下链，IPv4（`iptables`）与 IPv6（`ip6tables`）各一套：

| 表 | 链 | 跳转来源 |
|---|---|---|
| filter | `BERTH-ISOLATION` | `DOCKER-USER` |
| filter | `BERTH-ISOLATION-INPUT` | `INPUT` |
| filter | `BERTH-EXTERNAL` | `DOCKER-USER` |
| filter | `BERTH-EXTERNAL-INPUT` | `INPUT` |
| filter | `BERTH-ISO-FWD`、`BERTH-ISO-IN` | 上面两条隔离链 |
| nat（仅 IPv4） | `BERTH-VIP-DNAT` | `PREROUTING`（第一条规则） |

```sh
sudo iptables -S | grep BERTH; sudo iptables -t nat -S | grep BERTH; sudo ip6tables -S | grep BERTH
sudo iptables -D DOCKER-USER -j BERTH-ISOLATION        # 每个跳转，列出几次删几次
sudo iptables -D INPUT -j BERTH-ISOLATION-INPUT
sudo iptables -D DOCKER-USER -j BERTH-EXTERNAL
sudo iptables -D INPUT -j BERTH-EXTERNAL-INPUT
sudo iptables -t nat -D PREROUTING -j BERTH-VIP-DNAT
sudo iptables -F BERTH-ISOLATION; sudo iptables -X BERTH-ISOLATION   # 先清空全部，再删除全部
```

`ip6tables` 同样执行一遍（没有 nat 链）。链之间互相跳转，必须先清空所有链再删除。Berth 从不修改 `ufw`、`firewalld` 或云安全组；为它开放的端口（7000、7001、80/443、UDP 41641、UDP 3478、数据库外部端口）由你自行关闭。

### 6.4 `berth-vip` 网卡与 WAF cgroup

agent 把转发器的虚拟 IP（范围见 `--vip-range`）放在一块 dummy 网卡上：

```sh
ip -d link show berth-vip          # 显示 "dummy"
sudo ip link delete berth-vip
sudo rmdir /sys/fs/cgroup/berth-waf 2>/dev/null   # 运行过可选 WAF 时才有
```

### 6.5 gVisor 与 `daemon.json`（purge）

安装器通过 `berth-agent setup-runtime` 把 gVisor 注册为 Docker 运行时 `runsc`：合并进 `/etc/docker/daemon.json`，原文件保存为 `/etc/docker/daemon.json.bak`。只有 gVisor 由 Berth 安装时 purge 才删除该项：`/etc/berth/install.env` 记录了 `GVISOR_SOURCE=apt` 或 `binary`，或 `/usr/local/lib/gvisor/` 存在，或 `/usr/local/bin/runsc` 链接到该目录。你自己配置的 `runsc` 不会被动；无法查询 Docker 时整步跳过。删除趁 agent 二进制还在时进行，随后 reload Docker，再确认 `docker info` 不再列出 `runsc`：

```sh
sudo /usr/local/bin/berth-agent setup-runtime --remove --name runsc   # 加 --dry-run 预览
sudo systemctl reload docker      # SIGHUP：dockerd 卸下该运行时，容器继续运行
```

仍有非 Berth 容器使用 `runsc` 时，脚本跳过这一步。agent 二进制已不存在时，手工删除 `daemon.json` 中 `"runtimes"` 下的 `"runsc"` 对象（保留文件其余内容），再 reload。

**不要为此重启 Docker。** 除非 `daemon.json` 设置了 `"live-restore": true`（用 `docker info --format '{{.LiveRestoreEnabled}}'` 检查），`systemctl restart docker` 会停止主机上的所有容器。更换运行时 reload 就够了，没有必要冒这个险。

gVisor 本身按 `gvisor.sh` 的安装方式处理：

- 二进制安装：`/usr/local/lib/gvisor/`，以及符号链接 `/usr/local/bin/runsc` 和 `/usr/local/bin/containerd-shim-runsc-v1`。purge 会删除。
- apt 安装：软件包 `runsc`、`/etc/apt/sources.list.d/gvisor.list`、`/usr/share/keyrings/gvisor-archive-keyring.gpg`。只有控制节点的 `/etc/berth/install.env` 记录了 `GVISOR_SOURCE=apt` 时 purge 才删除；其他节点无法判断软件源是否由 Berth 添加，没有其他用途时自行 `sudo apt-get remove runsc`。

### 6.6 mesh：Tailscale 与 Headscale

agent 把机器登录到面板的 Headscale（`tailscale up --login-server=...`），并把该服务器记录在 `<agent 数据目录>/mesh.json` 的 `login_server` 中。只有该文件存在、且 tailscale 的控制服务器（`tailscale debug prefs` 中的 `ControlURL`）与之相同（忽略末尾斜杠）时，purge 才执行 `tailscale logout`；接入你自己 tailnet 的机器不会被动。Tailscale 客户端是你安装的，脚本不卸载；不再需要时用包管理器删除。在面板中删除节点（第 3 节）时已经把它从 Headscale 中移除。

控制节点上的 Headscale 是你运行的容器（DEPLOYMENT.zh-CN.md 8.3）：`berth-headscale`、`/etc/berth/headscale/`（配置与 TLS 副本）、`/var/lib/berth/headscale/`（数据库与密钥）以及 `/etc/berth/headscale-api-key`。升级还会产生 `/var/lib/berth/headscale-backups/`（副本，含 mesh 私钥）和 `/var/lib/berth/headscale-ops/`（操作状态）。purge 先停止正在运行的操作（`berth-headscale-op.service`），再删除以上全部内容。仍在 mesh 中的其他节点会永久失去组网控制面，所以请先移除节点（第 3 节）；脚本在开始前会给出警告，演练时也一样。以下需要手工清理：

- 你在 `/etc/hosts` 中加的 `127.0.0.1 mesh.example.com`（面板迁移加的那行由 `--purge` 删除）；
- Certbot 证书及其续期：`sudo certbot delete --cert-name berth-mesh`，以及 `/etc/berth/mesh-cloudflare.ini`（purge 随 `/etc/berth` 删除）。

使用的是已有 Headscale 时，在那里删除 Berth 的用户和节点：`headscale nodes list`、`headscale nodes delete -i <id>`。

### 6.7 registry CA（purge）

从面板 registry 拉镜像的节点在 `/etc/docker/certs.d/<registry host:port>/ca.crt` 中信任面板 CA。purge 删除主题为 `CN = Berth panel CA` 的每个 `ca.crt`，目录为空时一并删除：

```sh
for f in /etc/docker/certs.d/*/ca.crt; do openssl x509 -noout -subject -in "$f"; done
```

### 6.8 二进制

| 路径 | 说明 |
|---|---|
| `/usr/local/bin/berth-agent`、`berth-agent.prev` | agent；`.prev` 由自更新和安装器保留 |
| `/usr/local/bin/.berth-agent.new-*`、`berth-agent.berth-new` | 中断的更新 |
| `/usr/local/bin/berth-builder`、`berth-builder.prev` | 按需构建助手；`.prev` 由自更新和安装器保留 |
| `/usr/local/bin/.berth-builder.new-*`、`berth-builder.berth-new` | 中断的构建助手更新 |
| `/opt/berth/berth-panel`、`berth-panel.prev`、`.berth-panel.new-*` | 面板（控制节点） |
| `/usr/local/bin/berth-panel` | 指向 `/opt/berth/berth-panel` 的符号链接 |

可选 WAF 与 MoeJS 插件的二进制在 agent 数据目录中（`waf-runtime/`、`moe-runtime/`），随数据目录删除。

### 6.9 数据与配置（purge）

| 路径 | 内容 | 必需标记 |
|---|---|---|
| `/var/lib/berth/panel` | `berth.db`、`master.key`、`ca/`、`acme/`、`gate/`、`registry/`、`agent-binaries/`、`updates/`、`backups/` | `berth.db` 与 `master.key` |
| `/var/lib/berth/agent` | `node.json`（身份与固定的 CA）、`mesh.json`、`traefik/dynamic/`、插件运行目录、日志 journal | `node.json` |
| `/var/lib/berth/headscale` | Headscale 数据库与密钥 | `db.sqlite` 与 `noise_private.key` |
| `/var/lib/berth/headscale-backups`、`/var/lib/berth/headscale-ops` | Headscale 升级时的副本（含私钥）与操作状态 | 无 |
| `/etc/berth` | `install.env`、`panel.env`、`agent.env`、`headscale/`、`headscale-api-key` | 无：除 `recovery/` 目录外逐项删除 |

数据目录中所有标记都存在时脚本才删除，`--data-dir` 或 `--agent-data-dir` 写错时不会误删。目录中有 `recovery-exports/`、位于 `/etc/berth`、`/opt/berth`、`/root` 或 `/home` 之下，或者与另一个数据目录相同或包含它（例如面板 `--data-dir` 就是 `/var/lib/berth` 本身）时，也拒绝删除。数据目录是符号链接时只删除链接，并提示目标目录被保留。`--keep-data` 不删除其中任何一项。

purge 还会删除 `berth` 用户，但仅当 `getent passwd berth` 显示的是安装器创建的系统用户：主目录为面板数据目录，shell 为 `nologin` 或 `false`。事先已存在的账号会保留并给出警告。

## 7. CLI

`berth` CLI 通常运行在你自己的电脑上，而不是服务器上，脚本不处理它。面板还在运行时：

```sh
berth logout                 # 先在面板上吊销授权，再删除本地凭据
berth logout --local         # 面板已不存在时：只删除本地文件
```

然后删除二进制（`brew uninstall evumi/berth/cli`，或删除你放到 `PATH` 中的 `berth` 文件）和配置目录：操作系统用户配置目录下的 `berth/`，设置过 `$BERTH_CONFIG_DIR` / `--config-dir` 时为该目录：

| 系统 | 目录 |
|---|---|
| Linux | `${XDG_CONFIG_HOME:-~/.config}/berth` |
| macOS | `~/Library/Application Support/berth` |
| Windows | `%AppData%\berth` |

其中有 `config.json`（默认面板）和每个面板一个 `<面板 URL 的 sha256>.json` 凭据文件。删除面板前，也可以在面板账号设置中吊销已登录的 CLI 与 MCP 客户端。

## 8. DNS 记录与证书

脚本不会删除 DNS 服务商处的任何记录。配置了 DNS Provider 时，面板自己通过 API 写过以下记录：

- **ACME DNS-01 验证**：`_acme-challenge.<名称>` TXT 记录，每次签发后会删除；如有残留请手工删除。
- **数据库外部访问**：节点域名的 A 记录 `<label>.db.<基础域名>`（TTL 60）。
- **按部署位置解析的生成域名**（`--placement-dns`）：基础域名下生成域名的 A 记录，例如 `web-production.team1.preview.example.com`（TTL 60）。面板在 `generated_host_dns` 设置中记录它创建的名字，组织被取消选择时会删除；面板删除后，请在服务商处手工删除。

你自己创建的记录（DEPLOYMENT.zh-CN.md 1.1）在你删除之前一直存在：面板域名、`*.<组织>.<基础域名>` 通配符、`mesh.example.com`、`derp.example.com`、节点与 agent 连接域名、自定义业务域名。面板下线前先把自定义域名指向别处。同时在服务商处删除为 Berth 创建的 DNS API Token。

证书：面板的 ACME 账号、平台与项目证书都在面板数据目录（`acme/`）中，随之删除。Let's Encrypt 证书会自然过期，除非私钥泄露，否则无需吊销。复制进容器的数据库 TLS 材料（`/etc/berth-tls`）随容器删除。面板 CA 与节点证书也在数据目录中；在面板中删除节点时已吊销其证书。

## 9. 确认没有残留

在每台服务器上：

```sh
systemctl list-units --all 'berth*'; ls /etc/systemd/system | grep berth
ls -d /opt/berth /etc/berth /var/lib/berth /usr/local/bin/berth-* 2>/dev/null
for l in berth.managed berth.buildkit berth.system berth.volume-transfer; do
  docker ps -a --filter "label=$l"; docker network ls --filter "label=$l"; docker volume ls --filter "label=$l"; done
docker volume ls -q | grep '^berth-'
docker image ls --filter label=berth.org
ip link | grep -e berth-vip -e 'bth-'
sudo iptables-save | grep BERTH; sudo ip6tables-save | grep BERTH
grep -n runsc /etc/docker/daemon.json
ls /etc/docker/certs.d 2>/dev/null
tailscale status 2>/dev/null | head -n 3
getent passwd berth
sudo bash uninstall.sh --purge    # 演练：应输出 "No Berth installation was found" 或 "Nothing left to remove"
```

使用 `--keep-data` 时，数据目录、卷和标为“保留”的项目仍在是预期结果。在 DNS 服务商处查询第 8 节列出的名字（`dig +short <名称>`），删除仍指向旧服务器的记录。
