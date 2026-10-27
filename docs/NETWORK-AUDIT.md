# Berth 连通性审查与内网优先实现

审查日期：2026-10-27。审查范围为 `26c7600` 之后本轮更新、构建、网络与资源调度修复；文件行号记录审查时的位置，后续修改可能使其移动。本文汇总源码审查、Linux race 回归与 `v0.0.6+fix.4` 生产验收；尚未实测的边界逐项保留。问题 2 的日志样例、安全边界与默认参数详见 [BUILD-OBSERVABILITY.md](BUILD-OBSERVABILITY.md)。

“已确认”表示能由代码或本次回归验证；“待实测”表示需要 Docker/Linux、真实 NAT、防火墙、DNS 或 TLS 环境才能确认实际影响。

## 问题 3：内网优先的契约与本次实现

### 已实现的确定性选择

1. `BERTH_CONFIG_URL`：**该环境所在节点的 Docker bridge 网关监听 > 操作员 `--internal-url` / `BERTH_INTERNAL_URL` > 动态公开面板 URL**。节点本地监听覆盖逻辑未变（`internal/agent/configserver.go:56`）；面板 fallback 选择在 `internal/panel/config/agents.go:89`。
2. 内网地址只接受 HTTPS origin（主机及可选端口），不接受凭据、查询、片段或路径；错误不回显原输入（`internal/panel/config/internal_url.go:14`）。这是操作员信任的地址，不根据 RFC1918、CGNAT、ULA、`RemoteAddr`、`X-Forwarded-For` 或 `X-Forwarded-Host` 自动判断。
3. `cmd/berth-panel/internal_url.go:15` 仅在 **Host authority 精确匹配配置值** 时，让 `/client/v4` 和 `/v1/config` 机器接口避开公网域名重定向。UI、登录和管理接口仍遵守公开域名访问限制。匹配 Host 只是路由条件，不能代替凭据。
4. Config 保持环境 `bcfg_` Bearer 鉴权（`internal/panel/config/public.go:14`），所有文档通过 `Org(token.OrgID)` 读取；CF 公共/内网入口保持 `bat_` 令牌的组织、项目、环境及权限范围（`internal/panel/apitokens/apitokens.go:122`）。两个入口都不依赖 Cookie/Origin 来授予权限，未绕过 CSRF 或 session 规则。
5. 内网选择用于**新建或重新部署的容器和 RunJob**，不修改已运行容器的环境变量。不做网络失败时静默改回公网、HTTP 降级或自动扩大防火墙规则。

### 访问路径及前提

| 场景 | 当前/新增路径 | 必须具备的条件 |
|---|---|---|
| Berth 应用读取 Config | bridge 网关 IP:7300；监听不可用才使用显式内网 HTTPS，再按是否配置选择公开地址 | 自己环境的网桥监听与 `bcfg_`；fallback DNS/TLS/路由可达 |
| Berth 应用使用 KV / Queues / Alarms / CF 兼容 API | KV 为网关:7301；HTTP 能力使用本地配置监听；跨节点 Valkey 经节点 backend 地址 | 本地 gateway、环境 ACL/前缀和节点到 Valkey 的连通性；**面板 Config fallback 不提供本地 KV/Queues 的替代服务** |
| VPC 内外部 CF 生产者/消费者 | 客户端显式把 CF endpoint 设为 `https://panel.internal/client/v4` | 私网 DNS、对应主机名证书和 TLS 监听；项目/环境范围正确的 `bat_`，不能使用应用 `bcfg_` 代替 |
| 面板 ↔ agent gRPC | agent 持续主动连接 `--panel`；安装命令用 `--advertise-grpc` | 固定地址从 agent 可达，mTLS；不会因 `--internal-url` 自动改变已有 gRPC 地址 |
| 跨节点服务、Valkey | 实例 BackendAddr；自动 mesh join 后新容器默认绑定 mesh IP，系统 HAProxy/节点代理拨入 | Headscale ACL、主机隔离规则、后端监听；显式 `--backend-ip` 保持操作员原设置 |
| Queues / Alarms 投递 | 有消费者的节点直接调用其本地后端，Valkey 通过 ACL 用户协调原子 claim | 不经公网入口、不依赖公网证书，消息签名保持；消费者外部 HTTPS 域名不参与这个路径 |

`--internal-url` **不会创建 DNS、Traefik host route、证书或新监听**。推荐使用现有公开面板域名的 split DNS，把同一个 HTTPS 域名在 VPC 中解析到私有入口地址，从而复用已可信证书。若使用新内网域名，必须预先配置 TLS 终止/反向代理，证书覆盖该名字，客户端信任签发 CA；HTTPS IP URL 必须有 IP SAN 证书。`.internal` / 私有 IP 不能靠公网 HTTP-01 自动完成签发。面板本身 `--http` 是明文上游监听，不能把 `https://<ip>:7000` 直接当可用 TLS 入口。

特别注意：`BERTH-ISOLATION` 明确在 tenant bridge 上阻止 mesh `100.64.0.0/10` / `fd7a:115c:a1e0::/48` 直拨，且后端 LAN 范围也可能被阻止（`internal/agent/eastwest/iptables.go:180`, `:191`, `:250`）。不能为了 internal URL 开放全网格。选择能在既有规则内到达的私有 HTTPS ingress，或依赖正常的本地网关。主机级外部 CF 客户端的网络约束与租户容器不同。

### 本次顺带加固的作用域

`capabilities.EnvKV` / `EnvQueues` 之前接受 `projectID` 却只按 `envID` 读取；`prepareRun` 也没有核对 service 与 environment 项目一致。现有可信编排通常给出一致参数，**没有证据证明外部用户能直接利用**，但错误组合可拿到同组织另一项目的能力配置。本次在 `internal/panel/capabilities/agents.go:74`, `:138` 和 `queues.go:54` 增加项目匹配、可选 project label 匹配；跨组织仍返回 not found。对应测试 `scope_test.go:14`、`:38` 覆盖 KV、Queues、普通容器及平台 Valkey 标签。

## 1. 面板 ↔ agent：mTLS、重连、心跳、NAT

**现状（已确认）**：enrollment 固定 CA/leaf SHA256，并验证返回 CA 确实签发握手证书（`internal/agent/enroll.go:45`, `:88`, `:115`）；后续 gRPC 用已存身份和 panel CA（`internal/agent/agent.go:264`）。服务端只允许 enrollment 无客户端证书，Connect/Renew 另校验节点证书/序列号（`internal/panel/agentsrv/server.go:147`, `:279`）。agent 主动连接，NAT 后节点无需开放额外 gRPC 入站。

- **G1，中，已确认配置约束**：`agent.go:268` 一直拨 `cfg.PanelAddr`，mesh join 不自动切换控制通道；`cmd/berth-panel/main.go` 的 `--advertise-grpc` 只决定安装地址。公网 7001 被禁而私网可达时，现有 agent 仍可能重连原公网地址。建议文档明确“初次可达 enrollment 地址”和“后续运维修改 agent --panel”；若做自动切换需单独协议/持久化契约，必须验证新端点同一 panel CA，保留安全回退，不能信任未认证的请求地址。测试：NAT 后 agent 仅出站连接、旧地址 blackhole、切换后 CA 错误拒绝。
- **G2，低，已确认已有保护**：agent 心跳 10s、mesh 检查 60s、重连 1–60s（`internal/agent/config.go:35`）；gRPC keepalive 30s/10s，应用重连使用有抖动退避（`agent.go:298`, `:320`）。服务端 30s idle 后标离线（`agentsrv/server.go:414`），发送流控卡住 20s 强制取消（`agentsrv/registry.go:66`）。保留这些边界；真实半开链路、MTU/代理设备丢 HTTP/2 PING 属于待实测，不可从本地单测宣称已验证。

## 2. Mesh：UDP、DERP、IPv6、诊断

**端口纠正（已确认）**：UDP **41641** 是默认 WireGuard 节点直连监听；UDP **3478** 是 STUN 公网地址/端口探测；**DERP 数据中继通过 HTTPS/TCP 443，3478 不是中继必须条件**。开放 STUN 可帮助直连发现，但不保证对称 NAT/云防火墙组合必然直连。仓库也将 3478 标为 STUN（`internal/panel/dbexternal/dbexternal.go:41`）；DERP 走 TLS passthrough（`cmd/berth-panel/eastwest.go:38`）。依据：[Tailscale 官方端口说明](https://tailscale.com/docs/reference/faq/firewall-ports)。

- **M1，中，已确认**：`internal/agent/mesh/status.go:95` 使用逐 peer 的 `tailscale ping --c=3 --timeout=3s`，只有 IPv4 目标，忽略单次命令错误。超过一次 60s 检查预算时可能仅覆盖部分 peer；worker 主要检查 ingress，不能完整表示所有 worker↔worker Valkey/east-west 路径。`meshnode.go:291` 在 `checked==0` 时保留上次 relayed，节点页可显示陈旧警告或陈旧“直连”。建议增加 last_checked/checked/failed 与 direct/relay/unknown，有限并发、每 peer deadline；整体文案用“至少一条路径经 DERP”，不把“relayed”直接断言成“UDP blocked”。测试：先 DERP 后 direct、零响应、混合路径、多于预算的 peer、worker 间单独 relay。
- **M2，中，已确认能力限制；实际网络待测**：`mesh/status.go:74` 只接受 tailnet IPv4，`internal/panel/mesh/policy.go:109` 丢弃 IPv6-only policy node。不要把它误解为 IPv6 underlay 必定不工作：有 IPv4 tailnet 地址时底层仍可能通过 IPv6 直连。真正 IPv6-only tailnet 不受支持；控制端仅 AAAA 时还要单独验证安装的 gRPC listen/advertise、Headscale TLS 和公网探测。建议先明确支持矩阵并在不支持时快速错误；完整 IPv6 tailnet 涉及 policy `/128`、backend selection、installer IPv6监听契约。测试：IPv4-only、dual stack、IPv6-only underlay + IPv4 overlay、IPv6-only overlay 四种分开。
- **M3，待实测，中**：不同云/对称 NAT/仅允许固定目的端口时，仅放行两台固定 IP 的 41641 不一定覆盖 NAT 重映射后的端口。测试需记录双方 `tailscale netcheck`、ping 的最终直连结果和实际地址/端口，不用 `CurAddr` 单独下结论；不能通过宽放 tenant iptables 解决。

## 3. Traefik、证书、域名切换、门禁、多入口

**现状（已确认）**：动态配置暂存于 `.staging` 再原子 rename（`internal/agent/traefik/traefik.go:46`, `:148`），证书 key 0600，服务端保存密钥为 sealed ciphertext（`internal/panel/certs/manager.go:352`）；每个入口节点经 mTLS 收到解密后的证书（`internal/panel/routing/refresher.go:701`）。远端入口访问控制面板使用 mesh/private backend（`:181`），同时 ACME 路由优先于 HTTP→HTTPS 重定向（`routing/render.go:300`）。门禁组件不可用时指向 fail-closed 后端或空服务（`traefik.go:39`, `render.go:381`），不直接绕到用户应用。

- **T1，高，已确认且已修复**：`traefik.Writer.confirm` 原先只检查服务名称存在（`traefik.go:179`, `:208`），名称由 svc/env 固定生成（`routing/render.go:350`）。已有服务换后端、换路由或换证书时，旧配置的同名服务即可使新版本假确认，部署随后可能停旧实例；只有 edge 或无服务时 expect 为空更会立即成功。现在渲染器加入覆盖 YAML、证书 PEM、edge table 的 SHA256 标记，并纳入 ExpectServices，旧服务名不能确认新内容。新增旧配置不确认回归及真实 Traefik Docker marker 验证。证书加载还应由真实 TLS 握手确认，marker 不能单独证明证书链有效。
- **T2，中，已确认原子性限制；影响待测**：证书与 key 是两个分别原子的文件更新（`traefik.go:128`, `:131`），旧证书文件在配置写入后、确认前清理（`:154`）。守护进程重启或加载失败时会存在证书对/旧配置引用的短暂窗口。建议使用版本化证书文件或目录，配置整体切到新版本后再在确认成功时 GC；错误时保留上个有效集合。测试：在 cert/key 写入中间中断、Traefik API不可达、回滚/重启。
- **T3，中，已确认条件**：HTTP-01 必须让公网 CA 到达域名 TCP80，并转发 challenge 到 panel；DNS-01 使用 Cloudflare token（`certs/lego.go:215` 后的 provider 配置）。内网域名/仅内网入口无法通过公网 HTTP-01。多入口任一对外 A/AAAA 路径都要能正确返回 challenge，否则出现间歇签发失败。建议文档按 HTTP-01/DNS-01/自有内部 CA 分开说明，域名切换不先断旧入口；测试多 A/AAAA 的单个入口故障、过期证书续期与 Headscale 专用 SNI 不冲突。
- **T4，中，已确认/待测**：edge HTTP transport 有5s dial和健康检查，但无统一响应头超时（`internal/agent/edge/edge.go:112`）；用于 WebSocket/SSE 的长期连接不能粗暴设置短总超时。慢租户上游可长期占住普通请求。建议按流式/普通请求区分 header timeout、并发/连接预算，并验证 gate token 失效、panel离线、上游黑洞仍 fail closed。现有保护未发现鉴权绕过。

## 4. 出站访问与代理

| 通道/证据 | 现状与触发条件 | 风险/建议/验证 |
|---|---|---|
| Git `internal/gitsrc/clone.go:439`、`:465`，`observe.go:15` | go-git；每个实际拨号执行 netguard；刻意 `Proxy=nil`；本轮已有2min stall监测、阶段/节流日志 | 中：只能通过 HTTP_PROXY 出网的机房仍失败，Docker代理不会替 git 配置。不要直接启用任意代理以绕过目标地址检查；优先受控git mirror或另行设计操作员固定egress proxy且代理侧同样执行SSRF策略。测试DNS重绑定、私网禁止/显式允许、代理env不会绕过策略、下载停滞/取消。 |
| Docker pull / private registry `internal/panel/deploy/orchestrator.go:85`, `run.go:667`, `internal/agent/meshnode.go:170` | 由 Docker daemon 拉镜像；15min编排pull预算；私有registry认证通过RPC，registry CA写入daemon trust；代理与镜像加速属于daemon配置 | 中：403镜像加速器不是网络必通保证；Docker daemon mirror不等于BuildKit mirror，也不等于mise mirror。验证匿名/私有认证、429/403、manifest与blob下载、跨节点registry TLS/mesh；UI/日志应区分拒绝、DNS、TCP、TLS和超时，不暴露auth。 |
| Mise `internal/agent/build/release_download.go:27`, `:69`, `:164`，`railpack.go:402`, `:470` | 仅固定公开mise资产可以由操作员 `BERTH_GITHUB_RELEASE_MIRROR` 重写；HTTPS-only、无CookieJar，redirect去Authorization/Cookie/Referer；archive及binary双SHA固定 | 低：保留强制hash校验和脱敏；租户构建变量不能修改mirror。测试签名跳转、http降级、checksum错误原文件保留、停滞。不要把这个配置当通用GitHub私有下载代理。 |
| S3 `internal/agent/backup/backup.go:184`, `:194`, `:240` | 30s拨号、整体backup预算；端点预检+每次实际拨号检查；`Proxy=nil` | 中：私网S3默认阻止，只有操作员 AllowPrivateDials opt-in；即使允许私网，metadata/loopback/host/docker桥/其他节点后端仍拦截（netguard.go:159）。internal-url不得改变它。测试私网S3成功与跨租户后端、metadata、DNS切换仍拒绝。 |
| GitHub App/API/webhook `internal/panel/github/app.go:149`, `webhook.go:155`, `:193` | 默认API30s，默认transport遵循操作员代理；webhook事件后台处理2min deadline | 中：公网GitHub webhook需要回调URL从GitHub可达，内部面板URL不能自动替代公开回调。更新凭据只选平台组织内匹配目标仓库的安装，校验绑定与权限；多匹配须管理员选择。详见 U1/U2。 |
| npm / Release `internal/panel/updates/client.go:83`, `:261` | npm公开dist-tags匿名访问；Release优先使用显式凭据，无显式凭据时才使用符合条件的 GitHub App；异域redirect剥Authorization/Cookie | 低：GitHub token不传给npm；显式凭据失败不切换其他来源，安装token失效可刷新后重试一次。校验和、minisign及未签名发布的接受开关保持原约束；安全错误不暴露签名URL。详见 U1/U2。 |
| 公网IP探测 `internal/agent/publicip.go:166` | 固定metadata地址、无代理、禁止redirect、1s dial/2sheader、上层3s预算 | 低：这是主机受信代码的有限metadata访问，不向租户开放；不能把此例外加进通用netguard。无metadata/无公网IP时不应反复刷日志，IPv6/私网选择仍需对应环境实测。 |

## 5. 安装器与最小端口

**现状（已确认）**：主安装器 token顺序为文件 > GITHUB_TOKEN > root gh > sudo原用户gh（`scripts/install.sh:788`），0600 header文件避免token进argv；`--from-dir`可离线安装。端口冲突检查只检测本地TCP监听（`:707`），并不能证明云安全组或外部路由可达。无公网IP时取默认路由私网地址，最后回退loopback（`:744`–`:781`）。首次7000初始化警告明确（`:1393`），新增节点要求可达7001（`:1416`）。

- **I1，中，已确认**：安装器主路径 GitHub、Docker installer、gVisor curl 多数没有 `--connect-timeout` / `--max-time` / low-speed限制（`scripts/install.sh:736`, `:821`, `:900`; `internal/panel/install/gvisor.sh:36`, `:58`；节点下载 `install.sh.tmpl:104`）。黑洞路由或响应无限慢可使安装长时间静默。建议共用curl helper：连接15s、元数据请求60s、asset按大小/总体10min + 60s低速失败，有限重试且仅GET；保留HTTPS限制和header文件。测试使用挂起HTTP fixture、慢速下载、SIGTERM清理与凭据不回显。
- **I2，中，已确认文档缺口**：成功提示没有完整解释mesh 3478/41641及private-only安装（`scripts/install.sh:1416`）。建议按角色打印：入口80/443；panel gRPC7001只给节点；7000只初始化/受信上游；STUN3478/udp到自建DERP节点；41641/udp节点间直连；无需公开7300/7301、Docker、私有registry admin接口。不要自动放宽用户云防火墙。测试脚本文案与`--no-traefik`/单机无mesh分支。
- **I3，低，已确认已有退路**：gVisor注册优先reload并检查（`gvisor.sh:116`），需要restart才确认运行中容器影响；bridge DNS+HTTP smoke失败会禁用runtime注册，保留runc并明确警告（`:142`, `:174`, `:226`）。既有自定义daemon字段保留、shim-v2冲突明确拒绝。不要把“安装完成”描述为“gVisor已生效”，应依据GV_READY/实际runtime；真实旧Docker版本reload不支持属待测。

## 6. 超时、重试、无限等待与本轮修复

- **Q1，高，已确认并已修复**：旧 `internal/agent/configsrv/dispatch.go` 在调用消费者前创建15s settlement context；消费者可允许30s甚至更久，响应成功后ACK已经超时，消息会重复投递。现在 undecryptable 的处理和正常投递结束分别获得独立15s预算（现`:303`, `:340`）；回归 `dispatch_deadline_test.go:37` 通过真实HTTP调用和伪Valkey ACK验证截止时间从响应后开始。消费者超时与签名/lease语义不变。
- **Q2，高潜在影响；陈旧续期已确认并最小修复**：旧 `dispatch.localBackends` 在Docker列举错误时使用旧端口并刷新缓存时间，可能无限沿用。若容器删除后端口被另一环境重用，可能误投递明文payload；**实际端口重用攻击场景尚未在线验证**。现 `dispatch.go:186` 在错误时清缓存、返回无可投递后端，等待Docker恢复。测试`:77`覆盖陈旧地址拒绝、重复错误和恢复。正常3s缓存仍有端口重用时间窗；彻底解决要把containerID/生命周期绑定到投递目标并在host拨号前校验，属于单独接口变更。
- **N1，中，已确认**：`internal/panel/certs/lego.go:281`, `:310` 因lego没有context接口，超时返回后仍在后台跑order/ARI；HTTP每请求2min只能限制单次请求，不能证明整个订单goroutine及时退出，`clients()`初始化还发生在select ctx之前。建议给每次order构造注入根ctx的transport/roundtripper，所有请求关联deadline；或者隔离worker进程、取消时终止，等待退出后再释放order并发。测试吊起CA、DNS provider等待、取消后活跃goroutine/连接不持续增长；避免把有限HTTP超时误报成全流程可取消。
- **N2，中，已确认等待预算不统一**：mesh检查串行peer总预算；安装curl缺界限；Traefik apply的mutex等待不可ctx取消。其他关键路径已有有限预算：gRPC send20s、reconnect grace；Config longpoll60s、listener写90s；Valkey拨号5s/命令context；Invoke自身timeout；Docker pull15min；route2min+确认最多10min；mise总体5min/stall60s。建议只对网络操作重试，幂等写/消息投递不能盲重试；操作取消等待锁使用context-aware semaphore。测试并发取消、黑洞header/body、timer/goroutine清理。
- **N3，低/中，已确认**：queue poll 200ms–1s指数间隔没有jitter（`dispatch.go:27`, `:158`），mesh定时60s、路由重试一次也无延迟（`routing/refresher.go:624`）；很多节点同启时可能齐发。建议给周期/网络失败重试加有界jitter，不改变消息调度到期时间或扩大poll速率；多节点共享故障压测才能量化影响。

## 7. 可观测性

- **O1，中，已确认**：queue tick/claim/settle/消费者列举错误只用 Debug（`configsrv/dispatch.go:148`, `:187`, `:218`, `:355`, `:367`）；默认日志下用户可能只见队列停滞，不见原因。建议按(environment, queue, error-class)节流Warn，例如首次及每60s，恢复时Info；只记环境/队列ID、状态分类/耗时，**不记录payload、签名、Valkey URL/密码或原始HTTP请求**。回归同时验证日志不泄密和重复错误限频。
- **O2，中，已确认**：config fallback注入与Config push失败主要后台Warn，应用启动不失败（`panel/config/agents.go:64`, `:80`）；node API已有 config Status 但不会说明某个应用当前实际使用的是bridge/internal/public。建议在部署日志记录来源枚举（`node_gateway/internal/public`），不记录token/完整带参数URL；节点页区分监听正常、cache未同步、上游不可达。无需因单次push变慢强制失败，但要让用户看见降级。
- **O3，中，部分已修复**：Traefik假确认由 T1 的内容标记修复。relay单bool仍可能来自陈旧或部分检查，把“未验证”显示为“已正常”；M1 所述 unknown/last_checked/逐 peer 状态仍需proto/core/API契约与回归，不能只改提示文案。
- **O4，低，已确认已有保护**：部署日志已有Docker pull/health进度，本轮Git/mise/plan wait统一通过lineWriter脱敏；git错误不暴露原始可unwrap的带token URL，mise mirror错误也不暴露签名URL。最终日志样例与默认值见 [BUILD-OBSERVABILITY.md](BUILD-OBSERVABILITY.md)；这些保护不等于所有网络断点均已完成真实环境验收。

## 8. 构建器宿主执行与镜像边界

- **B1，高，源码确认且已修复**：Railpack v0.43.0 的 `railpack.json.packages` / `RAILPACK_PACKAGES` 原可把任意工具键传入宿主 `mise latest/ls-remote`，插件列版本操作可执行 asdf/vfox 脚本。上游只给 `mise list` 设置 `MISE_SAFE=1`；latest/ls-remote 使用不继承 worker 环境的显式环境，并设置 `MISE_NO_CONFIG=1`，因此不能只依靠环境变量或系统配置宣称安全。现在 `internal/agent/build/railpack_safety.go` 在主流程及 worker 内校验工具允许集、普通版本约束、JSONC/JSON5 配置、环境变量、mise 插件/alias/可执行选项及版本文件；自定义 backend 或插件需改用 Dockerfile。`plan_worker.go` 仅继承固定 PATH/LANG，宿主 GitHub token 与 loader 变量不进入 worker。**独立进程提供取消边界；输入限制不是 OS sandbox。**
- **B2，高潜在影响，已增加阻断**：历史非空 `/tmp/railpack/mise/data/plugins` 可覆盖内置工具短名。规划前现拒绝非空、不可读取或符号链接形式的 data/plugins 路径，提示管理员检查，既不执行也不自动删除；正常 installs/downloads/cache 不受影响。该检查不能恢复已经受入侵主机的信任。回归覆盖拒绝、不删除及正常缓存兼容。
- **B3，中，初始连接约束已修复；redirect限制仍存在**：BuildKit 对 localhost 默认尝试 HTTP，只将管理员 HTTPS mirror URL 转成 host 字符串会丢失原协议约束。`internal/agent/build/registry_mirrors.go:44`–`:72` 现为每个 mirror authority 与 docker.io 显式设置 `http=false`，保持正常 TLS 验证，不开启 insecure。**所用 BuildKit/containerd resolver 的 redirect 处理仍不禁止 HTTPS→HTTP 降级**，不能把它描述为 mise 公开资产下载器的全链路 HTTPS 保证。镜像源必须由管理员信任配置，租户构建变量不能修改，配置中不传 registry 凭据。若要求所有跳转均为 HTTPS，需要进一步更改 resolver 或部署能强制此策略的镜像入口。

构建兼容回归覆盖普通 Node/Bun semver/lts、完整 Corepack SHA512/224 固定串、版本文件 BOM/注释和纯 `{version=...}` mise 表；JSON/JSONC/JSON5、自定义 config、env、插件/alias/template/inline options 均有拒绝用例。`22 # comment` 与 `22#tag` 按上游不同语义处理。没有以单测宣称所有语言工具或真实网络版本查询均已验收。

## 本地验证与未覆盖范围

已通过 `-race`：

- `./internal/panel/config`（含internal URL语法、容器/job优先级、跨组织Config读取、私网来源/Origin/XFF不能代替token）。
- `./cmd/berth-panel`（精确authority机器API豁免，UI/login约束，真Config/CF handler缺token拒绝）。
- `./internal/panel/apitokens`。
- `./internal/panel/routing`、`./internal/agent/traefik`、`./internal/panel/deploy -run TestSQLiteStore`（内容确认、独立证书分发及真实业务路由断言）。
- `./internal/panel/capabilities`（含新增跨项目、跨组织回归）。
- `./internal/agent/configsrv -run 'TestDeliverySettlementBudgetStartsAfterConsumerResponse|TestQueueBackendsFailClosedWhenDockerCannotVerifyOwnership|TestSettle'`。
- `./internal/gitsrc`、`./internal/agent/build`、`./cmd/berth-agent`；最后安全解析及插件缓存修复后的 build 包 race 通过（3.864s）。

完整configsrv包在 Mac 出现4项既有失败：TestKVProxy、TestKVHTTP、TestServerIsolation、TestServerLongPollAndOffline；输出集中在127.0.0.2监听/请求超时，没有在 Mac 上增加 loopback alias。这四项连同另外两项平台监听失败均已在 Linux 原断言下通过；全仓 race 与最终增量回归结果见文末。真实Valkey集成依赖`BERTH_TEST_VALKEY`；未连接共享Redis/Valkey，没有flush任何实例。

Linux 上独立 Traefik Docker 测试已通过（0.85s）：使用缓存镜像、独立容器及本机端口，验证无应用后端时可信 TLS/SAN、HTTP 404 及新内容 marker；测试资源已清理。该测试没有替换正在服务的 Traefik，不能代替用户域名发布后的验收。

尚未验证：内部DNS/TLS新端点可达性、客户端信任根、真实租户bridge fallback、IPv6-only/对称NAT、多入口ACME、真实S3/代理机房及完整项目构建。现有镜像范围测速不能代替这些验收。控制面板与两个节点已部署 `v0.0.6+fix.4`，真实 Git/规划、BuildKit 镜像拉取阶段反馈与主动取消已验证；不能据此声称整个项目构建成功。

## Contract changes requested 与优先级

1. 问题1更新凭据与问题2构建反馈已实现，相关边界见 U1/U2、B1–B3 与 BUILD-OBSERVABILITY.md；问题3内网优先无需proto/core/store变更。
2. 本轮优先修：Q1确认预算（已修）、Q2错误续期旧后端（已修）、T1路由内容假确认（已修并完成真实 Traefik 测试）。
3. 文档契约：API/Architecture/Platform-services注明gateway > internal HTTPS > public；Config `bcfg_`与CF `bat_`区别；不自动创建private listener/DNS/TLS；新容器生效；mesh防火墙仍限制tenant直拨。操作员通过 `--internal-url` 或 `BERTH_INTERNAL_URL` 提供地址，安装参数传递不改变这些边界。
4. 后续高价值：N1 ACME真实取消、I1安装curl时限、M1 relay unknown/last_checked以及逐pair语义、Q2 containerID目标绑定，以及 R2 的 job 资源释放确认。M1/Q2若改消息字段需同步proto/core与兼容测试。
5. 次级：T2版本化证书GC、M2 IPv6支持矩阵、O1/O2节流诊断、N3重试抖动。每项都应独立验收，不能为实现“内网自动识别”放宽SSRF/metadata/tenant隔离。

## 本轮整合发现与变更

- **U1，中，已确认且已修复**：`internal/panel/updates/manager.go`、`github/updates.go` 原更新客户端只读显式 token。现在平台组织唯一匹配安装可自动使用单仓库 Contents:read token，多匹配须管理员选择，显式 token 失败不借其他凭据，解绑/权限变化及缓存失效竞态均覆盖回归。签名验证和跨主机重定向去 Authorization 保留。更新 UI 明确显示错误和凭据来源。
- **U2，中，已确认且已修复**：`internal/panel/updates/client.go` 原 HTTP 错误可能包含私有资产签名 URL；当前只返回安全的网络错误分类和 HTTP 状态。真实 302 到不可达带签名查询 URL 的回归确认 URL/token 不外露。
- **C1，高，生产已确认且代码已修复**：`internal/panel/routing/render.go` 原只加载有运行后端的域名证书，导致构建中服务虽然数据库 `issued`，HTTPS 却返回 TRAEFIK DEFAULT CERT。两个 demo-docs 域名均复现，panel/VaultS3 正常。现在已配置合法域名的有效证书独立分发，无后端可 HTTP 404，但 TLS 使用正式证书。使用服务器缓存的同一 Traefik 镜像，独立本机端口容器测试已通过：可信 TLS、404、内容 marker；测试资源已清理。
- **R1，中，已确认且已修复**：`internal/panel/quota/quota.go` 原把 CPU hard limit 与物理 CPU 容量比较，低负载服务也耗尽配置额度。本轮新增 `Resources.cpu_request_milli`，预留与限额分离；继承物理额度按 requests，显式管理员限额仍按 limits。跨组织调度预留账本、并发写入转移、recreate 旧实例 credit、共享卷同节点合并容量均有 race 回归；实例存储不可变资源快照。内存额度保留原语义。
- **R2，中，已确认残留限制，尚未修复**：predeploy job 在 `internal/panel/deploy/jobs.go` 的调用返回时释放内存中的调度预留；取消/超时后的 RemoveJob 是异步请求，未等待容器确已停止。`internal/agent/docker/job.go` 对 stop/remove 的部分错误未传播，job 又不属于持久化 live instance 资源快照。Docker故障或节点断连时，残留job可能继续运行而其CPU预留已释放；重连清理只能提供后续回收，不能证明释放时资源已空闲。需将job预留持久化，停止/删除确认前保守计入占用，并覆盖取消、Docker错误与断线恢复。构建 slots 与 R1 的服务实例账本没有消除这个边界。

### 已落地的 Contract changes requested

- `core.Resources.cpu_request_milli` 与 `CPURequest()`；`core.Instance.resources` 可空快照，SQLite migration 0027。
- `RunContainer.cpu_request_milli = 19`，旧节点忽略权重但保留 hard cap，新节点以 CPU shares 实现相对权重。
- Update settings 增加 app_installation_id / app_repo_id，SQLite migration 0026；新增管理员候选安装 API 与来源元数据。
- Config 的显式 internal HTTPS origin、构建 concurrency 参数、内部规划 worker、日志/停滞默认值已写入 API/Architecture。
- 后续协议请求仍包括 mesh 诊断 unknown/last_checked/逐 peer 状态、队列投递目标 containerID 绑定；本轮不把这些未落地建议描述成已修复。

生产镜像测速：同一公开 BuildKit blob 的 512 KiB 范围请求（带 Docker namespace），当前节点上 docker.1panel.live 约293 KiB/s，docker.m.daocloud.io 约176 KiB/s，docker.1ms.run 约179 KiB/s。仅代表该次样本，不保证长期速度；保留现有已配置来源，没有据此添加新的第三方，也没有手工预置应用构建缓存。

## Linux 与生产验收记录（2026-10-27）

- Linux 全仓 race：63 个包通过，6 个包无测试；1,711 项测试及子测试通过，19 项原有可选集成跳过，无失败/竞态。验证进程使用非 root 用户、独立网络命名空间、禁用 Docker socket、离线依赖及内存/CPU 上限。Mac 的六项平台监听失败在 Linux 原断言下通过，没有新增 skip。
- 全仓测试快照之后的最终 Docker 进度修正另做 Linux build 包 race 回归：133 项测试及子测试通过，无跳过、失败或竞态。
- 控制面板与两个节点已上线 `v0.0.6+fix.4`，两节点在线且无警告。两个 demo-docs 域名均返回系统信任的 Let’s Encrypt 证书（有效至 2027-01-25）；无运行后端时 HTTP 为 404。面板与 VaultS3 HTTPS 为 200。
- CPU 配置额度已实际切换为 requests；初始三个服务合计 300m 请求、2500m 上限，可调度 CPU 为 3600m。配置占用不等同实时使用率；用户后续新增服务会改变这些合计。
- 更新查询识别当前热修补版本与 v0.0.6 等价，不再显示降级。平台组织目前仅绑定 virgoone 用户安装，没有覆盖 evumi/berth 的安装候选；线上安装令牌下载 Release 的验收仍缺少相应授权绑定，未擅自添加 PAT 或扩大权限。
- 真实 BuildKit 拉取证明 Docker API 静默时后台仍可能下载，因此未观察到字节之前只使用总超时；不能以无进度消息证明网络停滞。rootless 镜像完成拉取后正常 fallback，标准镜像输出真实下载字节/速率；诊断部署主动取消，完整示例项目构建尚未完成。
- 两台节点的 `/etc/docker/certs.d/ghcr.io/hosts.toml` 已配置 NJU pull-only 镜像，保留官方解析和 TLS 验证，无需重启 Docker。使用 containerd v2.4.2 的公开 resolver 读取真实配置，在两节点均观察到官方 HEAD/认证及 NJU GET，manifest SHA256 与官方 descriptor 一致；该工具只读 HTTP，不写镜像缓存，也不是 Docker 29.1.3 内置 containerd v2.2.0 的完整 daemon pull 验收。同层 512 KiB 采样为 NJU 约266 KiB/s、官方约34 KiB/s，不保证持续吞吐。未重新部署 libSQL；独立 BuildKit 的 GHCR 下载不继承该配置。
