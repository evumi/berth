# 方案：普通服务对外暴露 TCP / UDP 端口

> 状态：方案，未实现。事实截至 2026-11-18，代码引用对应当时的 `main`。
> 【待验证】表示实现前需要实测确认。

## 结论先行

- **第一期直接复用数据库外部访问的机制。** 数据库的外部访问并不经过 Traefik，而是在数据库所在节点上由 Docker 发布端口，再用 iptables 的 `BERTH-EXTERNAL` 链做来源 IP 白名单。端口分配、冲突检查、白名单下发、节点固定这一整套都已经有了，只是只对数据库开放、只支持 TCP。把它放开给普通服务，并加上 UDP，是改动最小的路。
- **第一期的代价要说清楚：单副本、固定在一个节点、发版有几秒中断。** 宿主机上一个端口只能被一个容器占用，新容器起来之前旧容器必须先让出端口，所以做不到"新实例健康后再切流量"。这和今天数据库开关外部访问时的行为一致。
- **第二期用 agent 里已有的四层转发器解决这些限制（仅 TCP）。** `internal/agent/netfwd` 今天已经在为 Redis 做这件事：自己监听端口、转发到后端、有连接数上限、agent 重启时保持会话。扩展到普通服务后，TCP 端口可以多副本、可以不停机发版。UDP 留在第一期的路径上。
- **不走 Traefik 的 TCP / UDP 入口。** Traefik 的入口点是静态启动参数，每加一个端口都要重建 Traefik 容器，会打断所有 HTTP 流量。
- **端口是整台节点上所有组织共用的资源。** 需要新加组织级配额，并且让平台管理员决定哪些端口号允许用户指定。

## 1. 现状

| 项 | 事实 | 位置 |
|---|---|---|
| 服务类型 | `http`、`grpc`、`background` 三种。`background` 没有端口、不对外 | `internal/core/types.go:280`、`internal/panel/api/servicekind.go:18` |
| 数据库外部访问的入口 | `PUT .../services/{service}/external-access`，字段有开关、端口、来源白名单、TLS。只对生产环境的数据库服务开放 | `internal/panel/api/external.go:192`、`internal/panel/deploy/external.go:22` |
| 谁在监听 | Docker 把容器端口再发布一次到宿主机的 `0.0.0.0` 和 `::`。不经过 Traefik，不按 SNI 路由 | `internal/agent/docker/spec.go:403`、`internal/agent/docker/external.go:145` |
| 端口分配 | 自动从 20000 到 29999 里选。拒绝 Docker 的临时端口段和平台保留端口。每节点按（节点，端口）唯一，跨组织检查 | `internal/panel/dbexternal/dbexternal.go:31`、`:192` |
| agent 侧复查 | 每个容器最多 8 个端口；拒绝 agent 自己的端口和宿主机上已被占用的端口 | `internal/agent/docker/external.go:56` |
| 来源白名单 | 最多 50 个网段。空表示对所有人开放并给出警告。改动实时下发，不重建容器 | `internal/panel/dbexternal/dbexternal.go:110`、`proto/agent/v1/agent.proto:1054` |
| 白名单怎么执行 | iptables 的 `BERTH-EXTERNAL` 和 `BERTH-EXTERNAL-INPUT` 链，规则经 `iptables-restore` 以 argv 方式下发 | `internal/agent/eastwest/external.go:101`、`internal/agent/eastwest/iptables.go:335` |
| 节点固定 | 开了外部访问的数据库固定在所在节点。排空节点会被它阻止，原因是 `external_access` | `internal/panel/deploy/external.go:50` |
| 发版和开关 | 开关外部访问或改端口都要重建容器，有短暂中断。Docker 发布的端口没有连接排空 | `docs/ARCHITECTURE.md` §14 |
| TLS | 数据库的外部访问强制 TLS，由各引擎的代理终结 | `docs/ARCHITECTURE.md` §14 |
| 域名 | 默认用节点的公网地址。平台证书模式下每个库一条 A 记录，指向数据库所在节点，TTL 60 | `internal/panel/dbexternal/dbexternal.go:314` |
| 四层转发器 | agent 的 dataplane 进程为转发模式的 Redis 监听端口并转发，连接上限默认 20000，握手并发 64 | `internal/agent/netfwd/netfwd.go:96`、`:189` |
| UDP | 外部端口和路由里都没有。仅有的 UDP 是隔离链里的 DNS、HTTP/3、mesh | — |
| TCP 健康检查 | 已有，`CheckHealth.path` 为空时用 TCP 探测 | `internal/agent/health/health.go:255` |
| Traefik | 入口点是静态参数（`web`、`websecure`、两个本地端口）。动态配置里的 `tcp:` 只用于 Headscale / DERP 的 SNI 透传 | `internal/agent/ingress.go:115`、`internal/panel/routing/render.go:755` |
| 外部端口的组织配额 | 没有 | — |
| 云防火墙 | Berth 管不了，文档只提示运维自己放行 | `docs/ARCHITECTURE.md` §14 |

## 2. 第一期设计：Docker 发布端口

### 2.1 配置

服务上新增"公开端口"列表，和服务类型无关：

```json
{
  "public_ports": [
    { "container_port": 25565, "protocol": "tcp" },
    { "container_port": 19132, "protocol": "udp", "port": 19132 },
    { "container_port": 1883,  "protocol": "tcp", "allow_cidrs": ["203.0.113.0/24"] }
  ]
}
```

- `port` 是宿主机上的端口。不填就自动分配。
- `http` 服务可以额外带公开端口（比如一个带管理页面的游戏服务器）。`background` 服务加上公开端口，就是一个纯 TCP / UDP 服务。
- 接口单独一个：`PUT .../services/{service}/public-ports`，和数据库的 `external-access` 同形。成员及以上可改，写审计 `service.public_ports`。
- 界面在服务的"域名"页里加一节"端口"，显示连接地址 `主机:端口`。

**限制（第一期）：**

| 限制 | 原因 |
|---|---|
| 只能 1 个副本 | 一个宿主机端口只能发布给一个容器 |
| 固定在一个节点 | 客户端连的是这台节点的地址 |
| 只在生产环境生效 | Preview 数量多且随时创建，会耗尽端口，也会把未审核的代码直接暴露在公网端口上 |
| 每个服务最多 8 个端口 | agent 现有的上限 |
| 数据库和 Worker 不适用 | 数据库有自己的外部访问；Worker 是 HTTP |
| 不能和自动伸缩同时开 | 见第一条 |

### 2.2 端口分配

- 把 `dbexternal` 里的分配器抽出来共用，键从（节点，端口）扩成（节点，协议，端口）。TCP 和 UDP 的端口号空间是分开的，同一个号可以两种协议各占一次（游戏服务器常这样）。
- 数据库的端口和普通服务的端口必须在同一处查重。建议新建一张统一的节点端口预留表，把数据库现有的预留迁进去，而不是两张表各查各的。
- **用户指定端口号：** 很多协议有约定端口（Minecraft 25565、MQTT 1883）。默认只允许自动分配段 20000 到 29999 内的端口；平台管理员可以在系统设置里追加允许的端口或端口段。平台保留端口（22、80、443、面板、agent、mesh）始终拒绝。1024 以下的端口默认拒绝。
- **组织配额：** 新增 `max_public_ports`，默认 5。数据库的外部访问端口也计入。理由是端口是节点级的共享资源，没有配额时一个组织可以占满自动分配段，或者抢占别人想用的约定端口。

### 2.3 数据路径

- proto 的 `ExternalPort` 加一个协议字段，agent 发布时按它选 TCP 或 UDP。旧 agent 不认识这个字段，会把 UDP 当成 TCP 发布，所以 panel 要按 agent 上报的能力判断，对不支持的节点直接拒绝并提示升级（和 `Hello.container_healthcheck` 的做法一致）。
- iptables 的白名单规则加协议匹配。UDP 没有连接的概念，但内核的连接跟踪对 UDP 流同样有效，现有按原始目标端口匹配的写法应当可以沿用【待验证】。
- 容器仍然用 gVisor 运行时（硬性规则 6 不变）：没有 host 网络模式，没有特权模式，只是多发布几个端口。数据库今天已经在 gVisor 下这样发布 TCP 端口；UDP 在 gVisor 下的端口发布【待验证】。
- 来源 IP：公网来的连接经 DNAT 进容器，应用看到的是真实的客户端地址【待验证 gVisor 下是否一致】。

### 2.4 TLS

Berth 不替普通服务终结 TLS，也不强制。原样把字节交给容器，要不要加密由应用自己决定。

- 这和数据库不同。数据库强制 TLS 是因为 Berth 知道协议，并且有代理可以终结。任意协议做不到。
- 端口对所有来源开放且没有白名单时，界面给出警告，和数据库的 `open_to_all` 一致。
- WAF、边缘缓存、访问保护都不适用于这些端口，界面上要写明。

### 2.5 地址和 DNS

- 默认显示 `节点公网地址:端口`，取值顺序和数据库相同（管理员设置的节点地址、agent 上报的公网 IP、面板的 `--public-ip`）。
- 配了平台 DNS 的，给每个服务一条 A 记录 `<组织>-<服务>.tcp.<基础域名>` 指向所在节点，TTL 60。复用数据库那套 `UpsertA`，把允许的名字范围从 `*.db.<base>` 扩到也包含 `*.tcp.<base>`。不需要证书。
- 用户想用自己的域名，自己加一条 CNAME 指向上面的名字即可。原始端口上没有按域名路由这回事，Berth 不需要知道这个域名。

### 2.6 部署和节点操作

- **发版：** 带公开端口的服务用"先停后起"策略，和有状态服务一样。中断时间是旧容器停止加新容器启动并通过健康检查的时间。界面在保存公开端口时明确提示这一点。
- **端口占位：** 沿用数据库的做法，启动容器前先写入占位记录，避免两个部署抢同一个端口。
- **健康检查：** 有 TCP 公开端口的，默认对第一个 TCP 端口做 TCP 探测。只有 UDP 的，用 `health.command`，没配就以容器在运行为准。
- **排空节点：** 普通服务没有数据卷，可以迁。排空时如果目标节点上同号端口空闲，就迁过去并更新 A 记录；不空闲则阻止排空并说明是哪个端口冲突。直接用节点 IP 连接的客户端在迁移后需要改地址，这是不用域名的代价。
- **节点宕机：** 故障转移到别的节点，规则同上。端口冲突时不转移，告警。

### 2.7 滥用风险

- 开放的 UDP 服务可能被用作反射放大攻击的跳板。Berth 不知道协议，判断不了。第一期的防线是：组织配额、白名单、审计，以及在界面上提示。
- 第二期可以在 `BERTH-EXTERNAL` 链里对每个端口加新建流的速率上限（`hashlimit`），默认值由平台管理员定。
- 出站方向不变：容器的出站限制沿用现有的隔离规则。

## 3. 第二期：TCP 走 agent 的四层转发器

把 `netfwd` 从"只给 Redis 用"扩成"任意 TCP 公开端口"：

- dataplane 在节点上监听公开端口，转发到服务的健康实例。实例可以有多个，可以在别的节点上（经 mesh）。
- 新实例健康后把新连接指过去，旧实例上的连接等它们自己结束或到排空时限，然后停旧容器。发版不再中断新连接。
- 多副本时做四层负载均衡（按连接数最少）。可以和自动伸缩一起用。
- 已有的连接数上限按端口生效。
- 来源 IP 会丢（应用看到的是转发器的地址）。提供可选的 PROXY protocol，由用户按应用是否支持来开。
- 监听节点可以是入口角色的节点，不必是容器所在的节点。这样地址稳定，容器可以自由调度。

UDP 不进这一期。用户态转发 UDP 要自己维护会话表，收益不如 TCP 明确。有需求再评估。

## 4. 第三期（可选）：TLS 协议共用 443

对"客户端会发 SNI 的 TLS 协议"（MQTT over TLS、自定义的 TLS 协议），可以不占新端口，直接在 443 上按 SNI 路由到服务。Traefik 的动态配置支持这种 TCP 路由，现有代码已经为 Headscale 和 DERP 做了 SNI 透传（`render.go:755`）。

- 好处：不用开新端口，天然支持多副本和不停机，能用自定义域名和平台证书。
- 限制：只适用于 TLS 且带 SNI 的客户端。明文协议和 UDP 用不了。

## 5. 失效情况

| 情况 | 行为 |
|---|---|
| 指定的端口在该节点上已被占用 | 保存时 409，说明被什么占用（不泄露其他组织的信息，只说"已被占用"） |
| iptables 规则下发失败 | 有白名单时不发布端口（宁可不通也不能绕过白名单），和数据库的规则一致 |
| 云防火墙没放行 | Berth 看不到。界面在连接地址旁提示"需要在云防火墙放行 X/协议" |
| 混合版本的节点 | 不支持 UDP 的旧 agent 上，带 UDP 端口的部署在创建容器前失败，提示升级 |
| 发版失败 | 回滚同样是先停后起。新容器起不来时旧容器已停，服务中断直到回滚完成。这是第一期已知的弱点，第二期解决 TCP 的部分 |
| 超出组织配额 | 保存时 422 |

## 6. 改动范围

| 路径 | 归属 | 改动 |
|---|---|---|
| `internal/core` | integrator | 公开端口类型；`Org.MaxPublicPorts` |
| `proto/` | integrator | `ExternalPort` 加协议字段；agent 能力上报 |
| `internal/panel/store/store.go` | integrator | 公开端口和统一端口预留的存取 |
| `internal/panel/store/sqlite` | panel-core | 迁移（含数据库预留的迁入）、实现、跨租户测试 |
| `internal/panel/api` | panel-core | 新接口、校验（`servicekind.go` 旁）、配额、审计 |
| `internal/panel/dbexternal` | orchestrator | 抽出共用的分配器，支持协议 |
| `internal/panel/deploy` | orchestrator | 带公开端口的服务用先停后起、节点固定、排空和故障转移规则 |
| `internal/panel/certs` | orchestrator | A 记录的名字范围加 `*.tcp.<base>` |
| `internal/agent/docker`、`eastwest`、`health` | agent-runtime | 按协议发布、iptables 协议匹配、健康检查选择 |
| `internal/agent/netfwd`、`dataplane` | agent-runtime | 第二期 |
| `internal/panel/quota` | 归属表里没有列 | 端口配额 |
| `web/` | web | 端口设置、连接地址、警告 |
| `docs/ARCHITECTURE.md`、`API.md` | integrator | 随实现更新 |

## 7. 分期和工作量

| 期 | 内容 | 工作量 |
|---|---|---|
| 1a | 统一端口预留表和共用分配器（纯重构，数据库行为不变） | S |
| 1b | TCP 公开端口：配置、接口、部署规则、配额、界面 | M |
| 1c | UDP：proto 字段、agent 发布、iptables、能力上报 | M（含 gVisor 下的验证） |
| 2 | TCP 经四层转发器：多副本、不停机发版、PROXY protocol | L |
| 3 | TLS 协议按 SNI 共用 443 | M |

## 8. 默认决定

以下取舍已按推荐方案定下，不需要逐条确认。不同意哪一条，直接说：现在还在方案阶段，改起来成本很低。

1. **第一期接受"单副本、固定节点、发版有几秒中断"。** 这和今天数据库外部访问的行为一致，能最快把 TCP 和 UDP 都交付出去。TCP 的这些限制在第二期解除。
2. **端口号默认只能自动分配。** 平台管理员可以放开指定的端口或端口段，供用户指定。
3. **改公开端口的权限是成员及以上，** 和数据库外部访问一致。
4. **Preview 环境不开放公开端口。**
