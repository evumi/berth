# Berth 侧实现：服务分析（Evumi）

本文描述 Berth 如何实现 Evumi 的 Host Contract、OAuth 客户端、受管实例注册和采集注入。
契约以 Evumi 仓库的 `docs/analytics-sdk/` 为准，下文提到的「契约」都指那里：

- `host-contract.md`：SDK 与 Berth 之间的接口；
- `integration-oauth.md`：Berth 作为 OAuth 客户端；
- `report-api-v1.md`：Berth 代理的上游接口；
- `host-enrollment.md`：受管实例注册，Berth 是服务端。

## 1. 用户能做什么

在服务页的「分析」标签中：

1. 第一次打开时，SDK 列出可选的 Evumi 实例：
   - **站内**：本组织中已经注册的受管 Evumi，显示名称和地址；
   - **站外**：组织中已经连接过的外部实例，以及「连接其他 Evumi」（填地址）；
   - **已发现**：在本服务网站上检测到的 Evumi 脚本所指向的实例，排在最前面。
2. 选择一个实例后，浏览器跳转到 Evumi 登录，在那里选择团队和站点并同意，然后回到原分析页，直接展示。
3. 之后组织成员打开分析页时直接看到数据。只有授权失效时才会出现「重新连接」。
4. 页面只展示当前服务的数据，提供时间范围、筛选和明细，不提供实例、节点或其他站点的切换，也没有 Evumi 管理设置。
5. 打开分析页不会开启采集。采集需要单独点击「开启网站分析」（P5）。

组织设置中的「分析服务」页面列出提供方、连接和绑定，owner 可以在那里断开连接或移除提供方。

## 2. 数据模型

新增迁移。所有表都带 `org_id`，并通过 `store.Store.Org(orgID)` 访问。唯一的例外是授权事务的查找，见第 2.5 节。

### 2.1 `analytics_providers`（`anp_…`）

| 列 | 说明 |
|---|---|
| `org_id`、`id` | |
| `kind` | `managed` / `external` |
| `app_url` | 规范化后的源（scheme + host [+ port]） |
| `instance_id` | 来自 `/.well-known/evumi`，或来自注册请求 |
| `name` | 展示名 |
| `project_id`、`service_id` | 只有受管实例有，指向 Evumi app 服务 |
| `client_id` | OAuth 客户端 ID |
| `client_auth` | `private_key_jwt` / `client_secret_basic` |
| `client_secret_ct`、`client_secret_nonce` | 只在外部实例使用 `client_secret_basic` 时有值；用 `SealOrgSecret(purpose="analytics-client")` 加密 |
| `metadata_json` | 缓存的发现文档（无机密），以及 `fetched_at` |
| `status` | `active` / `unverified` / `deregistered` / `unreachable` |
| `enrolled_at`、`last_seen_at` | 受管实例最近一次注册的时间 |

唯一约束：`(org_id, instance_id)`、`(org_id, app_url)`。

### 2.2 `analytics_connections`（`anc_…`）

| 列 | 说明 |
|---|---|
| `org_id`、`id`、`provider_id` | |
| `grant_id`、`team_id`、`team_name` | 来自 `GET /api/sdk/v1/grant` |
| `scopes` | |
| `site_cache_json` | 授权内的站点列表（ID、域名、时区），每 10 分钟懒刷新一次 |
| `refresh_ct`、`refresh_nonce` | `SealOrgSecret(purpose="analytics-refresh", id=connection_id)` |
| `access_ct`、`access_nonce`、`access_expires_at` | 访问令牌也加密保存，减少刷新次数 |
| `status` | `active` / `reauth_required` / `revoked` |
| `problem_code` | 最近一次失败的错误码（不含任何值） |
| `granted_by`、`created_at`、`refreshed_at` | |

唯一约束：`(org_id, provider_id, grant_id)`。同一组织对同一实例的同一团队再次授权时，更新这一行。

### 2.3 `analytics_bindings`（`anb_…`）

| 列 | 说明 |
|---|---|
| `org_id`、`id`、`service_id`、`environment_id` | 只允许生产环境 |
| `connection_id`、`site_id`、`site_domain` | |
| `collection_mode` | `off` / `self` / `host`（P5） |
| `collection_state`、`collection_problem` | P5 的对账状态 |
| `created_by`、`updated_at` | |

唯一约束：`(org_id, service_id, environment_id)`。绑定跟随服务和环境，与部署无关，
因此发布、回滚、重启都不会改变它。

### 2.4 `analytics_discoveries`

| 列 | 说明 |
|---|---|
| `org_id`、`service_id`、`environment_id` | 主键 |
| `candidates_json` | `[{url, data_domain, source}]`，只保存验证过的 Evumi 实例地址，不保存 HTML |
| `checked_at`、`problem_code` | |

### 2.5 `analytics_auth_tx`（系统表）

| 列 | 说明 |
|---|---|
| `state_hash` | 主键，SHA-256(state) |
| `org_id`、`user_id`、`service_id`、`environment_id`、`provider_id` | |
| `pkce_ct`、`pkce_nonce` | `SealOrgSecret(purpose="analytics-pkce")` |
| `scopes`、`data_domain`、`return_to` | |
| `expires_at`、`consumed_at` | 10 分钟后过期；每小时清理一次 |

为什么放在系统表：回调请求只带 `state`，而 `state` 本身就是一个高熵的一次性秘密，
与 `sessions` 按令牌哈希查找是同一种情形。查到事务之后，先确认当前会话用户等于
`user_id`，并且仍是 `org_id` 的成员，此后所有读写都走 `Org(org_id)`。

每个组织级的 store 方法都要在 `crosstenant_test.go` 中补充跨租户用例。

### 2.6 服务的集成标记

`core.Service` 增加 `Integration string`（`"evumi"` 或空），用来：

- 决定是否向生产环境注入 `BERTH_ENROLL_URL`；
- 判断注册请求是否合法（`not_integration`）。

设置来源有三个：模板安装（见第 6 节）、升级回填（见 `UPGRADE.md`）、owner 在服务设置中手动标记
（用于自行部署的 Evumi）。

## 3. HTTP 接口

全部在 `/api/v1` 下，沿用 `docs/API.md` 的约定（cookie 会话、`X-Berth-CSRF`、错误格式、org 作用域）。

### 3.1 Host Contract（每个服务）

基址：`/orgs/{org}/services/{service}/analytics`。

| 方法 | 路径 | 角色 | 说明 |
|---|---|---|---|
| GET | `` | viewer | `HostState`（契约） |
| POST | `/connect` | member | `{providerId}` 或 `{url}`，加 `scopes` 和 `returnTo` → `{authorizeUrl}` |
| POST | `/bind` | member | `{siteId}` |
| DELETE | `` | member | 解除绑定；连接保留 |
| POST | `/discover` | member | 立即检测，每个服务每分钟最多一次 |
| POST | `/reports/{card...}` | viewer | 代理 Report API v1 |
| GET | `/site` | viewer | 代理站点摘要 |
| POST | `/collection` | member | P5：`{enabled}` |

`dataDomain` 由 Berth 在服务端决定：生产环境中第一个已验证的自定义域名，没有则用平台域名。
SDK 传来的值一律忽略。

### 3.2 组织级管理

| 方法 | 路径 | 角色 | 说明 |
|---|---|---|---|
| GET | `/orgs/{org}/analytics/providers` | viewer | 提供方列表（含状态） |
| DELETE | `/orgs/{org}/analytics/providers/{id}` | owner | 移除提供方：撤销其所有连接，删除相关绑定；受管实例下次注册时会收到 410 |
| GET | `/orgs/{org}/analytics/connections` | viewer | 连接列表（团队、站点数、状态、授权人） |
| DELETE | `/orgs/{org}/analytics/connections/{id}` | owner | 在 Evumi 一侧撤销令牌（RFC 7009）并删除连接，相关绑定变为 `needs_connection` |

### 3.3 回调与公开端点

| 方法 | 路径 | 鉴权 | 说明 |
|---|---|---|---|
| GET | `/analytics/oauth/callback` | 会话 cookie（SameSite=Lax，顶层 GET 会携带） | 见第 4.2 节 |
| GET | `/integrations/jwks.json` | 公开 | Berth 集成签名密钥（ES256），包含当前和下一把密钥 |
| POST | `/integrations/evumi/enroll` | `Bearer BERTH_CONFIG_TOKEN` | 受管注册（契约 `host-enrollment.md`） |

`docs/API.md` 增加「Service analytics (Evumi)」一节，列出以上接口。

## 4. OAuth 客户端

新建包 `internal/panel/analytics`，归 orchestrator 负责。现有的 `internal/panel/oauth`
是给 CLI 用的 OP（提供方），两者不共用代码路径。

### 4.1 发起

1. `{url}` 输入：规范化为源，只接受 HTTPS；用 `denyPrivate` 风格的拨号守卫抓取 `/.well-known/evumi`
   （把 `internal/panel/notify` 中的实现抽到共享的 `internal/panel/outbound` 包里）。不跟随重定向，
   限时 5 秒，响应上限 64 KiB。要求 `app_url` 的源与输入一致。
2. 已有同一 `app_url` 的提供方就复用；否则做动态注册：
   - `client_name` 为「Berth · {org 名称}」；
   - `redirect_uris` 为 `[{panel}/api/v1/analytics/oauth/callback]`；
   - 认证方式：Evumi 支持时用 `private_key_jwt`，`jwks_uri` 指向面板，否则用 `client_secret_basic`；
   - `software_id` 为 `evumi-analytics-host`。
3. 生成事务和授权地址（契约 `host-contract.md` 的「发起授权」）。`returnTo` 只接受以
   `/o/{org}/services/{service}/analytics` 开头的相对路径。

受管提供方的地址来自注册，Berth 访问它时走自己的入口（见第 5 节），不受「拒绝内网地址」规则的限制。
外部提供方必须是公网地址。

### 4.2 回调

严格按契约中的顺序执行：

1. 查找事务并原子地标记为已使用；
2. 校验会话用户和组织成员身份；
3. 校验 `iss`，用 code 换取令牌（带 PKCE verifier 和客户端认证）；
4. 调用 `GET /api/sdk/v1/grant`，校验 `instanceId`；
5. upsert 连接，然后自动绑定；
6. 写审计 `analytics.connect`，最后重定向。

任何一步失败，都重定向到 `returnTo?evumi_connect=failed&evumi_error=<code>`。错误码只能是固定集合中的值，
不带上游的错误信息。授权码和令牌不会出现在任何日志中。

### 4.3 令牌刷新

- 代理请求时，如果访问令牌还有不到 60 秒就过期，先刷新。每个连接用 singleflight，避免轮换中的并发竞争：
  新的刷新令牌先落盘，然后才使用新的访问令牌。
- 后台任务每 6 小时执行一次，刷新那些刷新令牌已使用超过 7 天的连接，使 90 天的滑动窗口一直有效。
- 遇到 `invalid_grant` 或 `unauthorized`：把连接标记为 `reauth_required`，记录 `problem_code`，
  并通知（`notify`）授权人。不会自动重试授权。

### 4.4 报表代理

- 从绑定中取 `site_id`。请求体里任何站点字段都会被丢弃；卡片路径只接受白名单。
- 请求体上限 32 KiB，响应上限 2 MiB，上游超时 15 秒。每个组织最多 16 个并发，每个用户每分钟最多 240 次。
- 上游请求带 `Authorization: Bearer`，响应回传给 SDK 时带 `Cache-Control: no-store`。Berth 不缓存报表。
- 日志只记录卡片名、上游状态码和耗时，不记录请求体、响应体或令牌。

### 4.5 签名密钥

- 系统级 ES256 密钥对，由 `internal/panel/secrets` 生成，并用 KEK 加密保存（`Box.IntegrationSigner()`）。
  `jwks.json` 同时发布当前密钥和下一把密钥，每 90 天轮换一次。
- `private_key_jwt` 的断言：`iss` 和 `sub` 都是 `client_id`，`aud` 为 Evumi 的令牌端点，`jti` 随机，5 分钟有效。

## 5. 受管注册（服务端）

`POST /api/v1/integrations/evumi/enroll` 的处理流程：

1. 用 `BERTH_CONFIG_TOKEN` 的哈希找到（组织、项目、环境），沿用配置令牌的查找逻辑。
   环境不是生产环境时返回 403 `not_production`。
2. 在该项目、该环境中找到 `Integration=="evumi"` 的服务。找不到时返回 403 `not_integration`。
3. `app_url` 的主机名必须是该服务在该环境中已生效的域名（自定义域名或平台域名，通过组织作用域的域名查询确认）。
4. 实例证明：直接连接一个入口节点（不经过公共 DNS），设置 `Host`/SNI 为该域名，请求
   `/.well-known/evumi?enrollment_nonce=…`，用请求中的 `instance_key` 验证 `enrollment_proof`。
5. upsert `analytics_providers`（`kind=managed`）。如果这个服务之前注册的 `instance_id` 与本次不同，
   把旧提供方的连接全部标记为 `reauth_required`，然后用新实例替换。
6. 返回 `client`、`host` 和 `refresh_after`。

`BERTH_ENROLL_URL` 在生成平台变量的地方注入（与 `BERTH_CONFIG_URL`/`BERTH_CONFIG_TOKEN` 同处），
只注入给 `Integration=="evumi"` 的服务，并且只在生产环境。预览环境不会得到这个变量；即使预览环境的服务
设法拿到了，它的配置令牌也会被拒绝。

注册失败不影响部署结果：注册由 Evumi 在部署完成之后发起，与 `deploy.Hooks` 无关。
Berth 在服务的分析设置中展示提供方状态（`unverified`/`active`）和最近一次注册时间。

## 6. 模板

`templates.Template` 增加：

```yaml
integration:
  kind: evumi
  service: app        # 获得 Integration=evumi 标记的服务
```

安装器在创建服务时设置标记。`internal/panel/templates/catalog/evumi.yaml` 增加上述字段，把 app 和 analytics
两个镜像摘要换成第一个支持注册的版本，并同步更新 `EVUMI_VERSION` 的默认值（模板按摘要锁定镜像，
这个变量只起说明作用）。模板中已有的 `BETTER_AUTH_SECRET` 保持只给 Evumi 自己使用，Berth 不读取它。

## 7. 发现（P3）

- 触发：`POST {base}/discover`，或者 `GET {base}` 时状态为 `needs_connection` 且距上次检测超过 24 小时。
  后一种情况在后台异步执行，`GET` 不等待它完成。
- 抓取：经自己的入口抓取生产域名的 `/`，`Accept: text/html`，最多 512 KiB，限时 5 秒，最多跟随
  2 次同主机重定向。只解析 `<script ... data-domain ...>` 的 `src`/`data-api`，以及
  `<meta name="evumi-site">`。解析完立即丢弃 HTML。
- 验证：每个候选的源都要抓取 `/.well-known/evumi` 来确认它确实是 Evumi（外部地址走 SSRF 守卫），
  未通过验证的候选直接丢弃。
- 已连接时还有一条更可靠的路径：用连接调用 `GET /api/sdk/v1/sites?domain=`，得到 `match` 和 `dataStatus`。
  这对 npm 打包接入同样有效。
- 状态区分：
  - `discovered`：页面上有脚本，或候选已通过验证；
  - `authorized`：已经有一个能读到匹配站点的连接；
  - `receiving`：匹配站点的 `dataStatus=receiving`。
- 没有检测到不等于没有接入：P5 的采集开关在 `unknown` 状态下要求用户确认，不会自动注入。

## 8. 采集注入（P5）

### 8.1 开启流程（`POST {base}/collection {enabled:true}`）

1. 检测状态为 `discovered` 或 `receiving`（网站已经自行接入）时，返回 409 `analytics_already_collecting`，
   界面提示「已检测到网站自行接入，无需开启」，并把 `collection_mode` 设为 `self`。
2. 连接缺少 `sites:write` 时，返回 409 `analytics_scope_required`，SDK 引导用户追加授权。
3. 写入 `collection_state=pending`，然后由对账任务完成：
   - 调用 `POST /api/sdk/v1/sites`（`externalRef=berth:{org}:{service}`，域名用服务端决定的 dataDomain）；
   - 写入绑定；
   - 设置 `collection_mode=host`、`collection_state=active`；
   - 触发路由刷新。

   每一步都是幂等的，失败后可以从中间恢复。
4. 关闭时把 `collection_mode` 设为 `off` 并刷新路由。注入随路由表撤下。缓存中保存的是未注入的原文，
   所以不会残留旧的注入内容。

### 8.2 Edge 配置

- `core.AnalyticsProfile{ScriptURL, DataDomain, DataAPI, Version}`，挂在 `routing.EdgeHost.Analytics` 上，
  proto 中对应 `EdgeHost.analytics`。
- 只有满足以下条件的主机才会得到这个配置：属于 `collection_mode=host` 的绑定服务，并且是该服务**生产环境**的域名。
  因此预览环境天然被排除。
- 有配置的主机会经过 Edge，和 WAF、Script 插件的路由条件一致。这会给这些主机增加一跳，
  所以只在用户明确开启采集后才发生。

### 8.3 注入规则

在现有 `injectToolbar` 的基础上，把注入器泛化为可以插入多个片段，并沿用它已有的限制：

- 只处理 200 GET 的 `text/html`，不处理附件；
- 只处理 identity 或 gzip 编码（gzip 边读边解码）；
- 流式处理，只暂存最后一个 `</body>` 之后的内容；
- 受全局注入并发预算 `MaxInjecting` 限制，超出预算时原样透传。

新增的跳过条件（跳过时原样透传，并按原因计数）：

| 条件 | 计数原因 |
|---|---|
| `Cache-Control` 含 `no-transform` | `no_transform` |
| 存在 `Content-Security-Policy`，其 `script-src`（或回退到 `default-src`）不允许脚本源，或 `connect-src` 不允许事件上报地址 | `csp` |
| 在 `</body>` 之前已经出现带 `data-domain` 的 `<script>`，或 `<meta name="evumi-site">` | `existing_tracker` |
| 应用的响应头带 `X-Berth-Analytics: off` | `opt_out` |
| 超出注入预算 | `budget` |

- 第一版不改写 CSP，只跳过并计数。分析设置页会显示「因 CSP 跳过 N 次」，并给出需要在 CSP 中放行的源。
- 缓存命中和未命中都在出站时注入；缓存中存的是上游原文。因此注入配置的版本变化不需要清缓存，
  关闭采集后也不会残留。P5 需要确认 `serveCached` 路径可以接入流式注入器。
- 注入失败（例如解码错误）时，只影响这一次注入：把剩余字节原样转发，不改变状态码。
- 每个主机按原因统计注入和跳过的次数，随心跳上报给面板，在分析设置中展示。

### 8.4 多域名

服务生产环境的所有域名都注入同一个 `data-domain`（站点域名），数据归入同一个站点，
通过 hostname 维度区分各个域名。Berth 不会把不同服务合并到同一个站点。用户确实需要合并时，
只能手动把另一个服务绑定到已有站点，这只影响读取，不会触发站点创建。

## 9. Web

- 新增路由 `web/src/routes/o.$org.services.$service.analytics.tsx`，懒加载，内容为
  `<EvumiProvider client={createHostClient({base, fetch: apiFetch})}>`。语言和主题跟随面板设置。
- 组织设置中新增「分析服务」页，包含提供方、连接和绑定三个列表。
- `web/package.json` 锁定 `@evumi/analytics-react` 的精确版本。

## 10. 安全清单（对照 `AGENTS.md` 的硬规则）

| 规则 | 做法 |
|---|---|
| 2 组织作用域 | 第 2 节中的表全部走 `Org()`；`auth_tx` 例外，理由见第 2.5 节；补跨租户测试 |
| 3 变量默认隐藏 | 令牌和客户端密钥不是变量，不出现在任何 API 中；只用 `SealOrgSecret` 加密保存 |
| 5 日志脱敏 | 不记录令牌、授权码、PKCE 或报表内容；`BERTH_CONFIG_TOKEN` 已经在脱敏列表中 |
| 7 预览隔离 | 注入变量、注册和采集注入都只发生在生产环境 |
| 出站请求 | 外部地址经过 `internal/panel/outbound` 的 SSRF 守卫；受管地址只走自己的入口 |
