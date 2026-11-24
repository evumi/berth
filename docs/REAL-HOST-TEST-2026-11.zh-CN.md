# Berth 多节点实机测试报告（v0.1.38 → v0.2.0）

[English](REAL-HOST-TEST-2026-11.md) | **简体中文**

测试日期：2026-11-23。环境：Vultr 东京（nrt），1–6 台 vc2-2c-4gb，Docker 与 Podman 混合。所有修复与新功能已随 [v0.2.0](https://github.com/evumi/berth/releases/tag/v0.2.0) 发布。

## 现状（v0.2.0）

- 第一轮在官方 v0.1.38 上发现的 7 个缺陷全部修复，包括后来补做的两项：Podman 节点现在通过第二个 runsc API 服务（`berth-podman-runsc.service`）真正运行在 gVisor 下；运维执行的 `podman stop` 会被尊重。
- 第二轮（面板迁移、节点下线、备份恢复、PITR、#112）发现的缺陷全部修复，每个都有回归测试。
- 仍存在的限制见[未完成事项与已知限制](#未完成事项与已知限制)。

下文各轮表格保留测试当时的状态（基线 / 候选版本），便于对照。

## 第一轮结论（v0.1.38）

Podman 与 Docker 混合集群的节点间互通没有问题：6 节点下服务名矩阵 25/25，双向 ingress、跨引擎副本、滚动更新和隔离全部通过。但官方 v0.1.38 存在 7 个实际缺陷，其中 6 个在候选版 v0.1.39-rc.7 上修复并在同一拓扑复测通过，第 7 个随后在 v0.2.0 修复。

- 最严重：任何节点（Docker 或 Podman）重启后，数据库都不会自动恢复，而面板仍显示 healthy（缺陷 4–6）。
- 安全：Podman 节点从未真正使用 gVisor，面板却显示已启用（缺陷 3）。
- SELinux 主机（Fedora/RHEL）：Podman 节点上 Dockerfile 构建必失败，安装器会误判 gVisor 不可用（缺陷 1、2）。
- Podman 上运维执行的 `podman stop` 会被 Berth 自动拉起（缺陷 7）。
- 控制节点仍必须是 Docker；“全 Podman”在当前版本的含义是全部 worker/ingress 用 Podman。

## 环境与基线

基线为官方 v0.1.38 包（commit f619b72，含 Podman PR #142），控制节点用 Docker，Podman worker 跑 Fedora 45 原生 Podman 6.2.0（与 CI 同版本）。

- 发布包：从 releases.evumi.dev/berth/v0.1.38/ 下载；SHA256SUMS 的 minisign 签名用仓库固定公钥验证通过（trusted comment「berth v0.1.38 SHA256SUMS」）；所下文件 SHA-256 全部匹配；install.sh 与仓库 v0.1.38 的 `scripts/install.sh` 字节一致。控制节点安装使用 `--require-signature`，安装器输出「release signature verified」。
- 区域 nrt（东京），全部为按小时计费的 Cloud Compute vc2-2c-4gb（2 vCPU / 4 GB / 80 GB，$0.027/h）；VPC 10.77.0.0/24 作为跨节点私网（[DEPLOYMENT §8.1](DEPLOYMENT.zh-CN.md) LAN 模式，`--backend-ip` + `--backend-cidr 10.77.0.0/24`）；Vultr 防火墙组只放行 22（仅操作机 IP）、80/443、ICMP，7000/7001 只在 VPC 内可达。
- 面板域名 `berth.203-0-113-10.sslip.io`（Let's Encrypt HTTP-01 签发后切换为 https），应用基础域 `203.0.113.11.sslip.io`（解析到 Podman ingress）。

| 角色 | 主机名 / 公网 / VPC | OS / 内核 | 引擎 | 沙箱 |
| --- | --- | --- | --- | --- |
| 控制节点（panel + 本地 agent，Traefik，非 worker） | berth-test-ctl / 203.0.113.10 / 10.77.0.3 | Ubuntu 24.04.5，6.8.0-149 | Docker 29.10.0 | runsc（apt） |
| Podman worker + ingress | berth-test-pod / 203.0.113.11 / 10.77.0.4 | Fedora 45 Server，7.3.3-300.fc45，SELinux enforcing，firewalld（nftables） | Podman 6.2.0，netavark 2.1.0，aardvark-dns 2.1.0，crun 1.31，conmon 2.2.1，container-selinux 2.251 | 基线：安装器误判 runsc 不可用 → crun（见缺陷 2） |

Podman 节点前置检查：cgroup v2（cgroup2fs，systemd cgroup manager），systemd 262，rootful（rootless=false），iptables-nft 1.8.13，nftables 1.1.6，nft\_fib 探测通过（模块 nft\_fib\_inet/ipv4/ipv6 已加载），podman.socket active 于 /run/podman/podman.sock，面板显示 container\_engine=podman、engine\_version=6.2.0。

## 阶段一：单 Podman worker

Podman 节点同时承担 ingress 和全部工作负载（控制节点 worker=false，服务 deployment\_regions=\[pod\]）。基线 v0.1.38 上运行、健康检查、隔离、重启恢复都正常；但 Dockerfile 构建在 SELinux 主机上必失败，gVisor 在 Podman 上从未真正生效。三个缺陷见「缺陷」一节，候选版 v0.1.39-rc.3 在同一拓扑复测。

工作负载：t1-main（img = traefik/whoami:v1.10.3；app = github.com/virgoone/rolling-whoami Dockerfile 构建，2 副本 rolling；vol = busybox httpd + 命名卷 /data；probe = busybox），t1-other（img、probe，作为另一个环境做隔离对照）。

| 检查项 | v0.1.38 基线 | 候选 rc.3 | 证据 |
| --- | --- | --- | --- |
| 安装并注册（--engine podman --ingress）、心跳 | 通过 | 通过 | 面板 container\_engine=podman、engine\_version=6.2.0、online |
| 外网 ingress | 通过 | 通过 | 操作机访问 img-production.demo-org.203.0.113.11.sslip.io：HTTP 301→HTTPS，Let's Encrypt 证书有效，返回 Name: t1-main/img@podman；另一环境主机名返回 t1-other |
| 预构建镜像拉取/启动/健康检查 | 通过 | 通过 | 5 个镜像服务 live，实例 healthy，podman ps 为 berth-\* 容器，只发布在 10.77.0.4 |
| Dockerfile 构建（BuildKit） | **失败** | 通过 | 基线：RUN 步骤 mount proc permission denied（缺陷 1）；rc：55 s 构建并 2 副本 healthy |
| 滚动更新 + 版本标记 | 阻塞（依赖构建） | 通过 | 切分支 main(v2)→codex/preview-blue(preview-blue-v3)，公网采样 108 次全部 200，先 v2 后混合后全 preview-blue-v3 |
| 日志 / exec / 资源统计 | 通过 | 通过 | berth logs 拿到 “Starting up on port 80”；berth service terminal（pty）在卷内写入 marker；metrics 每分钟有点 |
| 同环境服务名解析与连通 | 通过 | 通过 | probe 经 aardvark-dns（10.89.0.1）解析 img/vol/app，HTTP img、app:8080、vol:8080/marker.txt 均成功 |
| 跨环境隔离 | 通过 | 通过 | 另一环境：DNS NXDOMAIN；直连容器 IP、发布端口 10.77.0.4:\*、面板 10.77.0.3:7000、元数据 169.254.169.254、本机 traefik API 均超时；外网 DNS/HTTP 正常 |
| gVisor | **失败**（安装器误判；即使注册也不生效） | 如实报告不可用 | 缺陷 2、3；实际运行时 crun + SELinux container\_t MCS |
| 重启 Podman VM | 通过 | 通过 | 基线：节点约 20 s 上线，全部容器由面板恢复，marker 保留；rc：58 s 节点 online、74 s app ingress 恢复，17/17 检查通过 |

重启后单元状态：podman.socket、podman-restart.service、berth-agent、berth-dataplane 均 active/enabled。podman-restart.service 只启动 always/unless-stopped 容器；Berth 容器是 on-failure，由面板在 agent 重连后通过 RecoverContainer 拉起。启动时 agent 会报 “config listener … 10.89.x.1:7300 cannot assign requested address”，网桥创建后自动恢复监听，仅是噪音。

观察（非缺陷）：rc.3 重启中 app 的第二个副本没有被 Hello 恢复拉起，而是 2 分钟后由运行时健康恢复重启，期间另一副本继续服务；API 实例状态在摘流期间仍显示 healthy（后来见缺陷 5）。CLI 的 service terminal 在非 TTY stdin 下返回 status -1，需要 pty。

## 阶段二：Podman + Docker 混合集群

跨引擎的服务名、数据库、两条 ingress 路径、跨引擎副本和隔离都通过；单节点重启不影响另一节点的服务。发现的问题是重启后数据库不自动恢复（缺陷 4、5，两种引擎都有）和 `podman stop` 不被尊重（缺陷 7）。

新增 Docker worker：berth-test-dock（203.0.113.12 / 10.77.0.5，Ubuntu 24.04，Docker 29.10.0，gVisor runsc 生效，同时是 ingress）。跨节点网络为 VPC LAN 模式；放置用 node region（pod / dock）+ 服务 deployment\_regions 显式指定。

| 检查项 | 结果 | 实际放置与证据 |
| --- | --- | --- |
| Podman → Docker 服务名 | 通过 | pp（pod）解析 wd → 10.89.3.7（Podman 侧 HAProxy envproxy），TCP 80 通，HTTP 返回 node=berth-test-dock engine=docker |
| Docker → Podman 服务名 | 通过 | pd（dock，runsc）解析 wp → 198.19.113.27（agent forwarder VIP），HTTP 返回 node=berth-test-pod engine=podman |
| 应用与数据库分属不同引擎（两种放置） | 通过 | dbapp-pod → db-dock（Postgres 17.11）；dbapp-dock(runsc) → db-pod；均经 POSTGRES\_URL + pgbouncer 写入并读出 |
| Podman ingress → Docker 工作负载 | 通过 | 从控制节点 --resolve 203.0.113.11，严格 TLS，返回 node=berth-test-dock |
| Docker ingress → Podman 工作负载 | 通过 | --resolve 203.0.113.12，返回 node=berth-test-pod |
| 同一服务跨引擎副本 | 通过（Berth 不限制） | rep regions=\[pod,dock\] replicas=2 → 两引擎各 1；两个 ingress 各 30 次采样约 50/50 |
| 跨引擎滚动更新 | 通过 | rep v2→v3，两 ingress 共 606 次采样全 200 |
| 停一个副本 | 通过（路由）/ 见缺陷 7 | 约 650 次采样 0 错误，流量转到存活副本；docker stop 后保持停止（文档行为），podman stop 后被 Berth 拉起 |
| 跨环境隔离（混合拓扑） | 通过 | 两引擎上对另一环境的 DNS、直连 IP、两节点发布端口、对方 traefik API 全部阻断；同环境跨节点只能走服务名 |
| 重启 Podman worker，Docker 侧服务 | 通过 | 经 Docker ingress：wd 501/501 个 200；rep 自动切到 Docker 副本，0 错误；Podman 节点 62 s 重新上线 |
| 重启后双向连通与 ingress | 通过 | 17/17 本机检查 + 两向服务名重新验证 |
| 重启后数据库 | 基线**失败** / rc.6 通过 | 基线：Podman 与 Docker 上的 Postgres+pgbouncer 重启后一直 Exited(0)，面板仍显示 healthy；rc.6：Docker 节点重启后 41 s 可写，Podman 节点 85 s（均为 agent 重连后约 4 s） |
| Docker 回归 | 通过 | Dockerfile 构建 80 s、runsc、滚动更新 402 次全 200、logs、metrics、terminal（dmesg 显示 Starting gVisor）；Docker 容器 SecurityOpt 未变 |

判定依据：Podman 侧 agent forwarder 关闭，东西向走 HAProxy envproxy（文档契约）；实测两向 DNS/TCP/HTTP 均通。测试中发现操作机本地代理按 SNI 重解析会覆盖 `curl --resolve`，所有按 ingress 区分的采样都改为从控制节点发起并核对 remote\_ip。

## 阶段三：全 Podman worker 与 6 节点集群

6 节点（1 Docker 控制 + 4 Podman + 1 Docker）下节点间服务名 5×5 全通，全 Podman 副本、滚动更新、跨节点数据库和隔离均通过。重启 pod3 时发现数据库代理在重新部署过的数据库上不恢复（缺陷 6），rc.7 修复后复测通过。

控制节点只能是 Docker（`scripts/install.sh` 没有 `--engine`，面板 registry 和 Headscale 迁移直接调 Docker，[CONTAINER-ENGINE-PLAN](CONTAINER-ENGINE-PLAN.md) 阶段 6 未做），所以“全 Podman”指全部 worker/ingress 为 Podman，控制节点不跑工作负载。

新增节点（Fedora 45，Podman 6.2.0 / netavark 2.1.0 / aardvark-dns 2.1.0，SELinux enforcing）：pod2（203.0.113.13 / 10.77.0.6，第二个 Podman ingress）、pod3（203.0.113.14 / 10.77.0.7）、pod4（203.0.113.15 / 10.77.0.8）。

| 检查项 | 结果 | 证据 |
| --- | --- | --- |
| 节点间服务名矩阵（5 worker × 5 目标） | 通过 25/25 | 每个节点的 probe 按服务名访问每个节点的 whoami，返回的 Name 与目标节点一致；Podman 侧解析到本地 envproxy 10.89.x.x，Docker 侧解析到 forwarder VIP 198.18/19.x；pod3 重启后复测仍 25/25 |
| 全 Podman 副本（spread，4 副本分布在 4 个 Podman 节点） | 通过 | 每节点 1 副本；经 pod、pod2 两个 Podman ingress 各 30 次采样，四副本各 7–8 次 |
| 全 Podman 滚动更新 | 通过 | spread v1→v2，两 ingress 472 次采样全 200 |
| Podman→Podman 跨节点数据库 | 通过 | dbc（pod4）经 POSTGRES\_URL 写入 db3（pod3） |
| 跨环境隔离（全 Podman） | 通过 | pod2 上另一环境对 w-pod/w-pod4/spread/db3 的 DNS 均阻断，pod4 上发布端口阻断；同环境跨节点（pod2→pod4）正常 |
| 重启 pod3（数据库 + 1 个 spread 副本） | rc.6 **失败** / rc.7 通过 | spread 约 550 次采样仅 3 次超时（后端摘除前）；rc.6 下 pgbouncer 一直 Exited(0)；rc.7 下 agent 重连后 0.8 s 内全部容器恢复，数据库在重启后 98 s 可写 |

Fedora 45 节点重启到 agent 重连约 60–90 s，Ubuntu Docker 节点约 40 s。新节点安装时 gVisor 探测已通过（缺陷 2 修复生效），但后续的 runsc 烟测因 SELinux 标签失败并回退到 crun（缺陷 3，v0.2.0 通过 runsc API 服务解决）。

## 第一轮缺陷与修复

共 7 个 Berth 缺陷，全部在官方 v0.1.38 上复现。“候选复测”列为测试当时的结果，“v0.2.0”列为最终状态。

| # | 缺陷 | 影响范围 | v0.1.38 基线 | 候选复测 | v0.2.0 | 代码位置 |
| --- | --- | --- | --- | --- | --- | --- |
| 1 | SELinux enforcing 的 Podman 节点上 Dockerfile 构建必失败：buildkitd 以 container\_t 运行，嵌套 runc 不能 mount /proc（AVC: mount proc\_t、relabelto tmp\_t） | Fedora/RHEL 等默认 SELinux 的 Podman 节点 | 失败（RUN 步骤 permission denied） | 通过：buildkitd 为 container\_engine\_t，55 s 构建、滚动更新 108/108 个 200；Docker 构建不变 | 已修 | `internal/agent/build/buildkitd.go` spec() |
| 2 | gVisor 探测继承调用方 stdin；非交互 SSH 运行安装器时 SELinux 拒绝 runsc chown sshd 管道，误判“内核不支持” | SELinux 主机上的自动化安装（节点与控制节点安装器） | 失败（runsc do rc=128，\</dev/null 时 rc=0） | 通过：同样的非交互 SSH 探测通过 | 已修 | `internal/panel/install/gvisor.sh`、`scripts/install.sh` |
| 3 | Podman 节点从不真正使用 gVisor：Podman 6.2.0 的 Docker 兼容 create 忽略 HostConfig.Runtime，容器实际 crun，面板却显示 runsc 生效；另外 runsc 拒绝带 SELinux 标签的 spec | 所有装了 gVisor 的 Podman 节点（硬规则 6） | 失败（静默无沙箱） | 如实报告：Podman 节点 runsc=false 并告警；运行时与请求不符的容器被删除而不启动 | 已修：第二个 Podman API 服务以 runsc 为默认运行时，agent 经它创建关闭 SELinux 标签的 gVisor 容器 | `internal/agent/docker/runtime.go`、`job.go`；安装器 `berth-podman-runsc.service` |
| 4 | 节点重启后数据库永不恢复：单成员 Postgres 走 cluster 路径，容器恢复和运行时健康恢复都跳过“cluster 成员”；pgbouncer 代理还被当作卷持有者 | Docker 与 Podman 节点上所有单副本数据库 | 失败：两引擎上 Exited(0) 持续 20+ 分钟，面板显示 healthy，无事件 | 通过：Docker 节点 41 s、Podman 节点 85 s 可写（agent 重连后约 4 s） | 已修 | `internal/panel/deploy/recovery.go` recoverableRun |
| 5 | 同一服务多个实例同时退出时只恢复第一个，其余被 claimRecovery 丢弃，等运行时健康循环（约 2–3 分钟）；代理没有健康探测时则永不恢复 | 重启后的多副本服务与数据库 | 第二副本 2 min 17 s 后才恢复 | 通过：同一次 Hello 内全部恢复 | 已修 | `recovery.go`、`orchestrator.go`、`runtime_health.go` |
| 6 | 重新部署过的数据库，其保留的 pgbouncer 代理属于旧部署，恢复时被判“不是 live 部署”而跳过，数据库成员回来但客户端仍连不上 | 任何部署过两次以上的数据库 | 失败（pod3 重启后代理 Exited(0)，面板重启也不恢复） | 通过：重连后 0.8 s 内全部恢复 | 已修 | `recovery.go` |
| 7 | Podman 上运维执行 `podman stop` 会被 Berth 自动拉起：Podman 兼容事件流只有 die，没有 kill/stop；还会消耗恢复预算（3 次/30 分钟） | Podman 节点 | 复现 | 未修（当时需要设计决定） | 已修：die 时读取 StoppedByUser，按 Docker 的 stop 事件上报 | `internal/agent/docker/events.go` |

新增回归测试（每个都在去掉修复后失败）：TestBuildkitSELinuxTypeOnPodmanOnly、TestGVisorProbeDetachesStdin、TestCapabilitiesRunscPerEngine、TestCheckRuntimeFailsClosed、TestRecoveryOneMemberDatabaseAfterReboot、TestRecoveryLeavesReplicatedDatabaseToCluster。

## 宿主机前置条件与配置项（非 Berth 缺陷）

下列问题来自主机或测试环境。处理后 Berth 行为符合文档；其中几条是文档或易用性缺口。

- 只有 Fedora 45 提供原生 Podman 6.2.0（podman-6.2.0-1.fc45，2026-11-18 进入 stable）。Fedora 43/44 是 5.8.10，Ubuntu 26.04/26.10 是 5.x，Debian sid 是 5.8.10。
- Vultr API key 的 ACL 预设「Any IPv4」默认是关闭的，需要手动启用。
- 控制节点 Ubuntu 默认开启 ufw。Traefik 走 host 网络，必须在 ufw 放行 80/443，否则 Let's Encrypt HTTP-01 会超时。Fedora Server 默认开启 firewalld，要放行 http/https，并把私网网段作为 trusted 来源（NetworkManager 重启后可能重置网卡所在区，按网段信任更稳）。保留 firewalld 时 netavark 的端口发布和隔离全部正常。
- 节点安装器拒绝非 https 面板。本次用 sslip.io 域名加 HTTP-01 解决，这是预期行为。
- 入网命令默认给出公网 `--panel <公网IP>:7001`。只用 VPC 时，要先在「Panel endpoints」里加上私网地址，证书 SAN 才会包含该地址。
- LAN 模式下节点会报「isolation partial」并拒接新工作，必须设置 `--backend-cidr` 为 VPC 网段（文档行为）。测试时节点安装器没有这个参数；v0.2.0 的节点安装器已支持 `--backend-cidr`。
- 控制节点安装器最后打印的是 `Panel: http://<公网IP>:7000`，而实际只监听在 `--http` 给的私网地址；只是提示文字有误。
- 操作机本地代理按 TLS SNI 重新解析域名，会覆盖 `curl --resolve`：最初从 Mac 做的分 ingress 采样都落到了域名里嵌的 Podman IP。已用 x.192.0.2.1.sslip.io 对照实验证实，并全部改从云主机重测。
- `docker cp` 进 gVisor 容器的文件在沙箱内不可见，这是 gVisor overlay 的行为，改用 stdin 传入。
- CLI `berth service terminal` 在非 TTY stdin 下返回 status -1，需要 pty。
- 重启时 Podman agent 会报一次 config listener bind 失败，网桥创建后自动恢复，只是噪音。

## 第二轮：面板迁移与节点下线

最终候选包上，面板迁移和节点下线都做到了无缝：应用请求和数据库写入 0 失败，面板自身中断从 66 秒降到约 9 秒。拓扑：ctl（Ubuntu 24.04、Docker）、pod / pod2（Fedora 45、Podman 6.2、gVisor）、dock（Ubuntu 24.04、Docker），走 Vultr VPC 10.77.0.0/24 私网。

| 场景 | 版本 | 应用流量 | 数据库写入 | 结果 |
| --- | --- | --- | --- | --- |
| 面板 ctl → pod → ctl → pod | rc.18 | 0 错误 | 0 错误 | 面板中断约 9 秒（修复前 66 秒）；迁回旧节点、迁移后升级 agent 均正常 |
| 下线 pod2（普通服务 dbc1、wp2） | rc.18 | 0 错误 | — | 迁到 dock，无中断 |
| 下线 pod2（三节点 PostgreSQL pgc）第 1 次 | rc.18 | — | 约 2 分钟不可写 | 失败：fence SQL 缺陷导致切换失败、代理一直暂停（已修） |
| 下线 pod2（pgc）第 2 次 | rc.19 | — | — | 失败：上次失败留下的“提升待定”状态阻塞部署（已修） |
| 下线 pod2（pgc）第 3 次 | rc.21 | — | 44 次写入 0 失败 | 58 秒完成；主库切换时代理挂起查询一次约 6 秒，不报错 |
| 恢复 pod2 上线 | rc.21 | — | — | 成功，但节点仍处于 cordon（已修） |

度量方式：应用端从云主机每 0.3 秒一次 HTTPS 严格校验证书的请求；数据库端从 dock 上的 pgclient 容器每 2 秒一次 INSERT，经数据库代理写入。

## 第二轮：数据库备份恢复与 PITR

MySQL、MongoDB 的备份恢复和 PostgreSQL 时间点恢复都在两种引擎上验证通过，恢复后数据与源逐字节一致。备份目标是集群内自建的 RustFS（S3 兼容，公网 HTTPS）；MinIO 官方镜像已不再公开拉取。

| 场景 | 源 | 目标 | 结果 |
| --- | --- | --- | --- |
| MySQL 8.4 备份 → 导入恢复 | dock（Docker + gVisor） | pod（Podman + gVisor） | 成功，3 行全部一致（按 HEX 比对） |
| MongoDB 8.0 备份 → 导入恢复 | pod（Podman + gVisor） | dock（Docker + gVisor） | 成功，3 个文档含中文全部一致 |
| PITR：单成员 PostgreSQL，DROP TABLE 后恢复到第 30 行之后 | pod（Podman + gVisor） | pod | 18 秒完成，恰好 30 行，已退出恢复模式 |
| PITR：三成员 pgc（基础备份取自副本） | dock（Docker 主库） | dock | 12 秒完成，2382 行与源一致 |
| PITR：主库切换后继续归档 | pod → dock | — | 自动跟到新主库，无缺口 |

可恢复到的最新时间（recoverable\_until）落后当前 90–150 秒：未写满的 WAL 段每 60 秒上传、状态每 60 秒上报，文档写为“一到两分钟”。测试中发现所有新建 MongoDB 都无法启动（mongosh 2 的行为变化），已修复。

## 第二轮：#112、#84 与 Docker 回归

\#112 在真实面板上完成了 SQLite → PostgreSQL 迁移并正常运行；#84 因需要真实 DNS 域名，只做了单元测试和代码审查；Docker 回归 0 错误。

| 项目 | 结果 |
| --- | --- |
| #112 migrate-db | 116 张表、35158 行复制到 PostgreSQL 17（ctl 上，经 VPC），逐表行数核对一致 |
| #112 运行 | 4 个节点重连；部署、git 构建、MySQL 备份、PITR 状态、agent 升级均正常 |
| #112 拒绝项 | 面板迁移、面板自升级、同库第二个面板均被拒绝并给出原因；迁移页面一打开就显示原因 |
| #84 多入口 | 需要平台基础域名、Cloudflare DNS 提供商和 \*.db 通配符证书；sslip.io / nip.io 无法满足，未做实机验证 |
| Docker 回归 | app 从 pod（Podman）跨引擎迁到 dock（Docker）并滚动重部署，另重部署 5 个 Docker 服务：1025 次请求全部 200 |

PITR 的 Web 卡片在 mock 界面中截图检查过，与同页的备份区块风格一致。

## 第二轮缺陷与修复

第二轮发现并修复了下表中的缺陷，每个都有回归测试（去掉修复时会失败），并在同一拓扑上复测通过。

| 缺陷 | 影响 | 修复 |
| --- | --- | --- |
| gVisor 容器的文件读写走引擎 archive API | Podman 上 404/500，Docker 上写入 /tmp 不可见；备份、导入、TLS 轮换失败 | 改为在容器内 exec tar |
| 重启后多成员数据库与代理不恢复 | 节点重启后数据库不可用 | Hello 时重建成员、原地恢复代理与 PG/MySQL 成员 |
| gVisor 残留 filestore | 异常断电后首次启动失败 | 自动重试一次 |
| 面板迁移：--http 地址、迁回旧节点、agent 二进制、最终快照源 | 迁移失败或迁移后无法升级 agent | 重写目标地址、旧目录改名保留、二进制随包携带、仅从私网取快照 |
| 面板迁移时中继长时间挂起请求 | 面板中断 66 秒 | 约 9 秒 |
| 下线：本地构建镜像、多副本数据库不能迁移 | 下线失败 | 重建镜像；按成员清空所在区域 |
| PostgreSQL fence SQL 错误 | 每次主库切换失败，约 2 分钟不可写 | 重写 fence；失败时解除 fence 并恢复代理 |
| 中断的切换留下“提升待定” | 之后所有部署被拒 | 可证明未提升时自动清除 |
| MongoDB rs\_sync 在 mongosh 2 下中断 | 所有新建 MongoDB 启动失败 | 用 hello.setName 判断 |
| 重试下线后上线仍为 cordon | 节点不接新工作 | 只记录管理员原本的 cordon |
| PITR：定时任务覆盖“停用” | 停用后自动重新启用 | 只写状态字段，停止指令会重发 |
| PITR：续传位置过旧、保留窗口缩短 | 误报缺口、可恢复范围变小 | 从 slot 位置续传；按完成时间保留基础备份 |
| #84：数据库所在节点同时做入口、排空中的端口 | 端口冲突、数据库启动失败 | 跳过自身节点；排空端口视为占用 |
| SQLite 路径含 # 或 ? | 打开了错误的数据库文件 | 转义 URI 字符 |
| 其他 | 终端管道 Ctrl-D、EADDRNOTAVAIL 日志刷屏、引擎外停止的实例仍接流量 | 已修；实例 API 增加 routed |

## 未完成事项与已知限制

这些事项不阻塞 0.2.0，已写进发布说明或文档。

- **#84 未做实机验证**：需要一个可由 Berth 管理的真实 DNS 域（Cloudflare），之后可补测。
- **运维停止不跨面板重启持久化**：`podman stop` / `docker stop` 停下的实例，面板重启后会被重新拉起；需要改存储或协议。
- **PostgreSQL 面板存储的限制**：不支持面板迁移、面板内自升级和面板备份，需自行 `pg_dump` 并备份 `master.key` 与 `ca/`。
- **PITR 仅第一阶段**：只支持 PostgreSQL 15–18 的生产环境；MySQL、MongoDB、恢复演练和归档加密未做。
- **控制节点仍需 Docker**：工作节点和入口节点可以全用 Podman（[#109](https://github.com/evumi/berth/issues/109)，CONTAINER-ENGINE-PLAN 阶段 6）。
- **Docker 与 Podman 之间切换引擎没有迁移工具**：按“排空、卸载、重装”处理（CONTAINER-ENGINE-PLAN 阶段 5）。
- **Podman 上的 gVisor 依赖第二个 API 服务**：上游修复（2026-10-19）尚未进入 Podman 发布版，进入后可去掉。已有 Podman 节点需重新运行节点安装器才会装上该服务。

## 费用

所有 Vultr 资源（实例、VPC、防火墙组、临时 SSH 密钥）在每轮结束后用 API 删除，并核实 instances、vpcs、firewalls、ssh-keys、blocks、snapshots、reserved-ips 均为空。Vultr API key 只保存在操作机上，从未写入 cloud-init、远程主机、代码或本报告。

| 轮次 | 节点 | 时长 | 费用 |
| --- | --- | --- | --- |
| 第一轮（v0.1.38 基线与候选版） | ctl、pod、dock 各约 2.2–2.75 h；pod2–pod4 各约 0.5 h | 峰值 6 台 | 约 $0.25（账单待结 $0.36） |
| 第二轮（面板迁移、下线、备份、PITR、#112） | 4 台 | 2026-11-23 13:14–19:36 UTC，约 6.4 h | 约 $0.69（按整小时最多约 $0.76） |

规格统一为 vc2-2c-4gb，$0.027/台/小时。

## 发布

全部修复与功能经 [PR #156](https://github.com/evumi/berth/pull/156) squash 合并；发布流水线暴露的两个测试不稳定由 [#157](https://github.com/evumi/berth/pull/157)、[#158](https://github.com/evumi/berth/pull/158) 修复；随后发布 [v0.2.0](https://github.com/evumi/berth/releases/tag/v0.2.0)（minisign 签名与 SHA-256 已校验）。
