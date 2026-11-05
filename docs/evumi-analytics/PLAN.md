# 服务分析（Evumi SDK）总计划：P0–P5

状态：设计稿（2026-11-04）。本文是两个仓库共同的阶段计划。契约在 Evumi 仓库 `docs/analytics-sdk/`，
Berth 的实现细节在 [BERTH-INTEGRATION.md](BERTH-INTEGRATION.md)，已有部署的升级方法在 [UPGRADE.md](UPGRADE.md)。

## 需求的落地方式

| 需求 | 落地方式 |
|---|---|
| 在 Berth 中查看服务的分析，通过 OAuth 授权 | 站内和站外都走 OAuth 授权码 + PKCE；Berth 后台是机密客户端，SDK 拿不到令牌 |
| 可以选择站内或站外实例 | 站内：同一组织中受管注册过的 Evumi；站外：填地址并动态注册。SDK 的实例选择器统一展示两类 |
| 服务的分析交给某个实例 | 绑定 =（服务，生产环境）→（连接，站点），由服务端固定，与部署无关 |
| Evumi 和 Berth 共用一套组件 | `@evumi/analytics-react`。Evumi 迁移后，自己的页面也使用它 |
| 受管实例在部署时建立连接 | 受管注册在部署时建立客户端信任；团队和站点由 owner 在同意页批准一次 |
| 自动发现已有接入 | 按需检测加连接后由 Evumi 按主机名匹配；只产生候选，不授权 |
| Berth 开启采集 | P5 可选：需要 `sites:write`，只对生产域名生效，通过 Edge 注入 |

## 依赖关系

```
P0 契约与关口 ─→ P1 Evumi：Report API 与 SDK ─→ P2 Evumi：集成 OAuth 与宿主参考实现
                                                     │
                     ┌───────────────────────────────┴──────────────┐
                     ▼                                              ▼
              P3 Berth：站外连接与分析页                  P4-E Evumi：注册客户端（与 P3 并行）
                     │                                              │
                     └──────────────→ P4-B Berth：受管注册 ←────────┘
                                             │
                                             ▼
                                      P5 采集（可选）
```

工作量估算按一名熟悉两个仓库的工程师计：P0 1 周，P1 3–4 周，P2 2–3 周，P3 2–3 周，P4 1.5–2 周，P5 2–3 周。

## 发布约束

本次只完成代码和本地验证，不发布 npm 包，不发布版本，也不改生产配置。因此：

- Evumi 的 P1、P2 可以直接合入 Evumi 的 main（不打 tag）。
- Berth 的 P3 在本地通过 `bun pm pack` 生成的 tarball（`file:` 依赖）验证。合入 Berth main 之前，
  必须等 `@evumi/analytics-react` 正式发布，并改成锁定的精确版本。PR 在那之前保持草稿状态。
- 模板中的镜像摘要和 `EVUMI_VERSION` 默认值，要等 Evumi 发布支持注册的版本后再改。

---

## P0 契约与技术关口（Evumi 与 Berth）

**目标：** 冻结三份契约，并且在动手实现之前，验证掉会改变设计的技术不确定性。

| # | 任务 | 仓库 |
|---|---|---|
| 0.1 | 评审并冻结 `report-api-v1.md`、`integration-oauth.md`、`host-contract.md`、`host-enrollment.md` | 双方 |
| 0.2 | Better Auth 1.7.7 的五项能力原型，结论写回 `integration-oauth.md` | Evumi |
| 0.3 | SDK 样式与 CSP 原型：一张卡片在 Berth 面板的 CSP 下正常渲染，样式不泄漏，弹层正常 | Evumi |
| 0.4 | 体积基线测量，并写入预算 | Evumi |
| 0.5 | 一致性夹具格式，以及 Berth 的 Go 夹具加载器原型 | 双方 |
| 0.6 | Berth 数据模型评审：第 2 节中的表、`auth_tx` 系统表例外、`core.Service.Integration`、proto 字段 | Berth（integrator） |

**关口：** 0.2 有任何一项需要采用退路时，先更新契约再进入 P1。0.3 失败时，重新评估样式隔离方案。

---

## P1 Evumi：Report API v1 与 SDK 核心

**目标：** Evumi 自己的分析页面改用 SDK，行为保持一致。SDK 能在独立的 React 宿主中运行。

任务：Evumi `docs/analytics-sdk/plan.md` 的 P1。

**验收：**

- `apps/web` 的站点分析页由 `<EvumiAnalytics>` 渲染；第一版范围内的卡片不再有第二份实现（用 `grep` 检查旧组件已删除）。
- 同一数据集下，迁移前后的指标、排行、筛选和时间范围结果一致（自动化快照测试加人工对比截图）。
- 旧 URL 依然有效，非第一版功能的入口仍然可以使用。
- `examples/minimal-host` 在不引入任何 Evumi 应用代码的情况下，用假客户端渲染完整仪表盘。
- 实测体积在预算以内；SSR 导入（`renderToString`）不报错。

---

## P2 Evumi：集成 OAuth 与宿主参考实现

**目标：** 任何宿主后台都能按契约连接 Evumi，并安全地代理报表。

任务：Evumi `docs/analytics-sdk/plan.md` 的 P2。

**验收：**

- `examples/minimal-host` 跑通：填地址、动态注册、登录、选择团队和站点、回到宿主并展示、刷新页面后仍然可用。
- 一致性夹具全部通过。
- 安全用例全部通过：拒绝授权、重放 `state`、`iss` 不匹配、令牌刷新与重放检测、撤销立即生效、
  MCP 令牌与 SDK 令牌互相拒绝、站点被移出团队、团队被删除。

---

## P3 Berth：站外连接与分析页

**目标：** 在 Berth 中把服务的分析交给任意 Evumi 实例（站外），用户体验完整。

| # | 任务 | Berth 负责方 |
|---|---|---|
| 3.1 | 迁移和 store：providers、connections、bindings、discoveries、`auth_tx`，加跨租户测试 | panel-core |
| 3.2 | `internal/panel/outbound`：从 notify 中抽出 SSRF 守卫并复用 | panel-core |
| 3.3 | `secrets`：集成签名密钥和 `jwks.json` | panel-core |
| 3.4 | `internal/panel/analytics`：发现文档、动态注册、事务、回调、刷新、代理 | orchestrator |
| 3.5 | API 路由与 `docs/API.md` | panel-core 与 integrator |
| 3.6 | 按需发现（第 7 节） | orchestrator |
| 3.7 | Web：分析标签页（懒加载）、组织「分析服务」页面 | web |
| 3.8 | Go 一致性测试：加载 Evumi 的夹具 | orchestrator |

**验收：**

- 传入 dataDomain 后，能自动匹配到唯一站点并直接展示；匹配不唯一时，才要求用户选择站点。
- 刷新页面、换一个组织成员（viewer）登录，都能直接看到数据；viewer 看不到连接和绑定入口。
- 越权测试：请求体里带其他站点 ID、调用未知卡片、对别的组织或服务发请求（应该得到 404），
  用别的用户的会话完成回调（应该被拒绝）。
- 令牌过期后自动刷新；刷新失败或在 Evumi 一侧撤销后，只显示「重新连接」，重新连接后恢复。
- 浏览器存储、页面 URL 和面板日志中都找不到任何令牌（自动化断言加日志 grep）。

---

## P4 受管实例：部署时注册

**目标：** 部署在同一组织的 Evumi 自动成为站内实例，用户不需要填地址，也不需要 API Key。

| # | 任务 | 仓库与负责方 |
|---|---|---|
| 4.1 | 注册客户端：实例身份、实例证明、周期注册、410 处理 | Evumi |
| 4.2 | `core.Service.Integration`、模板中的 `integration` 字段、`internal/panel/templates/catalog/evumi.yaml` | Berth integrator |
| 4.3 | 注入 `BERTH_ENROLL_URL`（只给集成服务的生产环境） | Berth orchestrator |
| 4.4 | 注册端点（第 5 节），包括经入口发起的实例证明 | Berth orchestrator |
| 4.5 | 升级回填：把已有的 Evumi 服务标记为集成服务（`UPGRADE.md`） | Berth panel-core |
| 4.6 | 服务设置中手动标记和取消标记 Evumi 集成（owner） | Berth web 与 panel-core |
| 4.7 | 可选增强：全新实例在首次注册时，由 Berth 为安装者生成首个 owner 的邀请链接 | 双方 |

**验收：**

- 新建 Evumi 模板项目：首次部署就绪后几分钟内，提供方状态变为 `active`。在其他服务的分析页里，
  它显示为站内实例（预选，附名称和地址），选中后只需要一次 Evumi 登录和同意。
- 已有 Evumi 项目：升级 Berth，再把两个服务的镜像换成新版本的摘要并重新部署后，自动注册。账号、团队、站点、
  数据和已有的 MCP 授权都不变。
- 重复部署、蓝绿部署、回滚、容器重建之后，`instance_id` 和 `client_id` 都不变，提供方只有一条，
  已有连接继续有效。
- 预览环境不会注册（没有注入变量；伪造请求得到 `not_production`）。
- 让注册失败（例如 Berth 不可达）：Evumi 正常提供服务，Berth 部署正常成功，恢复后自动注册。
- 换成一个空库：出现新的 `instance_id`，旧连接变为 `reauth_required`，不会串用。

---

## P5 采集（可选）

**目标：** 网站还没有接入时，用户可以在 Berth 中一键开启采集。

| # | 任务 | 仓库与负责方 |
|---|---|---|
| 5.1 | `POST /api/sdk/v1/sites`、增量授权、tracker 的 `<meta name="evumi-site">` | Evumi |
| 5.2 | 开启和关闭流程、`collection` 对账任务 | Berth orchestrator |
| 5.3 | `core.AnalyticsProfile`、proto、路由（只在生产域名上挂载） | Berth integrator 与 orchestrator |
| 5.4 | 注入器泛化、跳过条件、计数和心跳上报 | Berth agent-runtime |
| 5.5 | 分析设置：采集状态和跳过原因 | Berth web |

**验收：**

- 已经自行接入的网站无法开启注入；检测状态为 `unknown` 时，必须由用户确认才能开启。
- 只读连接开启采集时，会引导用户追加 `sites:write`；重试和中途失败都不会产生重复站点。
- 只有生产域名会被注入，预览不注入；发布、回滚、重启之后绑定不变，也不会重复创建站点。
- 流式 HTML、gzip、缓存命中与未命中、`no-transform`、CSP、附件、非 200 响应，都有单元测试和集成测试；
  关闭采集后，缓存命中的响应里不再有注入内容。
- 压测：注入预算耗尽时页面原样返回；Evumi 不可用时业务页面不受影响。
- 浏览器端到端测试：访问 N 个页面后，Evumi 中查到恰好 N 次 pageview（含 SPA 路由切换的场景），
  并且在 Berth 的分析页中可以看到。

---

## 需求「验证和交付」逐条对照

| 验证项 | 阶段与方法 |
|---|---|
| SDK 在独立的最小 React 宿主中运行 | P1 `examples/minimal-host`（假客户端），P2（真实流程） |
| Evumi 内部使用同一套 SDK 组件 | P1 验收：删除旧组件加快照对比 |
| Berth 传入 dataDomain 后自动匹配并展示 | P3 |
| 缺少连接时完成实例选择、地址输入、授权和选站点 | P3（站外），P4（站内） |
| 回调一次完成保存和绑定，刷新后仍然可用 | P2 参考实现，P3 Berth |
| 取消、失败、过期、刷新失败、撤销 | P2 与 P3 的安全用例 |
| 组织、服务、实例之间互不串用 | P3 跨租户测试、P4 换库用例 |
| 前端改 dataDomain 或参数无法越权 | P3 越权测试 |
| 新受管实例首次部署自动连接 | P4 |
| 旧实例升级重部署后自动连接 | P4 加 `UPGRADE.md` |
| 重复部署与蓝绿部署身份一致 | P4 |
| 已接入网站不重复采集；状态不明时不误注入 | P5 |
| 生产与预览隔离，回滚保持绑定 | P4、P5 |
| 缓存与流式页面；统计故障不影响业务 | P5 |
| 浏览器验证事件数量，并在 Evumi 中查到 | P5 端到端测试 |
| 包体积、按需加载、样式隔离、SSR 导入 | P0 基线，P1 验收 |

## 风险与对策

| 风险 | 对策 |
|---|---|
| Better Auth 不支持某些能力 | P0 关口，每项都预先设计了退路 |
| SDK 抽取影响 Evumi 现有页面 | 逐卡迁移，每批都做快照和截图对比；非第一版功能不动 |
| 容器访问不到面板公开地址（发夹 NAT 等） | 注册可以重试，失败不影响服务；状态在两边都可见。必要时改用 `BERTH_CONFIG_URL` 所在的 agent 中转（P4 评估） |
| Evumi 同意页变复杂 | 只在 SDK resource 上出现团队和站点选择，MCP 的同意页不变 |
| Edge 注入影响生产流量 | P5 可选；只在明确开启后才路由经过 Edge；不改写 CSP；有并发预算；失败时透传 |
| 团队级授权的语义被误解 | 同意页明确写出可见范围，团队设置中列出全部授权，并支持一键撤销 |
