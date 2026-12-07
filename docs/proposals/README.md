# 功能方案

这里的文档是方案，用来在动手之前对齐范围和取舍；已经开始实现的，状态行写明做了哪几期，以及和方案不同的地方。每份方案都按同样的结构写：结论先行、现状（附代码位置）、设计、失效情况、改动范围、分期，最后列出已经按推荐方案定下的取舍。

实现合并后，对应的内容应并入 `docs/ARCHITECTURE.md` 和 `docs/API.md`，方案文档随之删除或标注为已实现。

| 方案 | 一句话 | 第一期工作量 |
|---|---|---|
| [服务自动伸缩](autoscaling.md) | 先补"原地扩缩"，再在 panel 里按 CPU、内存、QPS 自动调副本数。**已实现第 1a、1b 期和快信号**（未做：两个告警、延迟指标、缩到零） | M + M |
| [接入 GitLab 和 Gitea](git-providers.md) | 用"实例地址 + 令牌"连接，事件流水线和 GitHub 共用。**已实现**（OAuth 按默认决定不做） | M（重构）+ M |
| [生产发布管控](release-controls.md) | 冻结窗口、发布审批、限定谁能发生产，管控点在编排器。**已实现第 1 到 3 期**（未做：渠道内审批、金丝雀手动晋升） | S + M + M |
| [数据库时间点恢复](database-pitr.md) | PostgreSQL 先行，agent 持续归档 WAL，恢复成新库 | M + L + M |
| [对外暴露 TCP / UDP 端口](public-tcp-udp.md) | 复用数据库外部访问的端口发布和白名单机制 | S + M + M |
| [服务 OpenTelemetry（OTel）支持](service-otel.md) | 共用插件底座的 `berth-otel` 断网插件 + 三段式上送链路 + 内置 `traces.db`/`metrics.db`（90天/100MB）+ 能力/服务设置 OTEL Tab + `moejs` 低频钩子。**已实现（第 1a、1b、2、3 期全部完成）**，详见 [docs/OTEL.md](../OTEL.md) | S–M + L + M–L |
| [WAF 预设规则](waf-rule-presets.md) | 先补一层自定义规则（edge 判定，含限速、国家、IP），再提供带版本的预设目录，应用即复制成可编辑规则；顺带修 CRS 默认拦 PUT/PATCH/DELETE。**已实现 WP0–WP5**：自定义规则、预设目录、接口、edge 判定与限速、`api_compat`、网页；真机已测自定义规则和限速（未做：CLI 命令、CRS 引擎真机测试需签名发布版） | M + M |
| [多节点对象存储（自动负载均衡，兼作 CDN）](multi-node-object-storage.md) | VaultS3 原生 Raft 集群（3 或 5 个成员，每个成员一个钉在节点上的隐藏服务），Traefik 并池，公开桶走边缘缓存。**已实现 WP1、WP2a、WP2b、WP2c、WP3、WP4 和 CDN 的边缘存储主机**（未做：agent S3 网关、迁移、事件清理、线路 DNS；集群没有在真机上跑过，见 §2.3.2 的 G0.8） | M + L |
| [多地域下的平台服务和数据库](regional-platform-services.md) | KV、队列、对象存储按地域就近，数据库首选主库地域和就近只读；先在真机测基线。**方案，未实现** | S（测量）+ M + L |
| [隔离沙箱（Sandboxes）](sandboxes.md) | 面向 AI Agent 与代码解释器的短生命周期 gVisor 隔离容器（独立 `bsx-egress` 防火墙、容器内非 root `execio` 文件读写、流式 exec、MCP/SDK 接入、P1 预览端口与快照）。**已实现（P0a、P0b、P1a、P1b 全部完成）** | M + M |
| [沙箱平台化演进（Sandbox Platform）](sandbox-platform.md) | 在现有 gVisor 沙箱上补齐真机基线、磁盘卷持久化与内存级暂停恢复（`runsc` Checkpoint/Restore）、直连数据面、机器令牌 + 单沙箱短时 `bst_` 凭据 + 代理凭据注入、三语言完整 SDK（PTY/后台进程/文件监听/代码解释器）与不可变计量账本（明确不做 microVM/GPU/桌面）。**已实现（P2a–P2f 全部完成）** | S–M + M + L + M–L + L + M |

工作量记号：S 约几天，M 约一到两周，L 约三周以上（一人加 AI 辅助的粗估）。

## 相互影响

- **自动伸缩和 TCP / UDP 端口：** 第一期的公开端口要求单副本，和自动伸缩互斥。TCP 走四层转发器之后（该方案第二期）才能一起用。
- **自动伸缩和发布管控：**（已实现）一次扩缩是触发方式为 `scale` 的部署，但 `Deployment.IsRelease()` 对它返回 false，不受冻结和审批约束。这是有意的：冻结期间流量上来也要能扩容。挂起等审批的发布不挡扩缩。
- **发布管控和 Git 接入：** 冻结期间的推送"只记录提交不部署"，对三家 Git 平台走同一条路，前提是 Git 接入先完成事件类型的中立化。
- **PITR 和发布管控：** 恢复出的新库是新建服务，不是对现有服务的部署，不经过发布管控。恢复接口本身只对所有者开放。
- **共同的前置小项：**（已实现，做法与方案不同）没有引入触发方式常量，`IsRelease()` 列出不算发布的触发方式（`config`、`pr`、`wake`、`migrate`、`scale`）。PITR 新增的系统行为也要明确自己不算"发布"。

## 归属

五份方案都涉及 `internal/core`、`internal/panel/store/store.go`，其中三份涉及 `proto/`。按 `AGENTS.md` 这些归 integrator，实现时需要先由 integrator 落契约改动，再分给各归属方。每份方案的"改动范围"一节列出了具体路径，以及归属表里目前没有列出的包。

另有 [WAF 预设规则](waf-rule-presets.md)：涉及 `internal/core`（规则类型、预设目录）、`proto/`（一个能力位）和归属表里没有列的 `internal/errorpage`、`cli/`，其余包按归属表分到 panel-core、agent-runtime、orchestrator、web。
