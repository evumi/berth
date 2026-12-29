---
nav: Podman 和磁盘清理
summary: 服务器用 Podman 代替 Docker：该不该用，怎么安装和检查，怎么在两者之间切换；以及磁盘快满时怎么安全清理
---
# Podman 和磁盘清理

这一页讲两件事：

- [用 Podman 代替 Docker 运行程序](#choose)
- [服务器磁盘快满了，怎么安全清理](#storage)。用 Docker 的服务器也适用

## 该用 Docker 还是 Podman {#choose}

Podman 和 Docker 一样，都是运行容器的软件。**没有特别的理由，就用 Docker**，它是默认选项，不用看这一页。

适合选 Podman 的情况：

- 你的系统（比如 Fedora）自带 Podman，不想再装一个 Docker
- 公司规定不能用 Docker

在 Berth 里用起来没有区别：同样的控制台，同样的部署方式，你的镜像也不用改。一部分服务器用 Docker，另一部分用 Podman，可以放在一起。

**控制服务器必须用 Docker**，也就是运行面板的那台。只有后来添加的服务器可以选 Podman。

## 先检查服务器 {#prerequisites}

| 需要 | 怎么检查 |
|---|---|
| Podman 6.0 或更新 | `podman --version` |
| `iptables` 和 `nft` 两个命令 | `command -v iptables nft` |
| cgroup v2 | `stat -fc %T /sys/fs/cgroup` 显示 `cgroup2fs` |
| systemd，并能用 root 运行 | `systemctl --version` |

Podman 要先自己用系统的软件包装好，Berth 不会替你装。

很多系统自带的还是 Podman 5，**不能用**，因为它没法把 Berth 的网络和机器上其他容器的网络隔开。也不能用普通用户启动的 Podman（rootless），Berth 需要系统级的服务。

不满足也没关系，安装脚本会先检查，缺什么就说什么，然后停下，不会装到一半，也不会偷偷改用 Docker。

## 安装 {#install}

1. 在控制台打开**节点 → 添加节点**，点**生成命令**。
2. 在复制的命令**末尾加上 `--engine podman`**，用 root 在新服务器上运行。大致是这样：

```bash
curl -fsSL https://berth.example.com/install.sh | sudo sh -s -- \
  --panel berth.example.com:7001 \
  --token '<一次性令牌>' \
  --ca-sha256 '<指纹>' \
  --engine podman
```

装好后等一两分钟，这台服务器会出现在**节点**页面，名字旁边写着 Podman 和版本号。

安装脚本会顺便做好这些事：打开 Podman 的系统服务，让容器在重启机器后自动恢复，安装 gVisor 隔离。

**检查有没有装好**：

```bash
systemctl is-active podman.socket berth-agent berth-dataplane
```

三行都是 `active` 就对了。不对的话看日志：

```bash
sudo journalctl -u berth-agent --since '10 minutes ago' --no-pager
```

## 装不上怎么办 {#troubleshooting}

| 提示 | 怎么办 |
|---|---|
| `Podman is not installed` | 先用系统的软件包管理器安装 Podman 6.0 或更新版本 |
| `is too old; Berth needs 6.0 or newer` | 升级 Podman。系统仓库里没有新版本的话，换新一点的系统，或者用 Docker |
| `the iptables command is required` | 安装 `iptables-nft` |
| `the nft command is required` | 安装 `nftables` |
| `is served by rootless Podman` | 停掉普通用户的 Podman 服务，改用系统级的 `podman.socket` |
| `Berth needs cgroup v2` | 换用默认启用 cgroup v2 的系统，或者修改启动参数后重启 |
| `lacks the nftables fib expression` | 内核被精简过，换成发行版自带的内核，或者用 Docker |
| `a node cannot switch engines in place` | 这台已经装过另一种，见下一节 |

## 在 Docker 和 Podman 之间切换 {#limitations}

装好的服务器不能直接切换，要移走再重装。**下面的卸载会影响这台服务器上的数据，先做备份。**

1. 在**节点**页面选择**排空**，把服务移到其他服务器。带数据盘的服务不会自动移走，要先单独处理。
2. 确认这台服务器上没有你需要的东西了，在**节点**页面把它下线并删除，再按[卸载文档](https://github.com/evumi/berth/blob/main/docs/UNINSTALL.zh-CN.md)卸载。
3. 重新添加节点，按需要加或不加 `--engine podman`。

## gVisor 隔离 {#gvisor}

gVisor 在程序和服务器内核之间加了一层隔离，程序就算被攻破，也很难影响整台机器。不管用 Docker 还是 Podman，安装脚本都会默认装上它。

节点页面显示“gVisor 隔离”就是生效了。显示“标准隔离”，说明没装上，可以在这台服务器上单独补装：

```bash
curl -fsSL https://berth.example.com/install.sh | sudo sh -s -- --gvisor-only
```

它会自己认出这台用的是 Podman，正在运行的容器不会停。

## 磁盘快满了怎么清理 {#storage}

服务器用久了，旧镜像、构建缓存和日志会慢慢占满磁盘。平台管理员可以在控制台清理：

1. 打开**系统设置 → 存储**，看每台服务器被什么占满了。
2. 选要清理的种类，先看**会释放多少空间**。
3. 确认后清理。

| 种类 | 清掉之后会怎样 |
|---|---|
| 没在用的镜像 | 正在运行的程序不受影响。回滚到很旧的版本时可能要重新下载 |
| 构建缓存 | 下一次构建会慢一些 |
| 已经轮换的旧日志 | 这些旧日志就看不到了 |
| 临时目录 | 没有影响 |

**你的数据不会被清掉。** 服务的数据盘不在清理范围里。

也可以用命令行。先预览，再清理：

```bash
berth platform storage
berth platform storage-cleanup-preview --images --build-cache
berth platform storage-cleanup --images --build-cache
```

只想清理一台服务器，加上 `--node <节点 ID>`。这些命令需要管理员权限，登录时加上 `--scopes platform:admin`。

### 删除没人用的数据盘

服务删掉以后，它的数据盘可能还留在服务器上，叫“孤立卷”。普通清理不会碰它，因为里面也许还有你要的数据。

确定不要了，先检查它确实没人用，再删除：

```bash
berth platform storage-volume-preview --node <节点 ID> --volume <卷名>
berth platform storage-volume-delete --node <节点 ID> --volume <卷名> --confirm <卷名>
```

**删除后无法恢复。** `--confirm` 要把卷名完整再写一遍，防止删错。

## 参考：手动调整的参数 {#flags}

一般用不到，安装脚本已经设好了。

| 参数 | 环境变量 | 作用 |
|---|---|---|
| `--container-engine` | `BERTH_CONTAINER_ENGINE` | `docker`（默认）或 `podman`。和实际的引擎对不上时，agent 拒绝启动 |
| `--engine-socket` | `BERTH_ENGINE_SOCKET` | 引擎的地址。Podman 默认是 `unix:///run/podman/podman.sock` |
| `--docker-certs-dir` | | 信任镜像仓库证书的目录。Podman 默认是 `/etc/containers/certs.d` |
| `--containers-conf-dir` | | `berth-agent setup-runtime` 写 Podman 配置的目录，默认 `/etc/containers/containers.conf.d` |

## 参考：和 Docker 的内部差异 {#differences}

排查网络或日志问题时可能用得上。

| | Docker | Podman |
|---|---|---|
| 接口 | `/var/run/docker.sock` | `/run/podman/podman.sock` |
| 隔离规则写在 | `filter` 表的 `DOCKER-USER` | `mangle` 表的 `FORWARD` |
| 默认网桥 | `docker0` | `podman0` |
| 容器日志格式 | `json-file` | `k8s-file` |
| 容器里的 DNS | `127.0.0.11` | 每个网桥自己的 `aardvark-dns` |
| 仓库证书目录 | `/etc/docker/certs.d` | `/etc/containers/certs.d` |

gVisor 在 Podman 上还多一个服务，叫 `berth-podman-runsc.service`。Podman 6.2 的 Docker 兼容接口会忽略“用哪种运行时”的设置，所以 Berth 另外启动了一个默认使用 gVisor 的 Podman 接口，地址是 `/run/berth/podman-runsc.sock`。你自己的 `containers.conf` 不会被修改，Berth 只多写一个文件：`/etc/containers/containers.conf.d/50-berth-runtime-runsc.conf`。
