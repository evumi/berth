---
nav: Podman 引擎与节点存储
summary: 工作与入口节点可选 rootful Podman 6.0+、agent 参数、gVisor runsc 注册、与 Docker 的差异及系统存储清理
---
# Podman 引擎与节点存储

Docker Engine 仍是 Berth 的默认容器引擎（且控制节点仍必须使用 Docker）。工作节点和入口节点可以按需选用 **rootful Podman 6.0+**（通过 Podman 的 Docker 兼容 API，`internal/agent/engine`）。节点之间通过私网、发布端口和镜像仓库通信，因此 Docker 与 Podman 节点可以在同一集群中混部。

## 前置条件 {#prerequisites}

节点安装脚本与 `berth-agent` 启动时都会做严格前置检查，不满足要求会直接报错中止，不会静默回退到 Docker：

- **Podman 6.0 或更高版本**，需在运行安装脚本前通过发行版软件包安装好。**Podman 5 会被拒绝**：它不会像 Docker 和 Podman 6 那样，把 Berth 的网络与节点上其他容器网络隔开。
- **rootful 系统服务**（`podman.socket` 监听 `/run/podman/podman.sock`）。**明确拒绝 rootless Podman**：Berth 的东西向隔离规则、网桥网关监听和端口发布都依赖宿主机网络命名空间中的网桥。
- **cgroup v2**（统一 cgroup 层级，内存、CPU 与 PID 限制依赖它）。
- **`iptables` 命令**（即使 netavark 使用 nftables 驱动，安装 `iptables-nft` 即可满足）。
- **`nft` 命令与 `nft_fib_inet`**：`nft` 命令，以及支持 `inet` 族 nftables `fib` 表达式（`nft_fib_inet`）的内核（netavark 发布容器端口需要这两者；发行版自带内核都支持，部分精简或自定义内核不支持）。
- 常规节点前提（systemd、私网或 mesh 模式下的 Tailscale）。Podman 节点无需安装 Docker。

## 安装 Podman 节点 {#install}

取用面板**节点 → 添加节点**生成的加入命令，加上 `--engine podman`（或设置环境变量 `BERTH_ENGINE=podman`）：

```bash
curl -fsSLo /tmp/berth-node-install.sh https://berth.example.com/install.sh
sudo sh /tmp/berth-node-install.sh \
  --panel berth.example.com:7001 \
  --token '<one-time-join-token>' \
  --ca-sha256 '<panel-ca-sha256>' \
  --hostname node03 \
  --public-ip 203.0.113.30 \
  --engine podman
```

安装脚本会校验 Podman 6.0+、rootful 模式、cgroup v2、`iptables` 与 `nft`/`nft_fib_inet`，启用 `podman.socket` 与 `podman-restart.service`（确保主机重启后带重启策略的容器自动拉起），将面板私有镜像仓库 CA 信任写入 `/etc/containers/certs.d`，默认安装并注册 gVisor（`runsc`，除非传 `--no-gvisor`），并让 `berth-agent.service` 带 `--container-engine podman` 启动。

安装后验证：

```bash
systemctl is-active podman.socket berth-agent berth-dataplane
systemctl is-enabled podman-restart.service
sudo journalctl -u berth-agent --since '10 minutes ago' --no-pager
```

## Agent 参数与环境变量 {#flags}

| 参数 | 环境变量 | 默认值 | 说明 |
|---|---|---|---|
| `--container-engine` | `BERTH_CONTAINER_ENGINE` | `docker` | `docker` 或 `podman`（rootful）。若套接字背后是另一个引擎，agent 拒绝启动（`ErrMismatch`）。 |
| `--engine-socket` | `BERTH_ENGINE_SOCKET` | Docker：`DOCKER_HOST` / `/var/run/docker.sock`；Podman：`CONTAINER_HOST` / `unix:///run/podman/podman.sock` | 支持 `unix:///path`、绝对路径或 `tcp://host:port`。 |
| `--docker-certs-dir` | — | Docker：`/etc/docker/certs.d`；Podman：`/etc/containers/certs.d` | 信任面板镜像仓库 CA 的目录（`trust-registry` 使用 `--certs-dir`）。 |
| `--containers-conf-dir` | — | `/etc/containers/containers.conf.d` | `berth-agent setup-runtime` 在 Podman 下写入或移除 drop-in 的目录。 |

## Podman 下的 gVisor（`runsc`） {#gvisor}

**rootless Podman 不能替代 gVisor。** 无论底层引擎是 Docker 还是 Podman，只要节点具备 gVisor，用户容器都会使用 `runsc` 运行，且始终禁止挂载引擎 API 套接字、宿主机路径和特权模式。

- Berth 不修改用户的 `containers.conf`，而是通过 `berth-agent setup-runtime --container-engine podman --name runsc --path /usr/local/bin/runsc` 写入独立 drop-in：`/etc/containers/containers.conf.d/50-berth-runtime-runsc.conf`。
- 使其生效只需重启 `podman.service`（仅 API 服务），运行中的容器由 `conmon` 托管不受影响。
- 由于 Podman 6.2 的 Docker 兼容创建接口会忽略 `HostConfig.Runtime`（6.2 之后已在上游修复），安装脚本还会启动 `berth-podman-runsc.service`：第二个以 `runsc` 为默认运行时的 rootful Podman API 服务，监听 `unix:///run/berth/podman-runsc.sock`（可通过 `/etc/berth/agent.env` 的 `BERTH_RUNSC_SOCKET` 覆盖）。agent 通过该套接字创建 gVisor 容器（SELinux 下附加 `label=disable`）并通过主套接字管理它们，仅在 drop-in 存在且该服务实际返回 `runsc` 时才上报 gVisor 就绪。
- `--gvisor-only` 会自动从 `berth-agent.service` 识别已有 Podman 节点。

## 与 Docker 节点的差异 {#differences}

| 维度 | Docker | rootful Podman |
|---|---|---|
| API 套接字 | `/var/run/docker.sock` | `unix:///run/podman/podman.sock`（`podman.socket`）；gVisor 容器经 `berth-podman-runsc.service`（`unix:///run/berth/podman-runsc.sock`）创建 |
| 转发流量防火墙挂点 | `filter` / `DOCKER-USER` | `mangle` / `FORWARD`（早于 netavark 的 iptables 与 nftables 规则执行） |
| 默认网桥 | `bridge`（`docker0`） | `podman`（`podman0`） |
| 仓库 CA 信任目录 | `/etc/docker/certs.d` | `/etc/containers/certs.d` |
| 容器日志驱动 | `json-file`（`max-size` × `max-file`） | `k8s-file`（总预算写入 `max-size`，原地截断留存） |
| 网桥 DNS | `127.0.0.11` 内嵌 DNS | 各网桥网关上的 `aardvark-dns`，把未知与服务名转发到 `berth-vip`（`--vip-range`）上的 agent dataplane DNS |
| BuildKit（`buildkitd`） | 普通容器（`buildctl dial-stdio`） | 相同容器，附加 `SecurityOpt: ["unmask=ALL"]`（SELinux enforcing 主机以 `container_engine_t` 运行） |
| 东西向转发器 | 默认启用 agent dataplane 转发器 | 与 Docker 节点一样运行 agent forwarder（不可用时回退 HAProxy 环境代理并上报 `db_forwarder_off_reason`） |

## 限制与引擎切换 {#limitations}

- **控制节点仍需要 Docker**：面板私有镜像仓库与 Headscale 容器运行在 Docker 上，`scripts/install.sh` 不提供 `--engine podman`。
- **不支持原地切换引擎**：安装脚本会拒绝在已安装节点上切换 Docker 与 Podman。如需更换，请在面板中排空并移除节点，运行 `scripts/uninstall.sh`（会自动从 `berth-agent.service` 识别引擎，也可显式传 `--engine podman`），再使用目标 `--engine` 重新安装。
- **拒绝不支持的环境**：低于 6.0 的 Podman、rootless Podman 和 cgroup v1 主机都会被拒绝。

## 节点存储分布与安全清理 {#storage}

平台管理员可在**系统设置 → 存储**或通过 CLI 查看各节点磁盘占用（镜像、构建缓存、日志、服务卷与孤立卷）并执行安全清理：

```bash
# 查看各节点存储占用（--fresh 1 触发实时测量，最多等待 15 秒）
berth platform storage --fresh 1

# 先演练预览，再释放未用镜像、构建缓存、日志或临时目录
berth platform storage-cleanup-preview
berth platform storage-cleanup
```

常规清理永远不会删除孤立服务卷；请先用 [platform storage-volume-preview](/docs/commands/platform-storage-volume-preview) 核验后再用 [platform storage-volume-delete](/docs/commands/platform-storage-volume-delete) 显式删除。详见 [platform storage](/docs/commands/platform-storage) 和 [platform storage-cleanup](/docs/commands/platform-storage-cleanup)。
