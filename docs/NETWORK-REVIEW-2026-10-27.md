# Berth main 网络与长等待审查：实施方案及 PR #3 对照

审查时间：2026-10-27。已重新 fetch，远端 `main` 为 `4f83bfe35e81987aba98306be3cf7f2740a887f5`（v0.0.6）；对照 PR #3 已提交快照 `7eec80ed73df6493f05b21b862a330eb6efcb826`。**main 仍有以下问题，PR 已提交版已经解决其中一部分；不能把“写进审查文档”算成“已经修复”。** 后续的变量 reveal、预览回收等实现见文末，不计入这次早期快照的已完成判定。

已读原始需求附件、main 的 AGENTS.md、ARCHITECTURE（含 Deployment log）、API、PLATFORM-SERVICES，以及 PR 的 NETWORK-AUDIT、BUILD-OBSERVABILITY。下面未另标注的文件行号都指 main 快照。源码目录为 `/tmp/berth-audit-main`；PR 快照为 `/tmp/berth-audit-pr`。本审查没有修改服务器或源码，也没有代发 GitHub 评论。

## 结论和完成边界

| 原始要求 | main | PR 已提交快照 | 尚需工作 |
|---|---|---|---|
| GitHub App 用于更新，显式凭据优先、组织隔离、来源 UI | 未接入 | 已实现并有回归 | 真实 evumi/berth 安装授权后验收下载；不能用无权限安装代替 |
| Git clone 阶段、sideband、停滞取消 | 没有进度/停滞检测 | 已实现 | 长网络真实完整构建验收 |
| mise 下载进度、等待锁、下载停滞 | 静默，等待锁不可取消 | 已实现 | 不同网络镜像的可用性属于运维验证 |
| Railpack 规划心跳和真实取消 | ctx 返回后规划 goroutine 继续 | 已改为可杀掉进程组的 worker | worker 不是 OS sandbox；持续保持工具输入允许集 |
| BuildKit pull/start/同组织锁等待反馈 | pull 只 Wait，锁不可取消 | 已实现字节/速率、阶段、超时 | Docker 某些阶段不发字节时只能显示等待，不能伪造百分比 |
| 内网优先 | 本地网关不可用时只回退 PublicURL | 已实现显式 internal HTTPS origin | 私网 DNS/TLS/入口可达性并非 flag 自动配置 |
| 七类整体网络审查 | 存在下列残留 | 文档已记录多数风险 | ACME 取消、安装下载预算、mesh unknown、证书版本 GC、job 停止确认等仍未修 |
| Valkey 创建失败/超时（后续追加） | 有阶段预算，无创建完成总预算 | 已提交版仍缺 | 本报告 V1/V2；主任务正在处理 |

## 1. GitHub App 自动升级

### U1：更新没有使用已授权 App（中；已确认；PR 已修）

- **位置**：`internal/panel/updates/manager.go:490`、`:522`；`internal/panel/updates/client.go:108`；App 既有能力在 `internal/panel/github/app.go:453`。
- **问题与触发**：私有 Release 仓库已被 GitHub App 安装覆盖，但没有单独 update token 时，manager 只读 settings/env token，client 在空 token 时直接拒绝。App clone 成功与更新读取失败可以同时发生。
- **实施**：引入 `AppCredentials.Resolve(ctx, repo, installationID, repoID, refresh)`。读取优先级为 UI 显式 token > flag 文件/环境 token > 合资格 App 安装；显式 token 无效时不悄悄换权限来源。App 只从**平台组织（首个组织）**的绑定里筛选，且匹配更新仓库 ID/name，铸造单仓库 `contents:read`；不跨租户遍历。不确定资格时 fail closed。唯一安装可自动选，多个候选由平台管理员明确选；也可要求全部显式选择，但现有 PR 的“唯一自动、多项选择”与当前平台管理模型相容。
- **解绑与轮换**：每次请求重新检查绑定、暂停状态、权限；网络请求后再检查绑定及 App credentials 版本，避免并发解绑使缓存复活。解绑失效既有缓存；不得把安装 token 写入持久化设置。
- **PR 证据**：新增 `updates/credentials.go:39`、`github/updates.go:34`、`:77`、`:124`；候选 API/UI 和 migration 0026 已提交。
- **测试**：平台组织/其他组织安装隔离；选仓库错误；暂停、权限缩减、解绑并发；唯一/多候选；显式 token 解密失败或 401 时不回退；来源 UI 不含 token。现有对应 race 测试通过。

### U2：续期、重定向、签名和 npm 组合（已确认；PR 保留/增强）

- `github/app.go:450` 缓存安装令牌至过期前 5 分钟。PR `updates/client.go:118` 在每个 GitHub API 请求前取凭据，App 令牌 401 时至多强制刷新重试一次；显式 token 不自动续期。Release 大资产跨请求刷新，已跳转的存储签名 URL 不需要追加 GitHub token。
- 节点批量更新从 panel 已校验/暂存的 agent 二进制分发（`updates/rollout.go:198`），不是每个节点持有或续期 GitHub token。无需把 App token 下发 agent。
- `updates/client.go:241` 对跨 Host 或 scheme 跳转删 Authorization/Cookie；PR 保留。`updates/stage.go:125` 的 minisign 验证、tarball/二进制 SHA 校验仍在，身份来源变更没有跳过签名。既有明确允许 unsigned 的例外保持原语义，并非新增默认。
- `manager.go:469` 先匿名查询 npm dist-tags，选择 stable/next；只有有更高候选版本才验证 GitHub Release/资产。Release/必需资产未齐显示 publishing；npm 不接收 GitHub token。**npm 已是当前版本时，不访问 GitHub 不等于已验证 GitHub 凭据可用**，UI 不应把这两件事混同。
- **仍需真实验收**：安装覆盖 evumi/berth 后，查询 release、下载签名与资产、过期令牌刷新；现有单测不能代替授权缺失的线上验证。

### U3：错误可能泄露资产签名 URL（中；已确认；PR 已修）

- **位置**：`updates/client.go:121` 直接拼 `err.Error()`，下载跳转连接失败时 `url.Error` 可携带完整签名查询串。
- **触发**：GitHub API 返回 302，存储域名 DNS/TCP/TLS 失败。
- **实施**：分类保留网络原因、状态码与 sentinel，去掉 URL/query；同样清理 body read 错误。PR 的 `safeRequestError` 已实现。
- **测试**：带秘密查询串的 302 → 断连，错误/API/日志都不含 token 或 URL；取消仍可识别。

## 2. 构建可观测性与取消

### B1：Git 缺少阶段与停滞检测（中；已确认；PR 已修）

- **位置**：`internal/gitsrc/clone.go:47` Options 无 Progress/Logf/StallTimeout；`:165` fetch；`:190` checkout；`:128` 只有整体 deadline。
- **触发**：DNS/TCP/远端 info/refs 或 pack 接收长时间不动、慢国内 GitHub 链路，用户只能看到开始行直到 10 分钟整体超时。
- **实施**：Options 增 Progress、Logf、StallTimeout；clone 与两种 fetch fallback 全部接 sideband；独立 per-clone observer 统计 body 字节与 sideband、阶段、最近数据时间。`WithCancelCause` + ErrStalled 在无数据 2 分钟取消；20 秒心跳。实际 netguard 拨号检查通过之后才输出解析地址；只输出安全 endpoint 名/状态码；记录 ref、总字节、check tree/checkout。结束 stop/join observer goroutine。
- **输出边界**：sideband writer 按 CR/LF 切行、每阶段约 1 秒节流、done/换阶段必发、可打印字符与长度上限、最终 flush。所有新输出经过原 lineWriter 和 redact；回调输出再次 Scrub，不能将 userinfo/token URL 插入标题。
- **PR 证据**：`gitsrc/observe.go:15`、`:67`；`clone.go:72`、`:259`、`:303`、`:318`；`agent/build/progress.go:87`。
- **测试**：TLS httptest 返回 info/refs 后挂住，errors.Is(ErrStalled)；取消关闭 body；file clone 阶段；分离并发克隆计数；任意 token 切块、CR、done、超长行；总超时含阶段。均有已提交回归。

### B2：mise 锁与下载静默（中；已确认；PR 已修）

- **位置**：`internal/agent/build/railpack.go:390` 无条件 Mutex.Lock；`:425` 5 分钟下载；`:446` io.Copy 无进度。
- **触发**：首次安装工具、另一个构建正下载、服务器只接收少量字节后卡住。
- **实施**：可取消 gate，等待 15 秒报一次，拿到后记录耗时；已缓存时校验 SHA 后明确说明复用。下载每 5 秒输出字节与速率；60 秒无字节取消，保留 5 分钟准备总预算。临时文件→双 SHA（archive+binary）→原子安装，失败不替换有效缓存。
- **PR 证据**：`railpack.go:386`、`release_download.go`、`progress.go:184`。管理员公开 mise mirror 支持严格 HTTPS 和校验；这不是 Git clone、私有 Release 或 registry 的通用代理。
- **测试**：等待 gate 可取消且不偷锁；无字节流取消与临时文件清理；错误 checksum 不覆盖；镜像重定向不外带认证，不允许 HTTP 降级。已提交测试覆盖。

### B3：Railpack 超时仅停止等待，后台仍运行（高；已确认；PR 已修）

- **位置**：`railpack.go:99` 调无 context 的 GenerateBuildPlan goroutine，`:108` ctx 取消直接 return；日志仅 `:112` 结果返回后遍历。
- **触发**：mise 解析版本访问远端悬挂、连续用户取消构建；旧 goroutine/子进程仍可能占用主机并接触已经清理的 checkout。
- **实施**：把规划放入 berth-agent 内部 worker 子进程，结构化请求通过 stdin，固定 argv，无 shell；5 分钟总体预算，取消杀进程组并 Wait。10 秒心跳，结束保留 Railpack 日志；worker 只继承固定安全环境。原定“简单增加心跳”不能解决取消泄漏。
- **安全边界**：规划仍在宿主执行 mise，worker 不是沙箱。PR 已追加工具允许集与版本输入约束、配置文件解析一致性、插件目录检查；不能靠 `MISE_SAFE` 环境变量假设所有上游调用安全。普通 semver/锁定版本兼容应保留，任意插件需求走 Dockerfile/BuildKit。
- **PR 证据**：`plan_worker.go:24`、`:90`、`:103`、`:112`，`railpack_safety.go`。
- **测试**：取消后 worker 和孙进程确实消失、管道收束；secret 不进 argv/继承环境；拒绝插件/backend/template；JSON/JSONC/JSON5 与上游一致。已提交测试覆盖。

### B4：BuildKit 镜像拉取不可见且不继承 daemon mirrors（中；已确认；PR 已修一部分）

- **位置**：`buildkitd.go:142` 锁等待，`:411` ImagePull 后只 Wait，`:461` 连接重试；main 创建 BuildKit 无按 Docker Info 生成 registry mirror config。
- **触发**：缺少 moby/buildkit 镜像时下载数分钟、同组织排队、Docker 能拉镜像但 BuildKit frontend/base image 仍直连 DockerHub。
- **实施**：用 Docker 流输出聚合下载字节/总量/下载速率/层数；未知 total 明说未知；Extracting 秒数不算下载字节；10 分钟总限，观察到字节后 2 分钟无进展取消。元数据阶段 Docker 可能完全不发字节，不能据此断言停止下载。连接保持 60 秒并显示阶段。ctx 可取消锁等待，节点 build slot 默认 1。
- **镜像配置**：只继承管理员 DockerHub HTTPS mirrors 到 BuildKit TOML，保留 image ref，认证和第三方地址不由租户输入；配置 hash 改变时空闲重建 daemon、保留 cache volume。PR 已实现。
- **未完成边界**：独立 BuildKit 不继承 Docker 的 GHCR hosts.toml；不能称“GHCR 构建也都代理了”。具体 mirror 的 403/429/吞吐不是代码能保证。BuildKit/containerd redirect 仍可能 HTTPS→HTTP，当前 TOML `http=false` 只约束入口，不能声称全链路 HTTPS。
- **测试**：current/total、重复事件、无字节事件、解压计时、错误脱敏、取消、配置作用域与 TLS；还需 DockerHub/GHCR/private auth 的真实 manifest+blob/完整构建验收。

### 默认值与参数决策（PR 已提交实现）

| 阶段 | 停滞/总超时 | 心跳/进度 | 是否公开 agent 参数 |
|---|---|---|---|
| Git | 2 分钟无远端数据；总 10 分钟（更早上层取消生效） | 20 秒等待；sideband 每阶段约 1 秒 | Options/Config 可注入，暂不加 CLI |
| mise 准备 | 下载停滞 60 秒；总 5 分钟 | 下载每 5 秒，锁等待每 15 秒 | 暂不加 CLI |
| Railpack 规划 | 总 5 分钟，杀进程组并 Wait | 10 秒 | 暂不加 CLI |
| BuildKit 镜像 | 总 10 分钟；观察真实字节后停滞 2 分钟 | 5 秒及状态切换 | 暂不加 CLI |
| BuildKit 连接 | 60 秒 | 阶段等待通知 | 保留既有配置 |
| build slot / mise gate / org 锁 | 受上层 ctx 取消 | 15 秒 | build-concurrency 默认 1，范围 1–64；flag 优先于 BERTH_BUILD_CONCURRENCY |

下列是**示例格式，不是本次生产日志**。心跳节流，不编造进度；单次长期 10 分钟构建仍可能超过几十行，若“总行数≤几十行”是硬上限，需要另加全阶段总消息预算/动态延长心跳，不能只靠单阶段节流保证。

首次下载 mise：

```text
==> cloning https://github.com/example/app.git (ref "main")
git: fetching ref "main" (depth 1, with token) (0s elapsed)
git: resolving github.com
git: connecting to 140.82.112.4:443
git: remote answered info/refs: 200 (120ms)
git: downloaded 12.3 MiB in 4.1s
git: checked tree (82 files, 1.8 MiB)
git: checking out (4.2s elapsed)
==> cloning ... completed in 4.3s
==> railpack: preparing mise 2026.10.14
mise: download size 49.8 MiB
mise: downloaded 12.1 / 49.8 MiB (2478.1 KiB/s)
==> railpack: preparing mise 2026.10.14 completed in 20.4s
==> generating build plan (detecting the app and resolving tool versions)
... generating build plan ... still running (10s elapsed; waiting for output)
==> generating build plan ... completed in 12.2s
```

克隆中途卡住：

```text
git: remote answered git-upload-pack: 200 (94ms)
git: still cloning: 12.3 MiB so far, last data 20s ago (...)
git: still cloning: 12.3 MiB so far, last data 40s ago (...)
...
error: ... gitsrc: no data from the remote for 2m0s (network stalled or remote unreachable): git remote stalled
```

正常缓存完成：

```text
==> cloning ... completed in 1.5s
mise: using the verified cached binary
==> generating build plan ... completed in 1.2s
==> preparing BuildKit
==> connecting to buildkitd
==> connecting to buildkitd completed in 800ms
==> building and exporting image
[frontend/base image/build step progress 经过 lineWriter]
```

## 3. 内网路径与隔离

### L1：Config fallback 强制公网（中；已确认；PR 已修）

- **位置**：`internal/panel/config/agents.go:86`，agent `configserver.go:56`。
- **触发**：节点本地 Config listener 未启用/未准备好，应用访问 PublicURL；同 VPC 但没有公网 egress 时失败。
- **确定性优先级**：环境 bridge 网关监听 > 操作员 `--internal-url`/`BERTH_INTERNAL_URL` > PublicURL。**不以 RemoteAddr、X-Forwarded-For、RFC1918、CGNAT、ULA 自动授权或换路由**；私有 IP 不能证明端点可信、证书正确或可从容器到达。
- **实施**：internal URL 仅 HTTPS origin，无 userinfo/path/query/fragment。只对精确 Host 的机器 API `/v1/config`、`/client/v4` 取消公网域名重定向，保持 token 鉴权；UI/登录仍按公网域名策略。PR `config/internal_url.go:15`、`cmd/berth-panel/internal_url.go:12` 已做。
- **运维前提**：该 flag 不创建私网 DNS、TLS、listener/Traefik route；优先同一可信域名 split DNS。新内网名字要管理员配置有效证书/可信 CA，不能把 `https://IP:7000` 当 TLS。新建/重新部署容器才收到新 URL，现有进程环境不会被改写。
- **测试**：gateway 覆盖 fallback；internal 优先级；恶意 header/Host 不改变配置；跨组织 token 拒绝；HTTPS origin 校验；真实租户网桥到内部 ingress 可达性仍需实测。

### L2：其他通道不能一概按“内网优先”处理（已确认）

| 通道 | 当前代码路径 | 风险/建议/测试 |
|---|---|---|
| 应用 KV | agent `configserver.go:76` 改为本环境网关:7301；后端使用平台发给 agent 的 Valkey backend | 无本地 proxy 保持 `kv.berth.invalid`，不能误当 Config HTTP fallback 能提供 Redis。保持 ACL 用户/环境前缀；测不同节点、跨环境拒绝 |
| Queues/Alarms push | `configserver.go:30` Docker ServiceBackends；`dispatch.go:331` 调本节点 backend | 无需公网域名/证书；不能用请求来源推断目标。Q1/Q2 处理 ACK 和陈旧目标风险 |
| 外部 CF client | 显式 `<internal HTTPS>/client/v4` + `bat_` | 与应用 `bcfg_` 权限不同；经同一租户 token scope，不开放管理 API；测权限/过期/项目环境不匹配 |
| panel↔agent | `agent.go:268` 固定 cfg.PanelAddr，agent 主动连接；advertise-grpc 给安装命令 | mesh join 不自动切换既有控制通道。关公网 7001 前显式修改为可达私网/mesh endpoint，保留同 CA 校验；测黑洞和 NAT 出站 |
| 跨节点服务 | BackendAddr，默认 mesh join 后 backend mesh IP；east-west HAProxy 受 node ACL 和 iptables 限制 | 显式 backend-ip 尊重管理员；不可凭“同 VPC”覆盖。测同环境可达、其他组织/环境拒绝 |
| Cron HTTP | 已解析可信实例 backend，invoke 无代理/不跟随重定向且签名 | 租户不能提交任意内网 URL；保留 netguard/目标所有权，测 redirect、端口重用 |

`internal/agent/eastwest/iptables.go:180`、`:191`、`:250` 明确阻止租户直接拨 mesh/backend 地址，只有受管代理/本环境网关有窄例外。`internal/agent/netguard/netguard.go:159` 即使 AllowPrivate 也拒绝 metadata、loopback、host 和动态 deny 目标。**不要为了 internal URL 放开整个 100.64/10 或 VPC。** bridge 本地流量和主机上的外部 producer 是不同网络主体。

## 4. 整体连通性逐项审查

### 4.1 panel ↔ agent

现状：`enroll.go:45`、`:88` 固定 CA/leaf 并验证链；`agentsrv/server.go:147` TLS enrollment 可无客户端证书，但 `:279` Connect/Renew 要检查 node 身份/序列号。agent 主动出站连接适合 NAT；heartbeat 10s、offline 30s、keepalive 30s/10s，send 卡住 20s 取消；重连 `agent.go:320` 为有抖动退避。未发现该范围 mTLS 绕过。

**G1（中，已确认配置约束，PR 未变）**：固定 PanelAddr 不因 mesh 自动变更，公网被关闭后可能永远重拨原地址。建议先文档/安装显式私网 endpoint；自动切换若要做，必须是被现有 mTLS 验证的 endpoint 通知与持久化、同 CA 验证、安全回退，不能从 HTTP header 获得。测试：NAT 出站、HTTP/2 半开、错误 CA、升级后地址保留。半开设备/MTU 的真实影响待网络实验。

### 4.2 Mesh / DERP / IPv6

**M1（中，已确认，PR 未修）**：`mesh/status.go:95` 串行 ping，只统计回答者；`:112` 丢弃 exec 错误；`meshnode.go:291` checked==0 保留旧 relayed。直连已切换但本轮无成功回答时，旧 relay 告警可能长留；反过来也可能显示陈旧 direct。worker 主要测 ingress，不能代表全部 worker↔worker。

实施：新增 `unknown/direct/relayed`、last_checked、成功/失败 peer 数，按 pair 更新；有界并发（例如 4）、单 peer 10s 与整体 30s。缺结果显示 unknown/诊断时间，不能直接清成 direct。节点文案改为“至少一条已测路径经 DERP”，移除“UDP 被封”这个未经证明的因果。测试：relay→direct、全超时、部分混合、多 peer 超预算、worker↔worker 单独 relay、旧 agent 兼容。

**M2（中，已确认能力限制，PR 未修）**：`mesh/status.go:74` 只取 IPv4；`panel/mesh/policy.go:109` 跳过 IPv6-only overlay node。这不等于 IPv6 underlay 必坏：IPv4 overlay 可跑在 IPv6 underlay。建议先准确说明矩阵并给快速错误，完整支持需 `/128` ACL/backend/installer 地址处理。测试 IPv4-only、dual stack、IPv6 underlay+IPv4 overlay、IPv6-only overlay 四类。

端口解释需更正：41641/UDP 是节点 WireGuard 默认监听，3478/UDP 是 STUN 探测；DERP 数据通过 TCP443。**3478 不是 DERP 中继必需的数据端口**。不同 NAT 可能重映射端口，开放这两个端口也不能保证直连。[Tailscale 官方端口说明](https://tailscale.com/docs/reference/faq/firewall-ports)。现场需双端 netcheck/ping 及最终 peer 地址；本审查没有重测云安全组。

### 4.3 Traefik、证书、域名切换、门禁

**T1（高，已确认，PR 已修）**：`traefik.go:179` 只确认服务名出现，`render.go:350` 名字按 service/env 固定。相同服务新后端尚未加载时旧名字也确认，可能提前停旧实例；空 expect 直接通过。PR 给 YAML/证书/edge 表内容 hash 添加 unique marker，确认包含 marker。测试旧配置不能确认新后端、证书-only/edge-only/empty 更新；真实 TLS 握手仍必须另外验收。

**T2（高，已确认，PR 已修）**：`render.go:432` 无健康 backend 跳过域名，`:472` 证书按已路由 host 过滤。首次构建中/无实例时即便证书已签发也可能发 Traefik 默认证书。PR 独立收集有效已配置域名证书；无应用时 HTTP404 可以接受，TLS 要可信。测试无后端+签发证书、多入口相同 SAN、过期/无关证书排除。

**T3（中，已确认窗口，实际故障待测，PR 未修）**：`traefik.go:128` 和 `:131` 分别覆盖 cert/key，`:154` 在新配置确认前删旧文件。进程崩溃/加载失败时可能出现证书对不一致或旧配置引用已删文件。建议证书以内容 hash 命名写入不可变版本目录，完整落盘后新 YAML 引用，确认成功后 GC；失败保留上一集合。测试每个写入边界杀进程、API不可达、回滚/重启。

**T4（中，已确认，PR 未修）**：`edge/edge.go:112` transport 有 5s dial，没有 ResponseHeaderTimeout；普通慢上游可长期占请求。建议普通请求响应头 30s 与并发预算，SSE/WebSocket 在 headers 完成后可继续长连接，不给统一短 body deadline。测试永不发头、SSE、WebSocket、门禁过期/面板掉线；维持 fail closed。

HTTP-01 必须从 CA 到域名 80 可达，所有 A/AAAA 指向入口要能转 challenge；DNS-01 是 Cloudflare provider（`certs/lego.go:233`），与上述数据路由独立。多入口证书经 mTLS 下发，磁盘 key0600、panel key sealed；域名切换应先证书/route 成功再 enforce。公网 CA 无法为纯私有名字通过 HTTP-01；同名 split DNS 或内部 CA 是部署选择。实际多 A/AAAA 失败、续期、SNI passthrough 需单独测试。

### 4.4 出站访问与代理

| 项目 | 现状/风险（已确认，实际可达性需测） | 可实施建议与测试 |
|---|---|---|
| Git | `gitsrc/clone.go:402` Proxy=nil，保护实际目标地址检查；只允许代理出网的机房仍失败（中） | 不直接改 ProxyFromEnvironment 绕过 SSRF。需要另设计操作员固定 egress proxy，代理侧目标策略，或受控 forge mirror；测代理不接收被禁止目标、DNS重绑定 |
| DockerHub/Valkey | 拉取由 daemon；`valkey/valkey:9.0.6-alpine` 不应改写为镜像站仓库名 | 保留原 ref，管理员 daemon mirrors；检查 manifest 与 blob/auth/403/429，不用手工预下载证明常态可用 |
| GHCR | DockerHub registry-mirrors 不是任意 registry 映射；BuildKit 独立 | Docker29/containerd image-store 可按 hosts.toml 配置受信 pull-only mirror，官方 resolve；BuildKit 单独配置后才能宣称覆盖；测私有 auth 不外泄、digest一致、回退 |
| mise | main 使用 DefaultClient；PR固定公开资产 downloader 有 HTTPS/校验/脱敏 | 不把公共 release mirror 用于私有 GitHub token 下载；operator 配置，不接受租户变量重写 |
| S3 | `backup.go:184` 无代理、预检+实际 dial netguard，private 默认拒绝（中） | 私网 S3 只用管理员 AllowPrivateDials opt-in；metadata/loopback/节点后端仍拒绝，不能因 internal-url 放宽。测 S3私网、DNS切换、跨租户地址 |
| GitHub API/Webhook | `github/app.go:149` 默认30s HTTP、遵守管理员代理；webhook有后台预算 | Webhook callback 要从 GitHub 可达，internal-url不能替代公开 callback；测签名、重放去重、429 Retry-After、无凭据日志 |
| npm/Release | npm公开查询，GitHub认证；PR安全错误/刷新 | 保留 npm不带token、证书和签名；真实下载代理不能以“curl能打开首页”代替验收 |
| 公网IP metadata | `publicip.go:166` 固定URL、无代理/redirect、1s dial/2s header | 这是受信主机代码例外，不可推广到租户请求；测无metadata、无公网IP、IPv6环境 |

Docker 官方文档明确 daemon registry mirror 的 Hub 范围：[Mirror the Docker Hub library](https://docs.docker.com/docker-hub/image-library/mirror/)。不要把“加了 registry”解释成 GitHub Git、Release、GHCR、npm、BuildKit 全部已加速。

### 4.5 安装脚本

**I1（中，已确认，PR 未修）**：`scripts/install.sh:684`、`:769`、`:848`，`install.sh.tmpl:104`，`gvisor.sh:36`、`:58` 的 curl 无统一 connect/max-time/low-speed 预算。下载 blackhole/持续极低速可无限或很久静默。

实施：共享 POSIX helper：connect15s，元数据总60s，资产总10min，低速60s（例如少于1KiB/s），有限 GET retry（最多2次、退避带随机偏移），SIGINT/TERM清临时文件；始终 HTTPS/安全 redirect、0600 header file。apt 子进程也应有连接/重试预算，不拼 shell输入。测试本地挂起/慢速 fixture、401/403 不无限重试、取消/校验失败/秘密不回显；两份内联 gvisor 脚本一致性测试保持。

**I2（中，已确认说明缺口，PR 部分文档化）**：安装端口检查只查本机 TCP，不能证明云防火墙开放；private-only 通过默认路由地址可安装，但后续 TLS/访问/网格仍要配置。按角色输出 80/443 ingress、7001仅节点、7000初始化/受信上游、3478 STUN、41641节点直连；7300/7301只网桥，不公网开放。测试无公网IP、--no-traefik、单节点无mesh、双栈文案与地址格式。

**I3（中，已确认，PR 已修）**：main `gvisor.sh:156`、`:173` 只做 network=none 的 runsc 测试，不能发现 Docker 内嵌 DNS 不可用。PR 注册/容器网络兼容设置并增加 bridge DNS+HTTP smoke、reload优先/失败退回runc。测试保留已有 daemon 配置、兼容 shim-v2、确实用 runsc 与 DNS；安装成功与 gVisor 生效必须分开报告。

现有 token 顺序为文件 > GITHUB_TOKEN > root gh > sudo用户gh（main `scripts/install.sh:736`），通过0600 header文件传 curl；离线 --from-dir 保留。节点脚本 SHA 来自受信 TLS installer；main 已默认拒绝非loopback明文 installer，显式 insecure opt-in有警告，不应误报其默认无校验。

### 4.6 超时、重试和永久等待

**Q1（高，已确认，PR 已修）**：`configsrv/dispatch.go:299` 在消费者请求前建15s settleCtx，`:331` 允许默认30s、最长15min的请求；消费者20s后成功，ACK预算已过期（`:359`），导致重复投递。修法是在每次 delivery结束后重新给 ACK/Fail 15s预算，undecryptable 分开；已有 `dispatch_deadline_test`。

**Q2（高潜在影响，代码已确认；PR 只修失败续期）**：`dispatch.go:186` Docker列举失败时复用旧 addrs，`:195`刷新TTL，反复失败可永远保留。容器被删、host port被另一环境占用后有误投递明文 payload 风险；实际攻击场景未复现。PR错误时清缓存并无后端。残留正常3s缓存也有端口重用窗口，建议将目标绑定 containerID/instanceID/生命周期，投递前校验（或使用环境专属代理/稳定身份校验），拒绝已变化目标；仅先检查再拨号仍有TOCTOU，不能把检查本身称完全消除。测试Docker失败、端口重用、删除并发、连接池旧连接、恢复。

**N1（中，已确认，PR 未修）**：`certs/lego.go:264` clients初始化先于ctx select；`:281`、`:310` goroutine调用无ctx的 lego，取消只停止等待。单HTTP2min不能限制整个订单/多次轮询/DNS等待，连续取消可能累积工作。

实施：每 order 独立且绑定根ctx的 transport/client，所有ACME请求带该ctx，DNS provider等待/轮询也可取消；避免修改共享client导致别的订单被取消。若上游不能全程取消，用专用worker进程/进程组并在退出后释放并发令牌。测试挂CA、无限429/轮询、DNS传播等待、初始化挂起；取消后连接/goroutine/子进程不增长。

**N2（中，已确认，PR 未修）**：`traefik.go:103` Apply mutex等待不响应ctx；长队列中的过期推送仍要依次拿锁。建议 channel gate或可取消信号量，持锁前后均检查ctx，避免写入过期任务；最新版本仍靠顺序防回滚。测试首调用确认黑洞、多个后续取消、没有额外 goroutine。

**N3（低，已确认，PR 未修）**：cert失败 `manager.go:491` 固定指数退避5min→24h，多个域名同失败时同批重试；部分reconcile固定tick也会同步。增加 bounded jitter，记录 next retry；明确 ACME Retry-After 与业务持久化约束，不对非幂等请求盲目自动重试。测试随机源注入、上限、取消、retry-after不提前。

**V1（中，已确认，PR 已提交版未修）**：`capabilities/valkey.go:398` makeReady 中 target/applyUsers错误只返回/写Warn；`:546` reconcile重复尝试而没有 provisioning总deadline。部署 live 后 ACL失败可无限“创建中”。`execRaw:209` 的30s只是每次命令；Pull15min、Run5min、Health120s 是不同阶段，不是一次创建15min总限。

实施：持久化 attemptID、started_at/deadline、phase、deployment_id、last_error；建议总创建预算25min覆盖排队/拉取/启动/ACL，分阶段显示已有预算；ready后的恢复与首次创建区别。到期 CAS attempt→failed，取消当前部署并等待/持久化清理，不删除已有数据卷；显式 retry新attempt复用服务/数据，旧hook不得覆盖新状态。ACL初始化给独立60s预算、每项目reconcile有界，避免一个项目拖住所有项目；UI显示失败原因和日志/重试。测试慢镜像、403即时失败、离线排队、ACL错误/超时、重启续期、旧hook竞态、数据保留。

**V2（中，已确认，PR 已提交版未修）**：`valkey.go:403` ensureAllUsers失败只Warn，仍在`:406` applyUsers，后者成功可`:413`置ready，部分环境用户可能根本未创建。改为错误立即返回、ready要求全部期望环境用户已应用；同样记录安全错误。测试用户创建失败时禁止ready，恢复后再ready。此项已单独反馈主代理。

**R1（中，已确认残留，PR 未修）**：PR虽新增CPU预留账本，predeploy job调用结束释放预留，但 `deploy/jobs.go:123` 异步RemoveJob未等停止确认；Docker故障/节点断线时旧job可还运行。必须持久化job资源与清理状态，确认容器不存在前继续保守计入资源。测试取消、Stop/Remove失败、节点重连、panel重启；不能用构建slot宣称解决。

### 4.7 用户可观测性

已有：部署 lineWriter脱敏与持久化build_log，SSE恢复；节点warnings；域名 cert_status/error/retry；PR有更新错误与凭据来源、阶段心跳、Docker下载输出、timeline补快照。

**O1（中，已确认，PR 未全修）**：`dispatch.go:215`、`:340`、`:359` 队列claim/settle失败只Debug；生产通常Info，消费者成功但Valkey网络/ACK失败看不到可行动原因。建议按(project,env,queue,errorCode)节流Warn、连续失败计数/最近失败时间和delivery状态，不写payload/凭据；成功恢复发一次Info。测试重试风暴限日志、不同队列不互相抑制、秘密不出现。

**O2（中，已确认，PR 未修）**：Mesh bool没有观测时间，Valkey provisioning没有阶段/总时限，让UI把“未知”和“仍进行”混淆。按M1/V1落实；只增加spinner/定时刷新无法修状态机。

## 5. 验证结果与所需验收

本次独立审查在 **PR已提交快照7eec80e** 实际运行并通过：

```text
go test -race ./internal/gitsrc ./internal/agent/build ./internal/panel/updates \
  ./internal/panel/github ./internal/panel/config ./internal/panel/routing \
  ./internal/agent/traefik
```

7包全部成功（约3.049/3.940/10.362/7.351/9.128/4.320/2.812秒），无race报告。使用Go1.26.10、独立导出源码和既有Go cache，未连接线上数据库。

未在本次重新执行全仓Linux race、Docker集成或服务器探测。PR文档记录之前Linux全仓race 63包、1711项/19跳过，以及最终build包增量回归；这是既有验收记录，**不能替代当前未提交新功能的全仓验证**。真实完整项目构建、App授权Release下载、IPv6-only、NAT矩阵、私网TLS/bridge fallback、多入口ACME、私有registry认证仍需分别验收。不能声称“所有外部网络调用/所有场景已验证”。

## 6. Contract changes requested

1. 已提交：更新设置安装ID/repoID与迁移0026、管理员候选安装API/来源字段；CPU request与实例快照迁移0027、RunContainer字段。它们属于PR事实，不是本次待做建议。
2. 待做：mesh观测结构（状态、时间、peer计数/可选pair详情）需core/proto/API/节点UI，旧agent的bool兼容读取只作legacy unknown依据。
3. 待做：Valkey provisioning attempt/deadline/phase/deployment/error需要store/SQLite迁移及API状态；持久化deadline避免panel重启“无限重新计时”。
4. 待做：投递后端身份绑定可能修改configsrv Backends接口及runtime返回结构；若跨面板/agent携带实例身份再改proto。先选能消除端口复用TOCTOU的方案，再定字段。
5. 待做：job资源预留/清理确认需core/store迁移，确认协议可复用现有RemoveJob结果则不新增proto；不可在无确认时释放。
6. 文档：补安装端口/超时、mesh unknown、Valkey创建预算/重试/保留数据、代理覆盖矩阵与split DNS/TLS前提；继续区分已实现、单测通过、真实环境验证。
7. 本审查不改变main的write-only变量规则；用户另行明确授权的reveal需求由主任务改契约并测试，不由网络审查偷偷扩权。

## 7. 按优先级实施

1. **先完成问题1–3的验收闭环**：PR已提交实现保留；补真实App授权测试、完整构建、内部端点路径验证。无对应环境时如实保留验收缺口，不能用旁路预热缓存代替。
2. **保留本PR已修的高优先问题**：Q1 ACK deadline、Q2 Docker失败陈旧目标、T1内容确认、T2无后端TLS、B3真实取消。不要在rebase时回退。
3. **立即补Valkey V1/V2**：用户新提出的创建失败/超时，状态可见、有限期限、可重试、失败保留数据。避免“应用正常但平台功能创建一直转圈”。
4. **处理仍在的高影响边界**：Q2后端身份/端口复用、R1 job清理确认；这些是持久化/协议工作，应有故障注入验证。
5. **下一组网络可靠性**：N1 ACME取消、I1安装下载时限、M1 relay unknown/时间戳、N2可取消锁；均可逐项代码化。
6. **其后**：T3版本化证书/GC、T4 header timeout、O1诊断、N3 jitter、M2 IPv6支持矩阵。不要为赶进度放开SSRF、租户iptables或把第三方镜像地址写入应用image字段。

因此，原审查任务已经做过且多数核心修复在PR；但“整体审查全部发现都已修复”不成立。本报告是基于最新main重新核对后的可实施清单。

## 后续实施状态（本 PR）

上述报告按 main 和早期 PR 提交审查，行号不代表当前 diff。后续增加了独立的平台 Preview 与项目自定义域名 DNS Provider/证书状态、变量逐项查看、数据库 Data 页、24 小时预览数据回收及显式恢复、Valkey 初始化失败恢复与分代命名空间。对应设计和验证边界见 API、ARCHITECTURE 和 PROJECT-HTTPS。

报告中的 installer 总时间限制、mesh 观测状态时效、证书文件 GC、agent 重启后的删除事务边界等没有因此自动视为已完成。真实 GitHub App Release 下载仍缺少已授权凭据；真实云 DNS 签发需用户配置 Provider。当前 PR 不等于已部署或所有审计项都关闭。

同时保留远端提交 `f98a988`（PR #4）的 Linux 6.8 standard BuildKit 权限修复和显式 `BERTH_BUILDKIT_GHCR_MIRRORS` 支持。上文 B4 的早期快照边界需据此理解：GHCR 已有独立配置入口，仍不自动继承 Docker hosts.toml；实际华为云节点部署与完整示例构建验收尚未完成。
