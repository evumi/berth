# 轻量 PaaS 评估

> 目标：Coolify / Dokploy 的轻量版。要支持多服务器、自动负载均衡、Traefik 加自动 HTTPS、所有类型都不停机部署、PR 预览、多组织隔离、日志。界面说人话，配置少。
> 本文只做调研和方案，还没写代码。事实截至 2026-10-26，都附了来源。【不确定】表示只有单一来源，或者还没实测。

## 0. 结论

1. **值得做，现有产品有明确的空白：**
   - **Compose 不停机目前没人做到。** Coolify 文档原话是 "Rolling updates are not supported for Docker Compose applications"。Dokploy 的 Compose 必须切到 Stack 模式才能先起新再停旧，而 Stack 模式不支持 `build`。我们统一做"新容器健康检查通过后再切流量"，单容器和 Compose 一样处理。
   - **控制面太重。** 实测空闲时，Coolify 主进程 395–455 MiB，Dokploy 主进程 774 MiB【单一来源】。用 Go 写控制面、前端打成静态文件，压到 50–100 MB 是现实的。
   - **安全问题是结构性的。** Dokploy 有 60 条安全公告，约 39 条是命令注入，约 14 条是跨组织越权。Coolify 有 70 条，2026 年集中出了一批跨团队越权。根因都是两类：拼 shell 字符串；只校验主资源，不校验关联资源。这两点从架构上就能避开。
2. **没有现成项目能直接用，最接近的是 Uncloud。** 它是 Go 写的，Apache-2.0，5.6k star。节点层做得很好：多机组网、Compose 滚动更新、多机共享证书存储。但它没有 Web UI、Git 构建、PR 预览和多组织。适合拿来参考节点层的设计，不适合当底座。
3. **后端用 Go（已定），不用 gnet。** gnet 是传输层的事件循环框架，HTTP 要自己实现，TLS 还没做。它适合网关、推送这类海量连接的场景，PaaS 控制面用不上。Go 的生态正好覆盖需要的组件：BuildKit 客户端、compose-go、moby client、lego 都是 Go 原生的。Rust 基本没有能用的 BuildKit 客户端。
4. **入口用 Traefik，但证书由控制面统一签发。** Traefik 官方文档写明，开源版多实例运行时，无法保证 ACME 质询落到正确的实例上。所以有多个入口节点时，不让每个 Traefik 各自签证书，而是控制面用 lego 签好后下发给所有入口节点。
5. **前端用 TanStack Start 的 SPA 模式。** 它 10/13 刚发布 1.0 稳定版。SPA 模式构建出静态文件，打进 Go 二进制，生产环境不跑 Node。
6. **工作量**（一人加 AI 辅助的粗估）：
   - MVP：3–4 周；
   - 多服务器和预览：再 3–4 周；
   - 团队、模板、备份、监控：再 3–4 周。

---

## 1. 已定的事项（2026-10-26）

1. 多组织强隔离。环境变量和数据库只在所属项目内可见、可用。
2. 后端用 Go。
3. 先在本地开发，暂不建远程仓库。
4. 只接 GitHub。
5. 预览环境不建数据库，只支持给预览环境单独设变量。
6. 要不要数据库，部署项目时再决定。数据库是项目里的一个可选服务。
7. 节点内网用 Headscale：自建协调服务器，节点装 Tailscale 客户端，中继也自建。UDP 被挡时走 HTTPS 443。普通节点不用开入站端口，但必须有 TUN 设备。

---

## 2. 同类项目对比

| 项目 | 语言 / 控制面 | 多节点 | 不停机 | PR 预览 | 多组织 | 许可 | 状态 |
|---|---|---|---|---|---|---|---|
| Coolify | PHP + Postgres + Redis + Soketi | SSH 到各服务器 | 只支持单容器；Compose 和 PR 预览不支持 | 有 | Teams | Apache-2.0 | 64k star，活跃 |
| Dokploy | Next.js + Postgres（v0.29.9 起去掉了 Redis） | Docker Swarm | 只支持 Application；Compose 要用 Stack 模式，且不能 build | 有 | Organization | Apache-2.0，部分功能是专有许可 | 38k star，活跃 |
| CapRover | Node，配置存在文件里 | Swarm | 靠 Swarm 的滚动更新 | 无 | 无 | Apache-2.0 | 15k star |
| Dokku | Bash + Go 插件 | 默认单机 | 有（CHECKS） | 只有社区插件 | 无 | MIT | 32k star |
| Kamal + kamal-proxy | Ruby CLI + Go 写的 proxy | SSH 推送；跨主机要外部负载均衡 | 有 | 无 | 无 | MIT | 活跃 |
| Uncloud | Go + Corrosion（分布式 SQLite），没有中心控制面 | 自研 WireGuard mesh | Compose 滚动更新 | 无 | 无 | Apache-2.0 | 5.6k star，0.x，主要靠作者一人 |
| Haloy | Go，每台服务器各自管理 | 可以部署到多台，没有调度 | 滚动 + 健康检查 | README 提到 | 无 | MIT | beta |
| Kubero / Canine | 跑在 K8s 上 | K8s | K8s | 有 | 有 | GPL-3.0 / Apache-2.0 | 要先有 K8s，太重 |
| Easypanel / Cloudron | 闭源或商业 | — | — | — | — | 商业 | 不考虑 |
| Railway | 不能自托管 | — | — | — | — | — | 不考虑 |

**控制面空闲内存实测**（2 vCPU / 4 GB 虚拟机）【单一来源：dev.to，2026-10-18】

| 组件 | Coolify 4.4.6 | Dokploy 0.30.8 |
|---|---|---|
| 主应用 | 395–455 MiB | 774 MiB |
| Postgres | 34–38 MiB | 41 MiB |
| Traefik | 16 MiB | 16 MiB |
| 整机已用（裸系统 388 MB） | 1,193 MB | 1,381 MB |

内存大头都是 PHP 或 Node 主进程。Go 写的 Traefik 只有 16 MiB，Coolify 的 Go agent 只有 4.5 MiB。Dokploy 维护者自己也说主容器"通常 400–800 MB"。两家官方最低配置都是 2 GB 内存。

---

## 3. 架构

```
                 ┌──────────────── 控制面（任意一台）────────────────┐
 浏览器 ──HTTPS──▶ Traefik ─┬─▶ panel（Go 二进制：API + 内嵌前端 + SQLite）
                 │          └─▶ Headscale + 内置 DERP 中继（按域名转发）
                 └───────────────────────┬──────────────────────────┘
                                         │ gRPC + mTLS（agent 主动连回 panel）
             ┌───────────────────────────┼───────────────────────────┐
          节点 A（入口）               节点 B                      节点 C
  agent + Traefik + 应用容器       agent + 应用容器             agent + 应用容器
             └── 节点内网 100.64.0.0/10（Tailscale 客户端：能直连走 UDP，不通走 DERP 443）──┘
```

**panel（控制面）**
- 一个 Go 二进制，包含 API、前端、调度、部署编排、路由和证书管理。
- 数据存在 SQLite（WAL 模式）。以后需要高可用再换 Postgres。

**agent（节点）**
- 一个小 Go 二进制，负责：
  - 调本机 Docker API；
  - 跑一次性的 BuildKit 构建；
  - 上报容器状态、日志和资源；
  - 写本机 Traefik 的配置；
  - 用一次性 key 让本机加入内网。
- agent 主动连回 panel，节点不用开入站端口，NAT 后面的机器也能加入。

**加节点**
- panel 给出一行命令，在新机器上执行。
- 新机器自动出现在节点列表里，并加入内网。

**节点内网（Headscale）**

Headscale 是 BSD-3，最新稳定版 v0.29.6（10/24），维护活跃。它只管一个内网，不是多租户产品，所以组织隔离仍由我们在容器网络层做。它在这里只负责把服务器连起来，用节点标签区分 control、worker、derp。

- **部署**：Headscale 用二进制加 systemd 跑在 panel 那台机器上，官方不正式支持 Docker 部署。数据用 SQLite，每天备份，升级前再备份一次。
- **端口**（只有控制面这台需要开）：
  - TCP 443：Traefik 按域名分流。Headscale 控制协议用 `mesh.example.com`。DERP 用独立域名 `derp.example.com`，在 Traefik 上配 TCP 的 SNI 直通（`tls.passthrough`），证书由 Headscale 自己签。原因是 DERP 不是普通 HTTPS，官方和社区都要求 DERP 服务器自己持有证书。
  - UDP 3478（STUN）：控制面这台要对公网开。STUN 不能走代理，没有它打洞成功率会下降，但走 443 中继仍然可用。
  - 普通节点不需要开任何入站端口。能直连时走 UDP 41641，被挡就自动改走 443 中继。
- **中继至少两个**：Headscale 内置的 DERP 没做性能优化。只有一个就是单点。所以再加一台独立的 derper 作为第二个中继。
- **节点必须有 TUN 设备**：
  - 有 TUN、没有 WireGuard 内核模块：会自动用用户态 WireGuard，功能正常，只是 CPU 稍高。
  - 连 TUN 都没有：Tailscale 只能退化成代理模式，Traefik 访问不到别的节点上的容器。
  - 所以安装时检查 `/dev/net/tun`，没有就直接报错并说明原因。
- **加节点**：panel 通过 REST API 签一次性、短期、带 `tag:worker` 的预授权 key，agent 执行 `tailscale up --authkey`。
- **访问策略**：
  - Headscale 设成 `policy.mode: database`，panel 通过 API 写策略。
  - 策略规定只有入口节点能访问各节点上的应用端口。
  - 不把容器或预览环境注册成节点，只注册服务器，规模在几十到几百台以内，Headscale 能轻松撑住。
- **健康和告警**：
  - 用 API 返回的 online、last_seen 判断节点在不在线。
  - agent 用 `tailscale status --json` 判断本机是直连还是走中继。
  - 跨节点的业务流量不能长期走中继（是 TCP 包 UDP，吞吐低）。长期走中继的节点要告警，并提示放行 UDP 41641。
- **版本**：
  - Headscale 和 tailscaled 锁定一组经过验证的版本，由 panel 统一升级。
  - Headscale 每次只能升一个小版本，不能跳。
  - 只用 REST API：0.30 会删掉 gRPC，并改 API 错误格式。调用封装在一层里。
- **流量和节点信息都不经过 Tailscale 官方。**

**入口和负载均衡（Traefik）**
- 路由由 panel 生成，agent 写进本机 Traefik 的 file provider。写法是先写临时文件再 rename，避免 Traefik 读到写了一半的文件导致中断。
- Traefik 的自定义证书只能通过 file provider 下发，所以路由也统一走 file provider。
- 后端地址是各节点的内网 IP 加端口。蓝绿和金丝雀用 Traefik 的 `weighted` 服务，配合主动健康检查。
- 有多个入口节点时，用 DNS 多条 A 记录或云厂商的负载均衡指向它们。

**证书（控制面统一签发）**
- panel 用 lego 签证书，签好后下发给所有入口节点。
- **自定义域名**：走 HTTP-01。所有入口节点都把 `/.well-known/acme-challenge/` 转给 panel 应答，质询落到哪台都能答上。
- **预览环境**：用通配符证书，走 DNS-01，先支持 Cloudflare。每个组织一张 `*.<组织>.preview.example.com`，覆盖该组织所有 PR。
- **续期**：要支持 ARI。用 ARI 续期不受速率限制。Let's Encrypt 的证书有效期在缩短：2027-02 起 64 天，2028-02 起 45 天。
- **没有域名的应用**：自动分配 `<应用>.<服务器IP>.sslip.io`。

---

## 4. 功能和做法

### 4.1 能部署什么

| 类型 | 做法 |
|---|---|
| GitHub 仓库，有 Dockerfile | BuildKit 构建 |
| GitHub 仓库，没有 Dockerfile | Railpack 自动识别 Node、Python、Go、Java、PHP、Ruby、Rust、静态站等，走它的 BuildKit frontend |
| 现成镜像 | 直接拉取 |
| Docker Compose | 用 compose-go 解析，不调用 `docker compose up`，由自己的调度器展开每个服务 |
| 开源应用模板 | 模板就是 compose 文件加一份说明，一键部署 |
| 数据库（Postgres / MySQL / Redis / MongoDB） | 部署项目时选择要不要加。加了就是项目内的一个服务，只在项目内可用，可以定时备份到 S3 |

Railpack 是 Railway 出品，Go 写的，MIT 许可，v0.43.0（10/19），很活跃。它的前身 Nixpacks 已进入维护模式。Dokploy 和 Coolify 都已接入 Railpack。

### 4.2 不停机部署（核心）

所有类型都走同一个流程：

1. 构建或拉取新镜像。
2. 按副本数启动新容器。名字带版本号，旧容器继续服务。
3. 等健康检查通过。默认探测端口，也可以填 HTTP 路径。
4. 更新 Traefik 配置，把流量切到新容器。
5. 旧容器等 drain 时间（默认 30 秒）后停掉。
6. 任何一步失败就自动回滚，旧版本一直在线。

Compose 项目里的每个服务各自走一遍这个流程。数据库这类有状态服务会被自动识别，改用"先停后起"，或者干脆不重建。

可选的部署方式，界面上各用一句话解释：

| 方式 | 界面文案 | 实现 |
|---|---|---|
| 蓝绿（默认） | 新版本准备好，再一次切过去 | 上面的流程 |
| 滚动 | 一台一台换，适合多副本 | 分批走上面的流程 |
| 金丝雀 | 先给 10% 的用户试 | Traefik `weighted` 服务，手动或自动放量 |
| 先停后起 | 有状态服务用，会短暂停机 | 用于不能同时开两份的服务 |

部署前自动检查不停机的前提是否满足，不满足就用人话提示。前提来自 Coolify 文档的总结：
- 有健康检查；
- 不绑定宿主机端口；
- 不写死容器名；
- 应用收到 SIGTERM 能正常退出。

### 4.3 PR 预览

- 连上 GitHub App 后，项目默认开启预览：
  - 开 PR 自动部署到 `<项目>-pr-123.<组织>.preview.example.com`，并在 PR 里评论贴出链接。项目名和 PR 号放在同一级，因为通配符证书只覆盖一级子域名。
  - push 自动更新，PR 关闭或合并后自动删除。
  - 闲置 24 小时自动休眠，访问时唤醒。
- 预览环境不建数据库。
- 预览环境有单独一套变量，默认不继承生产变量。用户可以显式勾选，把某个生产变量复制过去。
- 系统自动提供 `PREVIEW_URL`、`PR_NUMBER` 这类变量。
- 来自 fork 的 PR 默认不部署，要项目成员批准。这是吸取 Dokploy GHSA-h67g 的教训：在那个漏洞里，公开仓库被 fork 后提的 PR 会自动部署，并拿到预览环境的变量。
- 每个项目默认最多 10 个预览，超出时休眠最老的。

### 4.4 多组织隔离

按"组织之间默认互不信任"来设计：

- **层级**：组织 → 项目 → 环境（生产 / 各个预览）。角色先只有 owner、member、viewer 三种。
- **网络**：每个项目一个独立 Docker 网络，项目之间、组织之间互相访问不到。节点内网由 Headscale 访问策略限死。
- **运行时**：用户容器默认跑在 gVisor（`runsc`）里，宿主机内核的暴露面更小。个别不兼容的镜像，要 owner 确认后才回退到普通运行时。
- **资源**：每个容器有 CPU 和内存上限，每个组织有总量配额。
- **权限**：用户容器拿不到 Docker socket，也不能挂载宿主机路径。
- **构建**：
  - 每次构建用一次性的 rootless BuildKit 实例。
  - 缓存按项目隔离：Railpack 用 `cache-key` 加项目前缀，不同组织之间从不共享缓存。
  - Railway 10 月的事件就是从构建基础设施提权开始的。
- **数据库**：只属于所在项目，只接在项目自己的网络上，默认不对外开端口。连接串作为该项目的变量自动注入。
- **授权统一在数据访问层做**：
  - 每个查询都强制带组织 ID，缺了就直接报错。
  - 请求里传进来的每个 ID（服务器、备份目标、Git 连接等）都要校验是否属于当前组织，不能只校验主资源。Dokploy 和 Coolify 的越权几乎都是"校验了 A，忘了 B"。
  - 加一组自动化测试：用 A 组织的身份访问 B 组织的每一类资源，确认全部被拒。

### 4.5 环境变量和密钥

这一节针对 2026 年的几起真实事件：
- **Railway（10 月）**：攻击者拉走加密的变量后解密，约 1.85% 的 workspace 受影响。
- **Vercel（4 月）**：员工账号失陷后，攻击者枚举了没标记为 sensitive 的变量。
- **Dokploy、Coolify**：都有跨组织读到别人密钥的越权漏洞。

做法：

- **加密**：信封加密。每个组织一把数据密钥，由主密钥包裹。主密钥不和数据库放在一起：本地开发时放单独的文件，以后换 KMS。这样数据库文件被拿走也解不开。
- **默认只写不读**：变量写入后，界面和 API 都不能再读出明文，只显示末 4 位，要改就重新填。Vercel 事后的整改方向就是把 sensitive 设为默认。
- **只在下发时解密**：panel 只解密这次部署需要的变量，经 mTLS 发给目标节点。agent 直接注入容器，不落盘。
- **作用域**：变量绑定到项目和环境。生产和每个预览各有一套，互相看不到。
- **构建时的密钥**：
  - 用 BuildKit secret mount 传入，不用 build-arg，不会进镜像层，也不会进缓存。
  - Railpack 要同时传 `secrets-hash`，否则变量改了缓存也不会失效。
- **不进命令行参数**：密钥通过环境变量或文件传给子进程，不出现在 argv 里，避免被 `ps` 和日志看到。Dokploy 曾经把 rclone 凭据放在命令行参数里。
- **日志脱敏**：
  - agent 在日志入库和推送前，把该项目已知的变量值替换成 `***`，base64 和 URL 编码后的形式也替换。
  - 日志也按组织隔离存储和查询。
- **审计和轮换**：
  - 记录谁改过哪个变量，以及每个变量注入到了哪些部署。
  - 支持一键轮换并重新部署受影响的服务。出事时最需要这个。
- **GitHub 集成**：
  - 用 GitHub App。每次部署时现换短期 installation token，只授权给需要的仓库，用完即弃。
  - App 私钥只存在 panel 里，任何 API 都不返回。
  - webhook 必须校验 HMAC，secret 为空时直接拒绝。
- **不拼 shell**：
  - Docker 用 moby client API，构建用 BuildKit API。
  - git 用 go-git，或者用 `exec.Command` 的参数数组形式调用，不经过 sh，并在 ref 前加 `--`。

### 4.6 日志与监控

- **实时日志**：agent 用 Docker logs API 推流。界面上可以搜索，也可以按副本筛选。
- **存储**：节点本地按大小和天数滚动，默认保留 7 天。可选推到 Loki 或 S3。
- **构建日志与部署记录**：每次部署都有完整时间线，可以一键回滚到任意一次。
- **资源**：每 10 秒上报 CPU、内存、网络、磁盘，按项目画图。
- **通知**：
  - 触发：部署成功或失败、容器反复崩溃、证书快过期、磁盘快满。
  - 渠道：邮件、Slack、Telegram 或 webhook。

### 4.7 说人话的界面

- 创建应用三步：选来源（GitHub 仓库 / 镜像 / 模板）→ 填域名（可跳过）→ 部署。其余用默认值。
- 高级设置默认折叠：副本数、健康检查、部署方式、资源上限。
- 报错翻译成人话：构建失败时直接指出日志里的原因，并给出常见修法。

---

## 5. 技术选型

| 部分 | 选择 | 依据 |
|---|---|---|
| 后端 | Go，标准库 `net/http` + chi | 控制面并发很小，用不上 gnet |
| 数据库 | SQLite（modernc，纯 Go） | 零运维，单文件备份 |
| 节点通信 | grpc-go 双向流 + mTLS | agent 主动连回，能穿 NAT |
| Docker | moby client | Docker 自己也用它 |
| 构建 | moby/buildkit 客户端 + Railpack frontend | 有没有 Dockerfile 都能构建，缓存可按租户隔离 |
| Compose | compose-spec/compose-go | docker compose 本身用的解析库 |
| 证书 | lego | Traefik 也用它，DNS provider 最全 |
| 入口 | Traefik v3：file provider（原子写入）+ `weighted` + 健康检查 | 满足 Traefik 和自动 HTTPS 的要求 |
| 内网 | Headscale + Tailscale 客户端 + 内置 DERP | 已定 |
| 前端 | TanStack Start 1.0 SPA 模式 + shadcn/ui | 产物是 `_shell.html` 加静态资源，用 `embed` 打进二进制，不用 server functions |
| 发布 | 一个 `panel`、一个 `agent`，再加 Traefik 和 Headscale | 一行命令安装 |

**为什么不用 Docker Swarm**：Mirantis 承诺支持到 2030 年，但功能基本不再演进。overlay 网络排障难，Compose 的 `build` 也不能用于 stack。新一代轻量项目都没选 Swarm。

---

## 6. 分期

| 阶段 | 内容 | 粗估 |
|---|---|---|
| P0 单机可用 | panel 和 agent 同机。组织与项目隔离、变量加密从第一天就做，后补很难。另外包括：gVisor 运行时；GitHub / Dockerfile / Railpack / 镜像部署；蓝绿不停机加自动回滚；Traefik 加 lego 自动 HTTPS；实时日志和构建日志；部署历史与回滚 | 3–4 周 |
| P1 多服务器 + 预览 | 一行命令加节点；Headscale 内网；跨节点负载均衡、滚动和金丝雀；控制面统一签发证书；GitHub App；PR 预览、组织级通配符证书、休眠唤醒 | 3–4 周 |
| P2 团队与生态 | 角色、配额和审计；Compose 和模板库；项目内数据库与 S3 备份；资源监控和通知 | 3–4 周 |
| 以后 | panel 高可用（Postgres）、CLI、计费 | — |

---

## 7. 风险

- **gVisor 兼容性**：少数镜像在 gVisor 下跑不了，性能也有损耗，需要一个经过确认的回退开关。
- **Compose 兼容**：先支持常用字段：image、build、ports、environment、volumes、depends_on、healthcheck。不支持的字段明确报出来，不静默忽略。
- **有状态服务跨节点**：volume 不会跟着容器搬走。数据库固定在某个节点上，界面要说清楚。
- **Let's Encrypt 速率限制**：每个注册域名 7 天最多 50 张新证书，所有组织共用这个额度，所以预览必须用通配符证书。组织多了以后，可以把预览根域名提交到 Public Suffix List，让每个组织单独计数。
- **Headscale 的升级和兼容**：
  - 每个小版本都有破坏性变更，0.30 的凭据迁移不可逆。
  - 官方只保证兼容 Tailscale 客户端最近 10 个版本，而 Tailscale 客户端更新很快。
  - 对策：锁定版本组合，每次升级先在测试环境验证，并且只用 REST API，调用封装在一层里。
  - 不选 NetBird：它的服务端是 AGPLv3，要部署的组件更多，客户端也是自研的。
- **Headscale 单点**：没有官方的高可用方案。控制面挂了，已建好的隧道一般还能用，但新节点加不进来，策略改动也下发不了（这是推断）。所以要做好备份，并支持快速恢复。
- **跨组织越权**：最容易出事的地方。靠数据访问层统一校验，再加自动化测试兜底。

**还需要实测确认：**
- Traefik 动态配置更新时，WebSocket 长连接会不会断。
- Traefik HTTP provider 在端点故障时，是否保留上一版配置。改用 file provider 后这个问题就绕开了。
- Headscale 控制协议经 Traefik 转发是否正常：它要求代理支持带 `Upgrade` 的 POST 请求，官方只给了 nginx、Caddy、Apache 的示例。不行就改用 SNI 直通。
- DERP 中继的实际吞吐。

---

## 8. 来源

**Coolify**
- 不停机的限制：https://coolify.io/docs/knowledge-base/rolling-updates
- 安装要求：https://coolify.io/docs/get-started/installation
- 安全公告：https://censys.com/advisory/cve-2025-64424-cve-2025-64420-cve-2025-64419/

**Dokploy**
- 不停机：https://docs.dokploy.com/docs/core/applications/zero-downtime
- Compose 的两种模式：https://docs.dokploy.com/docs/core/docker-compose
- Compose 不停机相关 issue：https://github.com/Dokploy/dokploy/issues/2497 、https://github.com/Dokploy/dokploy/issues/617
- 内存：https://github.com/Dokploy/dokploy/issues/3755 、https://github.com/Dokploy/dokploy/discussions/4728
- 安全公告示例：https://github.com/Dokploy/dokploy/security/advisories/GHSA-qwwm-hc7m-7xp9 、GHSA-56qv-89fq-3h2q 、GHSA-h67g-mpq5-6ph5 、GHSA-wx75-vxph-2m2f

**内存实测【单一来源】**
- https://dev.to/fabwaseem/coolify-vs-dokploy-in-2026-resource-usage-tested-on-identical-vms-52c3

**安全事件**
- Railway 2026-10：https://blog.railway.com/p/preliminary-report-october-security-incident
- Vercel 2026-04：https://vercel.com/kb/bulletin/vercel-april-2026-security-incident

**同类项目**
- Uncloud：https://github.com/psviderski/uncloud 、https://github.com/psviderski/uncloud/blob/main/misc/design.md
- Kamal 代理：https://kamal-deploy.org/docs/configuration/proxy/

**Traefik**
- HTTP provider：https://doc.traefik.io/traefik/reference/install-configuration/providers/others/http/
- ACME 与多实例限制：https://doc.traefik.io/traefik/reference/install-configuration/tls/certificate-resolvers/acme/
- 自定义证书只能用 file provider：https://doc.traefik.io/traefik/reference/routing-configuration/http/tls/tls-certificates/
- 负载均衡：https://doc.traefik.io/traefik/reference/routing-configuration/http/load-balancing/service/

**技术选型**
- gnet：https://github.com/panjf2000/gnet
- TanStack Start 1.0：https://tanstack.com/blog/tanstack-start-1-0
- TanStack Start SPA 模式：https://tanstack.com/start/latest/docs/framework/react/guide/spa-mode
- Railpack：https://github.com/railwayapp/railpack 、https://railpack.com/platforms/running-railpack-in-production
- Nixpacks 进入维护模式：https://github.com/railwayapp/nixpacks
- Swarm 长期支持：https://www.mirantis.com/blog/mirantis-guarantees-long-term-support-for-swarm/

**Headscale / Tailscale**
- 版本与变更：https://github.com/juanfont/headscale/releases 、https://github.com/juanfont/headscale/blob/main/CHANGELOG.md
- 定位（单 tailnet、非企业软件）：https://headscale.net/stable/about/faq/
- API：https://headscale.net/stable/ref/api/
- DERP：https://headscale.net/stable/ref/derp/
- 反向代理：https://headscale.net/stable/ref/integration/reverse-proxy/
- 客户端兼容：https://github.com/juanfont/headscale/blob/main/docs/about/clients.md
- 自建 DERP：https://tailscale.com/kb/1118/custom-derp-servers
- 防火墙端口：https://tailscale.com/docs/reference/faq/firewall-ports
- 用户态网络模式：https://tailscale.com/kb/1112/userspace-networking
- NetBird 许可证：https://github.com/netbirdio/netbird/blob/main/LICENSE

**Let's Encrypt**
- 速率限制：https://letsencrypt.org/docs/rate-limits/
- 证书有效期缩短：https://letsencrypt.org/2025/12/02/from-90-to-45
