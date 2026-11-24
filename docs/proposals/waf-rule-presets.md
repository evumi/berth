# 方案：WAF 预设规则

> 状态：**后端已实现 WP0、WP1、WP2a、WP2b、WP4**（规则和预设目录在 `internal/core/wafrules.go`、`wafpresets.go`；面板接口 `internal/panel/api/waf_rules.go`；edge 判定 `internal/agent/edge/wafrules.go`；限速 `internal/agent/edge/wafrate.go`；事件合并 `wafplugin.Manager.Event`；能力位 `Hello.waf_rules`、`Hello.waf_rate_limit`）。与方案不同之处：条件字段和操作符按第 2.0 节实现；限速预设（`login-rate-limit`、`signup-rate-limit`、`api-rate-limit`）已可应用（`core.WAFRateLimitSupported` 为真；构建不支持时仍返回 501）；没有数据库迁移（规则在 `project_waf.settings` 的 JSON 里）；规则的"更新"只提示（`rule_updates`），没有一键更新接口。WP2b 与方案不同之处：事件合并放在节点的事件队列里（队列内同键事件加计数，不用 `repeats`，字段叫 `count`，缺省表示 1），所以窗口末尾没有丢计数的问题；限速的 key 还带限额和窗口，限速时被拒绝的请求不计数；没做 `edge_waf_rule_blocks_total`，指标只有 `edge_waf_rate_keys` 和 `edge_waf_rate_overflow_total`；多一个能力位 `waf_rate_limit`（`waf_rules` 的 agent 不一定会计数）。未做：WP3、WP5、WP6、WP7、WP8。事实截至 2026-11-24，基于 `main` b7116ff6。"现状"一节里的"实测"来自一次性的本地测试（直接调 `wafengine.Engine.Inspect`，block 模式，paranoia 1，默认阈值 5，未提交），不是实机数据；实机验证见第 5 节。

## 结论先行

- **今天的 WAF 没有"规则"这个概念。** 它是 Coraza + OWASP CRS，项目只能调 paranoia、阈值、请求体上限、响应头检查和"排除某条 CRS 规则"（`internal/core/waf.go:40`）。所以"预设规则"不能往现有模型里填东西，要先加一层自定义规则。
- **CRS 已经覆盖了大部分攻击特征，预设不重复造。** 实测 sqlmap/nikto UA、`/.env`、`/.git/config`、`.bak`/`.sql` 备份、路径穿越、SQL 注入、XSS、命令注入、Log4Shell、SSRF 元数据地址在 PL1 全部被拦（第 1.5 节表）。预设只补 CRS 没有的：CMS 和管理工具探测路径、管理端 IP 白名单、国家、限速、方法限制、AI 爬虫，以及一个**修正**：CRS 默认把 PUT/PATCH/DELETE 当攻击（见 W1）。
- **自定义规则在 edge 里用 Go 判定，不生成 SecLang。** 理由：Coraza 里 `initcol` 是空实现，做不了限速；国家判定用的 `GeoLocator` 本来就在 edge；规则不进 Coraza 就不改插件协议、不触发 CRS 重编译、插件没跑时规则照样生效。AGENTS.md 硬规则 1 的精神也一致：不拼规则字符串。
- **预设是代码里带版本的目录；"应用"就是复制成普通的、可编辑的规则，带来源标记，不跟随 Berth 升级自动变化。** 这和通知模板（"使用示例"把 JS 复制进编辑器，用户保存、激活）一致；而且 WAF 规则会拦流量，Berth 版本升级不能悄悄改变拦截行为。有新版本时只在规则上提示"有更新"，由用户决定。
- **限速是每个入口节点各算各的。** 两个入口节点同时服务同一个域名时，最坏有效上限是"限额 × 节点数"。第一期接受这一点并写进文档，实机测试量化它（第 5 节）；不做跨节点同步。
- **现状里发现 5 个问题**（第 1.6 节），最重要的是 W1：block 模式下，所有 PUT/PATCH/DELETE 请求和 `text/plain`、`application/octet-stream` 请求体都被 CRS 默认规则拦成 403，而且没有任何设置能改。

## 1. 现状

### 1.1 请求路径

| 环节 | 事实 | 位置 |
|---|---|---|
| 顺序 | gate（预览保护）→ WAF 检查 → JS request 规则 → 代理（含缓存）。缓存命中也先过 WAF | `internal/agent/edge/serve.go:134-146` |
| 范围 | 只有 edge 代理节点会检查；域名的 WAF 策略随路由下发，每个域名一份 JSON | `internal/panel/routing/render.go:668`，`proto/agent/v1/agent.proto:1324` |
| 检查内容 | 方法、URI（路径+查询，去掉分享令牌参数）、请求头（去掉 gate cookie）、请求体前缀（默认 128 KiB，超出部分不检查也不拒绝） | `internal/agent/edge/waf.go:116-183` |
| 谁来判定 | 独立进程 `berth-waf`（Coraza v3.8.1 + CRS v4.25.0），经 Unix socket 调用；edge 只执行结论 | `internal/wafengine/engine.go`，`internal/wafwire/wire.go` |
| 失败策略 | 超时、插件没跑、容量满：按 `fail_mode` 放行或 503 | `docs/WAF.md` "Enabling and effective policy" |

### 1.2 规则放在哪里、怎么到 edge

- **配置：** `core.WAFSettings` 按项目存一行 JSON（SQLite `project_waf.settings` BLOB，Postgres 基线里是 BYTEA），经 `OrgStore.WAFSettings` 读取，所以天然按组织隔离（`internal/panel/store/sqlite/waf.go:12`）。生产和预览环境各有开关、模式（log/block）、paranoia、fail_mode、`response_headers`。
- **生效策略：** `core.EffectiveWAF(platform, settings, envKind, repo)` 合并出每个域名一份 `WAFProfile`，ID 是整份 JSON 的 SHA256（`internal/core/waf.go:209-239`）。`panel/waf.Manager.EdgeInput` 对每个域名算一份，放进 `EdgeHost.WAF`，序列化成 `waf_profile_json` 下发（`internal/panel/waf/manager.go:384-449`）。
- **仓库配置：** 成员打开 `allow_repo_config` 后，`berth.json` 的 `waf` 段可以要求 block 模式、提高 paranoia、追加排除项；fork 预览一律忽略。
- **到引擎：** agent 把所有域名的 profile 发给插件 `/configure`，每个不同的 profile 编译成一个独立的 Coraza+CRS 实例，最多 32 个（`docs/WAF.md` "Bounds"）。

### 1.3 匹配能力

| 能做 | 不能做 |
|---|---|
| 整套 CRS：SQLi、XSS、路径穿越、RCE、PHP/Java 注入、协议检查、扫描器 UA 名单、受限文件和扩展名，按 paranoia 1–4 分级，累计分数超过阈值（默认 5）才判定 | 自定义规则（路径、方法、UA、请求头、IP/CIDR 的任何条件） |
| 排除某条 CRS 规则：全局，或限定路径前缀（字面前缀）和目标（`ARGS:x`、`REQUEST_COOKIES:x`、`REQUEST_HEADERS:x`） | 限速：Coraza v3.8.1 的 `initcol` 是空实现（`coraza/v3@v3.8.1/internal/actions/initcol.go`），edge 里也没有限速代码 |
| 响应头阶段检查（状态码、响应头），按环境开启 | 按国家判定：`GeoLocator` 只用于地理路由（`internal/agent/edge/geo.go:11`），WAF 不用 |
| 请求体：表单、JSON、XML、multipart | 按 IP 白名单或黑名单 |
| | 调整 CRS 的方法白名单和请求体类型白名单（见 W1） |

### 1.4 动作、日志、事件

- **动作：** 只有 allow / log / block（`internal/wafengine/engine.go:298` `verdict`）。命中 CRS 规则但没到阈值是 log；到阈值是拦截候选；环境是 block 模式且平台允许 block 时才真正拦，回 Berth 的 403 页（`WAF_BLOCKED`，`internal/errorpage/errorpage.go:38`）。
- **事件：** 命中的 log/block 请求产生一条事件，只含固定的规则 ID、动作、请求 ID、主机、方法、客户端 IP，不含路径和参数名（隐私约束）。`verdict` 只报 ID ≥ 900000 且带 `attack-` 标签的规则，所以 949110 这类评分汇总规则不出现。节点上最多排 1000 条，每次心跳取走 700 条，面板按组织保留 7 天、10 万行（`internal/agent/wafplugin/manager.go:339`，`docs/WAF.md`）。
- **计数：** 节点的 `blocked`、`logged`、`blocked_24h` 在 `wafplugin.Manager.Inspect` 里累加（`manager.go:319-325`），不是在 `Event()` 里。
- **接口：** `GET/PUT .../waf`、`POST .../waf/exclusions`、`DELETE .../waf/exclusions/{id}`、`GET .../waf/events`（可按 `rule_id` 过滤，范围 900000–999999）、`GET .../waf/stats`（`internal/panel/api/waf.go`）。CLI 在 `cli/catalog/specs_extensions.go:9-30` 有对应命令。
- **界面：** 项目设置的"防火墙"卡片，分段控件三栏：保护、排除项、事件（`web/src/components/waf-settings.tsx:131`）。事件里每条命中规则只显示数字 ID 和一个"排除 ID"按钮。

### 1.5 实测：今天什么会被拦

方法：`wafengine.Engine.Inspect`，block 模式，PL1，阈值 5；PL2 下同样的请求结果一致，另有说明的除外。进程内耗时约 0.15–0.65 ms/次（不含 socket、JSON 和 edge，PL2 略高于 PL1）。

| 请求 | 结果 | 规则 |
|---|---|---|
| 干净的 `GET /` | 放行 | |
| `sqlmap/1.7`、`Nikto` UA | **拦** | 913100 |
| `/.env`、`/.git/config`、`/db.sql.gz` | **拦** | 930130 |
| `/backup.sql`、`/index.php.bak` | **拦** | 920440 |
| `?name=../../etc/passwd`（含 `%2e%2e%2f` 编码） | **拦** | 930100/930110/930120 |
| `UNION SELECT`、`' OR '1'='1`、`SLEEP(5)` | **拦** | 942xxx |
| `<script>`、`onerror=` | **拦** | 941xxx |
| `;cat /etc/passwd` | **拦** | 930120 932160 |
| 请求头里的 `${jndi:ldap://…}` | **拦** | 944150 |
| `?url=http://169.254.169.254/…` | **拦** | 931100 934110 |
| `/wp-login.php`、`/wp-admin/`、`/xmlrpc.php`、`/phpmyadmin/` | 放行 | CRS 没有 |
| `/actuator/env`、`/server-status`、`/cgi-bin/` | 放行 | CRS 没有 |
| `curl/8`、`python-requests` UA | 放行 | CRS 没有 |
| 没有 UA | PL1 放行；PL2 只记录（920320，2 分） | |
| **`PUT`、`PATCH`、`DELETE`、`TRACE`** | **拦** | **911100** |
| **`POST`，`Content-Type: text/plain` 或 `application/octet-stream`** | **拦** | **920420** |
| `POST` JSON（测试请求没带 `Content-Length`） | 记录 | 920180（3 分） |

在同一个测试里临时加了 5 条自定义 SecLang 规则（探测路径、管理路径 IP 白名单、方法、AI 爬虫 UA、无 UA）并设 `tx.allowed_methods`，PUT 就放行了，自定义规则的 ID 也能出现在 `verdict` 里。这说明引擎侧做得到，但本方案没有选这条路（第 3.3 节）。

### 1.6 问题和缺口

| # | 严重度 | 问题 | 证据 |
|---|---|---|---|
| W1 | 高 | **block 模式下 REST API 不可用。** CRS 默认 `tx.allowed_methods` 是 `GET HEAD POST OPTIONS`，规则 911100 单条 5 分，等于默认阈值 5，PL1 就拦；`tx.allowed_request_content_type` 只有 6 种，`text/plain`、`application/octet-stream`、`application/x-ndjson`、`application/vnd.api+json` 都被 920420 拦。profile 里没有设置这两项的字段，只能给 911100/920420 加全局或按路径的排除项。log 模式下则每个 PUT/DELETE 都产生一条噪声事件 | 实测（1.5 节）；`internal/wafengine/engine.go:103-119` 没有对应 `setvar`；`REQUEST-901-INITIALIZATION.conf` 的默认值 |
| W2 | 中 | **profile ID 把所有字段都算进哈希，导致无谓的重编译。** `compile` 只用 Paranoia、AnomalyThreshold、BodyLimitKB、Exclusions、ResponseHeaders，但 ID 还包含 Block、FailClosed、TimeoutMS 和 ClientIP（Cloudflare 模式下含整份 CF 地址段）。后果：把 log 改成 block、改超时、CF 地址段每日变化，都会让相关 profile 重新编译一个 CRS 实例，并占用 32 个名额。编译耗时和峰值内存没有测量 | `internal/core/waf.go:234-238`，`engine.go:97-144`；`docs/WAF.md` 说编译 CRS 需要约 2 GiB 虚拟地址空间 |
| W3 | 中 | **事件没有去重或合并。** 每个被拦或记录的请求一条事件。扫描器每秒几百个请求，节点队列（1000）很快满，之后只增加 `dropped` 计数，已入库的有用事件也被每组织 10 万行的上限挤掉。预设里的探测路径和限速规则会让这个问题更常见 | `wafplugin/manager.go:328-336`、`:339` |
| W4 | 低 | **注释和文档里写了不存在的东西。** `EdgeHost.guarded` 的注释和 ARCHITECTURE 里都说"block-mode WAF with its rules, rate limits and IP rules"，代码里没有规则、限速或 IP 规则 | `internal/panel/routing/edge.go:148-150`，`docs/ARCHITECTURE.md`（gRPC 一段） |
| W5 | 低 | **事件和审计太薄。** 事件列表只有数字 ID，没有规则名；API 支持 `rule_id` 过滤，网页和 `wafAPI.events` 没用；`project.waf.update` 审计不带任何内容，看不出谁把 log 改成了 block | `web/src/lib/waf.ts`，`internal/panel/api/waf.go`（`s.audit(…, nil)`） |
| W6 | 待验证 | **分块请求可能触发 920180。** edge 转给 WAF 的头是 `r.Header`，分块传输（HTTP/2 经 Traefik 转 HTTP/1.1 时可能出现）没有 `Content-Length`，920180（3 分）会命中；再叠加 PL2 的 920320（无 UA，2 分）就是 5 分，等于阈值 | 1.5 节最后一行；未在实机上看到 |

## 2. 预设清单

### 2.0 规则格式

规则是数据，不是 SecLang 或脚本。一条规则：

```json
{
  "id": "wfr_…",              // 面板分配
  "code": 970001,             // 面板分配，项目内单调递增、不复用，范围 970000–979999；事件里报的就是它
  "name": "WordPress probes", // ≤ 100 字节，用户可改
  "enabled": true,
  "action": "block",          // log | block
  "scope": "all",             // all | production | previews
  "conditions": [             // 全部成立才命中；一个条件的 values 之间是"或"
    {"field": "path", "op": "under", "values": ["/wp-admin"], "not": false}
  ],
  "rate": {"requests": 10, "window_seconds": 60},  // 可选：条件成立的请求才计数，超限才算命中
  "preset": {"id": "wordpress-probes", "version": 1}  // 来源，仅提示
}
```

| 字段 | 操作符 | 值 |
|---|---|---|
| `path` | `equals`、`under`（等于，或在其目录下：`/admin` 匹配 `/admin`、`/admin/x`，不匹配 `/administrator`）、`prefix`（字面前缀）、`suffix`、`contains` | 以 `/` 开头的字面量 |
| `method` | `in` | `GET HEAD POST PUT PATCH DELETE OPTIONS TRACE CONNECT` |
| `user_agent` | `contains`（不分大小写）、`empty` | 字面量 |
| `client_ip` | `in` | IP 或 CIDR |
| `country` | `in` | ISO 3166-1 alpha-2 |

- **路径规整化**（先于匹配）：百分号解码两次、`\` 当 `/`、折叠 `//`、`/./`、`/../`、去掉每一段里 `;` 之后的参数（Java 后端会忽略它）、去掉尾部 `/`、转小写。含 NUL 的路径直接按命中处理。
- **`not`：** 对该条件取反。`client_ip` 和 `country` 在"未知"时（地址解析不了、没有国家库、国家查不到）条件为假，不论有没有 `not`，也就是**未知永远不会被拦**。
- **规则里没有正则。** 所有值都是字面量，所以没有 ReDoS，也没有拼接字符串的问题。
- **上限：** 每项目 50 条规则；每个条件最多 100 个值，每个值 ≤ 128 字节；规则总 JSON ≤ 40 KiB（profile 在 edge 的解码上限是 64 KiB，`internal/agent/edge/waf.go:248`）；限速 1–10000 次、1–3600 秒。
- **动作语义：** `block` 只在环境是 block 模式且平台允许 block 时才真正拦，否则当 log。非限速规则回 403，限速规则回 429 加 `Retry-After`。

### 2.1 目录

"默认选中"指"添加推荐规则"一键里预选的，**没有任何预设会被自动应用**。所有预设应用后都先落在它的默认动作上，而新启用的环境本来就是 log 模式，所以不会立刻拦人。

| ID | 做什么 | 默认动作 | 默认选中 | 误伤风险 | 判定层 |
|---|---|---|---|---|---|
| `rest-api-compat` | 允许 PUT/PATCH/DELETE 和常见 API 请求体类型（修 W1） | 设置，不是规则 | 是 | 低：TRACE、CONNECT 仍拦 | 引擎 |
| `dotfile-probes` | 拦路径里带 `/.` 的请求，`/.well-known` 除外 | block | 是 | 低：应用自己用点开头的目录会被拦 | edge |
| `wordpress-probes` | 拦 `/wp-admin`、`/wp-login.php`、`/wp-content`、`/wp-includes`、`/xmlrpc.php` | block | 是 | 低；**应用本身是 WordPress 时不要用** | edge |
| `admin-tool-probes` | 拦 phpMyAdmin、Adminer、Tomcat manager 等管理工具路径 | block | 是 | 低 | edge |
| `backup-archive-probes` | 拦 `/backup.zip`、`/www.tar.gz`、`/db.7z` 这类常被猜的归档文件名（CRS 只管 `.bak`、`.sql` 等扩展名） | block | 是 | 低：只匹配 14 个常见名字 × 6 个扩展名，不是所有 `.zip` | edge |
| `framework-debug` | 拦 `/actuator`（`/actuator/health` 除外）、`/server-status`、`/debug/pprof`、`/_profiler`、`/telescope` 等 | block | 否 | 中：这些端点有时是应用故意暴露给外部监控的 | edge |
| `script-clients` | 记录 `python-requests`、`curl`、`Go-http-client`、`okhttp` 等脚本客户端 | log | 否 | **高**：webhook、集成方、监控都用这些 UA，所以只记录 | edge |
| `ai-crawlers` | 拦 GPTBot、ClaudeBot、CCBot、Bytespider、PerplexityBot、Amazonbot 等 AI 抓取器 | block | 否 | 属于策略选择，不是安全问题；可能影响 AI 搜索里的可见性 | edge |
| `empty-user-agent` | 记录没有 UA 的请求（CRS 只在 PL2 记录，且只有 3 分） | log | 否 | 中：部分健康检查和老客户端不带 UA | edge |
| `login-rate-limit` | 登录接口每 IP 每分钟最多 10 次 POST | block（429） | 是 | 中：公司或学校出口 IP 共享时会误伤；路径要对上应用的登录地址 | edge |
| `signup-rate-limit` | 注册、重置密码接口每 IP 每分钟最多 5 次 POST | block（429） | 否 | 中，同上 | edge |
| `api-rate-limit` | `/api` 下每 IP 每分钟最多 600 次 | log | 否 | 中：服务端对服务端的调用经常来自同一个 IP，所以先只记录，看过事件再改 block | edge |
| `admin-allowlist` | 指定路径只允许指定 IP/CIDR 访问 | block | 否（要填参数） | 中：把自己锁在外面；动态 IP 不适用 | edge |
| `ip-denylist` | 拦指定 IP/CIDR | block | 否（要填参数） | 低 | edge |
| `country-block` | 拦指定国家 | block | 否（要填参数） | 中：VPN 和代理用户会被误判；**需要入口节点装了地理库**（第 4 节） | edge |
| `country-allow` | 只放行指定国家，已知的其他国家拦 | block | 否（要填参数） | 中，同上 | edge |
| `readonly-paths` | `/static`、`/assets`、`/public` 下拒绝 POST/PUT/PATCH/DELETE | block | 否 | 低 | edge |

**CRS 已覆盖，不做预设：** 扫描器 UA（913100）、`.env`/`.git`/`.htaccess` 等受限文件（930130）、`.bak`/`.sql`/`.log` 等扩展名（920440）、路径穿越（930100/930110）、SQLi（942xxx）、XSS（941xxx）、命令注入（930120/932xxx）、Log4Shell（944150）、SSRF 元数据地址（931100/934110）。界面里的"内置防护"只列名字和说明，不提供开关。

### 2.2 每个预设的定义

以下是应用后落到项目里的规则（省略 `id`、`code`、`enabled`、`scope`、`preset`）。`<param>` 是应用时要填的参数。

```jsonc
// rest-api-compat：项目设置，不是规则。引擎据此多设两项 CRS 变量
{"api_compat": true}
//   tx.allowed_methods              = GET HEAD POST OPTIONS PUT PATCH DELETE
//   tx.allowed_request_content_type = 默认 6 种 + text/plain, application/octet-stream,
//     application/x-ndjson, application/graphql, application/vnd.api+json,
//     application/merge-patch+json, application/json-patch+json

// dotfile-probes
{"name":"Dotfile probes","action":"block","conditions":[
  {"field":"path","op":"contains","values":["/."]},
  {"field":"path","op":"under","values":["/.well-known"],"not":true}]}

// wordpress-probes
{"name":"WordPress probes","action":"block","conditions":[
  {"field":"path","op":"under","values":["/wp-admin","/wp-login.php","/wp-content","/wp-includes","/xmlrpc.php"]}]}

// admin-tool-probes
{"name":"Admin tool probes","action":"block","conditions":[
  {"field":"path","op":"under","values":["/phpmyadmin","/pma","/myadmin","/mysqladmin","/dbadmin","/adminer","/adminer.php","/manager/html","/jmx-console","/web-console","/solr"]}]}

// backup-archive-probes：值由目录里的构造函数生成：
//   {backup,backups,site,www,wwwroot,website,dump,database,db,public_html,html,web,app,source} × {.zip,.tar,.tar.gz,.tgz,.rar,.7z}
{"name":"Backup archive probes","action":"block","conditions":[
  {"field":"path","op":"equals","values":["/backup.zip","/backup.tar.gz","/www.zip","/db.7z","…共 84 个"]}]}

// framework-debug
{"name":"Framework debug endpoints","action":"block","conditions":[
  {"field":"path","op":"under","values":["/actuator","/server-status","/server-info","/cgi-bin","/debug/pprof","/_profiler","/telescope","/_debugbar","/elmah.axd","/trace.axd"]},
  {"field":"path","op":"under","values":["/actuator/health"],"not":true}]}

// script-clients（参数 <paths> 可选，留空就是全站）
{"name":"Script clients","action":"log","conditions":[
  {"field":"user_agent","op":"contains","values":["python-requests","python-urllib","go-http-client","okhttp","libwww-perl","scrapy","aiohttp","httpx","node-fetch","axios","curl/","wget/","java/","php/"]}]}

// ai-crawlers（名单随目录版本更新，截至 2026-11）
{"name":"AI crawlers","action":"block","conditions":[
  {"field":"user_agent","op":"contains","values":["gptbot","claudebot","claude-web","anthropic-ai","ccbot","bytespider","perplexitybot","amazonbot","meta-externalagent","diffbot","petalbot","imagesiftbot","omgilibot","youbot","cohere-ai"]}]}

// empty-user-agent
{"name":"Empty user agent","action":"log","conditions":[{"field":"user_agent","op":"empty"}]}

// login-rate-limit（参数 <paths> 默认下面这些）
{"name":"Login rate limit","action":"block","conditions":[
  {"field":"path","op":"equals","values":["/login","/signin","/sign-in","/session","/auth/login","/api/login","/api/auth/login","/users/sign_in"]},
  {"field":"method","op":"in","values":["POST"]}],
 "rate":{"requests":10,"window_seconds":60}}

// signup-rate-limit
{"name":"Signup and reset rate limit","action":"block","conditions":[
  {"field":"path","op":"equals","values":["/signup","/sign-up","/register","/api/register","/api/auth/register","/forgot-password","/password/forgot","/password/reset","/api/auth/forgot-password","/users/password"]},
  {"field":"method","op":"in","values":["POST"]}],
 "rate":{"requests":5,"window_seconds":60}}

// api-rate-limit
{"name":"API flood guard","action":"log","conditions":[{"field":"path","op":"under","values":["/api"]}],
 "rate":{"requests":600,"window_seconds":60}}

// admin-allowlist（参数 <paths> 默认 ["/admin"]，<allowed> 必填，至少一项）
{"name":"Admin allowlist","action":"block","conditions":[
  {"field":"path","op":"under","values":["<paths>"]},
  {"field":"client_ip","op":"in","values":["<allowed>"],"not":true}]}

// ip-denylist（<cidrs> 必填）
{"name":"IP denylist","action":"block","conditions":[{"field":"client_ip","op":"in","values":["<cidrs>"]}]}

// country-block（<countries> 必填）
{"name":"Blocked countries","action":"block","conditions":[{"field":"country","op":"in","values":["<countries>"]}]}

// country-allow（<countries> 必填；国家未知时不拦）
{"name":"Allowed countries only","action":"block","conditions":[{"field":"country","op":"in","values":["<countries>"],"not":true}]}

// readonly-paths（<paths> 默认 ["/static","/assets","/public"]）
{"name":"Read-only paths","action":"block","conditions":[
  {"field":"path","op":"under","values":["<paths>"]},
  {"field":"method","op":"in","values":["POST","PUT","PATCH","DELETE"]}]}
```

规则里的 `under` 比 CRS 示例常见的 `@beginsWith /admin` 更严：后者在测试里连 `/administrator` 一起拦了。

## 3. 设计

### 3.1 复制，不链接

| | 复制成普通规则（选定） | 链接到预设，随版本更新 |
|---|---|---|
| 通知模板怎么做 | "使用示例"把 JS 复制进编辑器，用户命名、保存成不可变版本、再激活（`web/src/components/moe-settings.tsx:216-224`，`web/src/lib/moe-examples.ts`） | 没有 |
| 升级时行为变化 | 不会。规则就是用户看到的样子 | 会。Berth 升级可能悄悄多拦一类请求或少拦一类，客户出了 403 找不到原因 |
| 用户改规则 | 直接改，改完就是自己的 | 要么不让改，要么要做"覆盖"层 |
| 存储与迁移 | 规则就是 `WAFSettings` 里的数据，没有新表 | 要存"启用了哪些预设和参数"，还要写版本迁移 |
| 缺点 | 签名类名单（AI 爬虫 UA、探测路径）不会自动变新 | |

选复制。缺点用"版本提示"补：每条规则记 `preset.id` 和 `preset.version`，目录里的版本更大时，规则行上显示一个"有更新"标记，点开看差异，点"更新"就按当前参数重新生成并替换（保留用户改过的名字和启用状态）。没有 `preset` 来源的规则（用户自己建的）不受影响。

### 3.2 数据模型

```go
// internal/core/wafrules.go（新）
type WAFRule struct {
    ID         string          `json:"id,omitempty"`
    Code       int             `json:"code"`
    Name       string          `json:"name"`
    Enabled    bool            `json:"enabled"`
    Action     string          `json:"action"`     // log | block
    Scope      string          `json:"scope"`      // all | production | previews
    Conditions []WAFCondition  `json:"conditions"`
    Rate       *WAFRate        `json:"rate,omitempty"`
    Preset     *WAFRulePreset  `json:"preset,omitempty"`
}
// WAFSettings 增加：
//   Rules        []WAFRule `json:"rules"`
//   NextRuleCode int       `json:"next_rule_code"` // 单调递增，删除规则不回收，旧事件里的 code 不会指到别的规则
//   APICompat    bool      `json:"api_compat"`     // rest-api-compat
// WAFProfile 增加：Rules（按环境种类过滤 scope、去掉 enabled=false 的）、APICompat
// WAFEvent 增加：Repeats int `json:"repeats,omitempty"` // 合并掉的重复次数（3.4）
```

- **`APICompat` 用布尔值，不是方法列表。** 允许的方法和类型由代码里的常量决定，随 CRS 版本一起维护；用户要更细的，用排除项。
- **默认值陷阱：** `OrgStore.WAFSettings` 是先取 `DefaultWAFSettings()` 再把存储的 JSON 反序列化进去（`internal/panel/store/sqlite/waf.go:12-31`）。如果把 `APICompat` 的默认值设成 true，所有已有项目会悄悄变；所以默认 false（和今天的行为一致），由"添加推荐规则"显式打开。`Rules` 在旧数据里是 null，读出来要规整成空数组。
- **规则码 970000–979999：** CRS 4.25 的规则 ID 只用 901、905、911、913、920–922、930–934、941–944、949–956、959、980 这些段，Berth 自己用了 10000–10250、10902、999900/999901；970000–979999 没人用，又落在事件 API 的 `rule_id` 校验范围（900000–999999，`internal/panel/api/waf.go`）和网页的 `^9\d{5}$` 里，事件管线不用改。
- **profile 哈希不含规则。** `EffectiveWAF` 先对"不带 Rules"的 profile 算 ID，再把规则挂上去；agent 把 profile 发给插件前去掉 `Rules`（`wafplugin.Manager.Configure`，`manager.go:255`）。这样改规则不会触发任何 CRS 重编译，插件的"profile id conflict"检查也不会因为规则不同而误判。`APICompat` 影响编译，所以在哈希里。
- **仓库配置第一期不能加规则。** 仓库里的 `berth.json` 能追加排除项（只会放宽），但不能追加拦截规则，否则一次推送就能让线上 403。以后需要再单独评估。

### 3.3 判定放在 edge

`inspectWAF` 里，解析完客户端 IP、缓冲请求体**之前**，并且在 `s.cfg.WAF == nil` 的检查**之前**（`internal/agent/edge/waf.go:116`，那一行会在插件不可用时直接 503 或放行）：

1. 按列表顺序评估规则（路径规整化只算一次）。限速规则只有条件成立才计数。
2. 命中 `log` 的规则，记下 code，继续。
3. 命中 `block` 的规则：如果 `p.Block` 为真，立刻回 403（限速回 429 + `Retry-After`），发事件，返回；否则降级成 log。
4. 没被拦就照旧缓冲请求体、调 Coraza。规则的 log 命中和 Coraza 的命中**合并成一条事件**（`Matches` 上限 32）。

好处：被拦的请求不占引擎名额和请求体缓冲；插件没跑或 `fail_mode: open` 失败时规则照样生效；不需要改插件协议和 `berth-waf` 二进制。

- **计数：** 现在 `blocked`/`logged` 只在 `Manager.Inspect` 里加（`manager.go:319-325`）。edge 里判的规则要给 WAF 接口加一个可选方法（和 `wafCapacityReporter` 同样的模式，`waf.go:23`）来累加，否则节点页的"24 小时拦截数"少算。
- **限速状态：** 64 个分片的内存表，key 是 `规则 code + 客户端`（IPv4 按 /32，IPv6 按 /64），双窗口近似滑动窗口；整个节点最多 10 万个 key（约 10 MiB），满了先清过期的，还满就不再追踪新 key（放行），并计入 `edge_waf_rate_overflow_total`，和 `edge_waf_response_overflow_total` 同一套做法（`docs/WAF.md`）。状态跨路由表更新保留（key 里带限额和窗口，改了就重置）；agent 重启清零。
- **国家：** 用 `s.cfg.Geo.Country`。没装地理插件时 `Geo` 为空，国家条件按"未知"处理，规则不命中。
- **来源 IP：** 用 `resolveClientIP`（`internal/agent/edge/clientip.go:19`），Cloudflare 和自定义代理的信任规则不变。
- **与 JS request 规则：** 先 WAF 规则、再脚本（`serve.go:141-146`），互不冲突。脚本示例里的 `blockPath`、`probePaths` 保留；脚本的好处是能写逻辑，预设的好处是不用写代码，能限速，能看到事件。

### 3.4 事件合并（修 W3）

节点的事件队列里，同一个 `(规则 code 列表, 客户端 IP, 主机, 环境, 服务, 动作)` 的事件，如果排队中的那条不到 10 秒前发生，就并进它，`count` 加一；交给面板之后的事件不再改。`count` 存在事件的 JSON 里，没有表结构变化。CRS 的命中同样适用。（实现与最初"edge 只发第一条、窗口后带 `repeats`"不同：这样结尾不丢计数，也不需要定时器。）

### 3.5 CRS 调整（修 W1）

`compile` 在 `Include @crs-setup.conf.example` 之后、`Include @owasp_crs/*.conf` 之前，当 `APICompat` 为真时多加一条 `SecAction`，设 `tx.allowed_methods` 和 `tx.allowed_request_content_type`。取值全是代码里的常量，不含用户输入。测试里已验证这个位置有效（PUT 放行，TRACE 仍拦）。

### 3.6 接口

沿用现有风格：项目内、需要登录会话或带范围的令牌，成员可写，`Cache-Control: no-store`。

| 方法 | 路径 | 说明 | 范围 |
|---|---|---|---|
| GET | `.../waf/presets` | 目录：ID、版本、分类、默认动作、是否默认选中、风险等级、参数定义、生成的规则。不含任何租户数据 | `projects:read` |
| POST | `.../waf/presets/{id}/apply` | 请求体 `{params, action?}`，生成规则（或设置 `api_compat`）并保存。参数不合法返回 422；规则总数超限返回 409 | `projects:write` |
| POST | `.../waf/rules` | 新建一条自定义规则 | `projects:write` |
| PATCH | `.../waf/rules/{rule}` | 改名、开关、动作、范围、条件 | `projects:write` |
| DELETE | `.../waf/rules/{rule}` | 删除 | `projects:write` |
| GET/PUT | `.../waf` | 设置里多 `rules`、`api_compat`；PUT 沿用"合并到已存设置"的语义 | 不变 |

规则 ID 都从项目的设置里找，项目 ID 先经 `s.org(r).Project`，别的组织的 ID 就是 404。`GET .../waf` 的返回里多一个 `geo_available`（是否有入口节点装了地理库），让界面能提示国家规则不会生效。`internal/panel/api/scopes.go` 要补这几条，CLI 在 `cli/catalog/specs_extensions.go` 补 `waf presets`、`waf preset-apply`、`waf rule-add/update/remove`。

### 3.7 界面

读 `skills/design-system/SKILL.md`，沿用现有部件：`Card` + `CardHeader/CardBody/CardFooter`、`SEC_HEAD/SEC_BODY/SEC_FOOT`、`Segmented`、`TabCount`、`NativeSelect`、`SwitchRow`、`Field`、`Input`、`Callout`、`Badge`、`Button`、`CodeBlock`、`Dialog`。文字要少。

- **位置：** 项目设置的"防火墙"卡片，分段控件从三栏变四栏：保护｜**规则**（带 `TabCount`）｜排除项｜事件。
- **规则栏里再分两个视图（和通知"模板"里的 `Segmented` 一个套路）：**
  - **我的规则：** 列表行，每行一条规则：名字，一行条件摘要（`/wp-admin… · POST · 10 次/分钟`），动作的 `Badge`（拦截 / 仅记录），启用开关，编辑和删除图标按钮。有"有更新"标记。空状态一句话加"添加推荐规则"和"浏览预设"两个按钮。
  - **预设：** 照搬 `moe-settings.tsx:216` 的"示例"布局：左边按分类分组的列表，右边一句话说明、参数输入（`Field` + `Input`，列表值用逗号分隔，和现有 CIDR 输入一样）、生成的规则的预览（`CodeBlock`）、"添加"按钮。已经添加过的预设在列表里标"已添加"。环境已在 block 模式时，"添加"旁出现一个"先只记录"开关，默认开。
  - **规则编辑：** `Dialog`，名字、动作（`NativeSelect`）、范围、条件行（字段、操作符、值）、限速两个数字。保存走 `PATCH`。
- **保护栏：** 增加一个开关"允许 PUT/PATCH/DELETE 和常见 API 请求体"（对应 `api_compat`，两个环境共用）。
- **事件栏：** 自定义规则的命中显示规则名（面板按 code 查当前规则，规则已删除显示"已删除的规则"）；CRS 规则显示一个短名（静态表，覆盖常见的 40 条左右）；加一个按规则过滤的选择（API 已支持）。"排除"按钮只给 CRS 规则，自定义规则给"编辑规则"。
- **提示：** 国家规则且 `geo_available` 为假时用 `Callout` 说明；管理员白名单的参数里显示"当前 IP"，避免把自己锁在外面。
- **文案：** `web/src/i18n/extensions.ts` 的 `waf.project` 加中英文；预设标题和说明用 ID 做 key（和 `moe.examples` 一样，目录本身语言无关）。
- **mock：** `web/src/mock/waf.ts` 加预设目录和规则 CRUD，供 e2e 和预览用。

### 3.8 组织隔离和审计

- 规则在 `project_waf.settings` 里，只能经 `OrgStore.WAFSettings/PutWAFSettings` 读写，已经按 `org_id` 过滤；每个新接口在 `internal/panel/store/sqlite/crosstenant_test.go` 和 API 测试里补"别的组织的项目 / 规则 ID → 404"。
- 审计（不记模式和值）：`project.waf.preset_apply`（预设 ID、版本、生成的 code）、`project.waf.rule_add`、`project.waf.rule_update`（只记改了哪些字段名）、`project.waf.rule_delete`；`project.waf.update` 现在不带内容，顺带补上"环境、模式、paranoia、`api_compat` 是否变了"（修 W5）。
- 规则里没有密钥。路径和 IP 属于配置，不属于变量，所以不适用变量的隐藏规则；事件仍然只含规则码，不含路径或值。

### 3.9 迁移和兼容

- **没有数据库迁移。** SQLite 和 Postgres 的 `project_waf.settings` 都是整块 JSON；新字段缺失时取默认。
- **老 agent：** `decodeWAF` 用普通 `json.Unmarshal`（`internal/agent/edge/waf.go:248`），会悄悄忽略 `rules`。`docs/WAF.md` 已经规定过"不能让未知字段悄悄绕过策略"。所以给 `Hello` 加一个能力位 `waf_rules`（`proto/agent/v1/agent.proto`），面板对没有这个能力的节点：在节点的 WAF 状态和项目的 `routes_warning` 里写明"规则未在该节点生效"，并且对带规则又 `fail_closed` 的域名沿用现有的"老 agent 静态 503"处理。WAF 本来就要求 agent 和 panel 版本一致，所以这只出现在滚动升级的窗口里。
- **`guarded()`：** 带 block 规则的域名要算"edge 在执行东西"（`internal/panel/routing/edge.go:148`），gRPC 路由才会按现有逻辑关闭；同时把 W4 的注释改成真话。

## 4. 失效情况

| 情况 | 行为 |
|---|---|
| 两个入口节点同时服务一个域名 | 限速各算各的，最坏上限是限额 × 节点数；客户端按 DNS 轮询时通常会粘在一个节点上，但不保证。文档写明，实机测量 |
| agent 重启 | 限速计数清零 |
| 没有地理库 | 国家规则永不命中；界面提示 |
| 前面有 Cloudflare / 自定义代理 | 用现有的信任规则解析来源 IP；信任配置错了，限速和白名单都按代理的 IP 算，会整体误伤，所以规则页提示"来源 IP 以防火墙设置为准" |
| 管理员白名单填错 | 自己被锁在外面。参数要求至少一项，界面显示当前 IP；面板和 API 不在 edge 后面，不受影响，可以回面板改 |
| 限速表满 | 放行，计数，agent 日志每分钟最多一条警告 |
| 规则很多 | 每项目 50 条，评估是线性的；基准要求 50 条规则每个请求 ≤ 5 µs（WP2 的基准测试） |
| 动态路径绕过（`//`、`/./`、`%2e`、双重编码、`;x`、大小写、尾部斜杠） | 规整化覆盖，测试里逐项列出；应用自己用了非标准的路径解析时（例如把 `;` 当有意义的字符）规则可能被绕过，文档提醒 |
| 预设版本更新 | 只提示，不改已有规则 |
| 事件洪泛 | 3.4 的合并；节点计数仍然精确 |

## 5. 实机测试方案

**环境：** 面板节点（同时是入口 A）、第二个入口节点 B、一个应用节点（可以和 A 同机）、至少两台云主机当客户端（从云主机或控制节点发请求；上一轮实机测试里操作机的本地代理按 SNI 重新解析域名，覆盖了 `curl --resolve`，见 `docs/REAL-HOST-TEST-2026-11.md`）。应用对任何路径都回 200 并回显收到的头。自定义域名对 A、B 各有一条 A 记录；另做一轮挂在 Cloudflare 后面。工具先用 `curl` 和 `xargs -P`；压测需要 `hey`、`oha` 或 `wrk`，安装前先问用户。结果写进 `docs/WAF-REAL-HOST-TEST-<日期>.md`。

| 组 | 做什么 | 预期 |
|---|---|---|
| T1 基线 | 开平台 WAF，两个入口的插件都跑起来；环境 log 模式，发第 1.5 节整张表的请求 | 全部到达应用（200）；事件里有对应的 CRS ID；`stats` 的 logged 增加 |
| T1b | 同上，改 block 模式 | 表里标"拦"的全部 403 + `WAF_BLOCKED` 页和 `X-Berth-Id`；其余放行；`blocked_24h` 增加 |
| T2 W1 | block 模式下对 JSON API 发 PUT/PATCH/DELETE、`text/plain`、`octet-stream` POST；再打开 `api_compat` | 之前 403（911100/920420），之后 200；TRACE 仍 403 |
| T3 逐个预设 | 17 个预设各自：先 log 再 block，各发正例和反例。例：`/WP-ADMIN`、`//wp-admin/x`、`/%77p-admin`、`/a/../wp-admin`、`/wp-admin;x=1` 必须命中；`/wp-administrator`、`/pricing`、`/.well-known/acme-challenge/x` 不得命中。限速另见 T4 | 命中的有事件、规则名对；log 模式下一律 200；block 模式下 403（限速 429） |
| T4 限速（单节点） | 同一 IP 向 A 连续 15 次 `POST /login` | 前 10 次到应用，第 11 次起 429 + `Retry-After`；等 60 秒后恢复；`GET /login`、另一个 IP 不受影响；IPv6 同 /64 共用计数 |
| T4b 两个入口 | ① 向 A 发 10 次再向 B 发 10 次；② A、B 交替发 30 次；③ 对有两条 A 记录的域名连续发 30 次，用 `X-Berth-Id` 里的节点标识统计每个节点收到几次 | ① 20 次全过；② 每个节点各 10 次后各自 429，总共放行 20 次；③ 记录实际分布和放行总数。结论：有效上限 = 限额 × 节点数，写进文档；如果实测 DNS 分布让误差更大，再评估跨节点方案 |
| T4c | 改路由配置（部署）、重启 agent；挂在 Cloudflare 后面用两个真实客户端各发 | 部署不清零；重启清零；两个客户端计数互不影响（来源 IP 取 `CF-Connecting-IP`） |
| T5 管理白名单、国家 | 用允许和不允许的 IP（含 IPv6）访问；装了地理库后用不同国家的云主机（例如东京和法兰克福）测 country-block/allow；没装地理库时 | 按规则；没装时规则不命中，界面有提示 |
| T6 故障 | 杀掉 `berth-waf`；分别用 `fail_mode` open 和 closed；重启 agent；重启面板；有条件时让一个节点跑老版本 agent | open：CRS 不检查，**规则仍然生效**；closed：503；事件不丢（`waf-state.json`）；老 agent 有警告 |
| T7 洪泛 | 从两台客户端对一条拦截规则以最高速度打 60 秒 | 面板里每个 `(规则, IP)` 约每 10 秒一条；节点 `blocked` 计数精确；`dropped` 不增长；面板响应正常 |
| T8 误报浸泡 | 一个 Next.js 页面应用加一个 REST API、webhook 接收、文件上传，在 log 模式下用真实流量或重放跑数小时 | "默认选中"的预设对正常流量零事件；否则把它们移出默认选中或收紧 |
| T9 性能 | 配置：A 关 WAF、B 只有 CRS PL1（log）、C PL2（block）、D PL1 + 全部预设（约 25 条规则）、E PL1 + 50 条规则。负载：1 KB GET、2 KiB JSON POST、100 KiB POST、缓存命中的静态路径。固定并发 32，另测固定 500 rps | 记录 p50/p95/p99、吞吐、agent 和 `berth-waf` 的 CPU 与 RSS、`timeouts` 计数。验收：D、E 相对 B 的 p50 增加 ≤ 50 µs，p99 增加 ≤ 1 ms；CRS 本身的开销单独记录，文档里写真实数字，不再只说"没有测量" |
| T10 重配置 | 1、8、32 个不同 profile：测 `/configure` 耗时和峰值 RSS；log 改 block、改超时、改 CF 地址段各一次，看是否重编译 | 验证 W2；决定要不要做 3.2 之外的"编译键"优化（WP8） |

限速在 100 万个不同来源时的内存和耗时用 Go 基准测试（WP2），不用实机，因为实机伪造不了足够多的来源 IP。

## 6. 工作包

归属按 `AGENTS.md`：`internal/core`、`proto/`、`docs/`、`store.go` 只有 integrator 改，所以先做 WP0，其余并行。UI 的工作包要在 brief 里写明：先读 `skills/design-system/SKILL.md`，用文中列出的现有部件，完成后在浏览器里和同级页面（通知的"模板"页）对比，浅色、深色、手机宽度。

| 包 | 归属 | 范围和文件 | 测试 | 大小 |
|---|---|---|---|---|
| **WP0 契约** | integrator | `internal/core/wafrules.go`：类型、`Validate`（上限、规则码范围和唯一性、CIDR/国家/方法枚举）；`WAFSettings`/`WAFProfile`/`WAFEvent` 新字段；`EffectiveWAF` 按 scope 过滤、ID 哈希不含 Rules；`internal/core/wafpresets.go`：17 个预设的构造函数和参数校验；`Hello.waf_rules` 能力位（`proto/agent/v1/agent.proto`，`make proto`）；`docs/WAF.md` 初稿 | 每个预设的默认参数通过 `Validate`；改规则不改 profile ID；scope 过滤；上限；旧 JSON 反序列化 | S（约 2 天） |
| **WP1 面板接口** | panel-core | `internal/panel/api/waf.go`（或新文件 `waf_rules.go`）、`api.go` 路由、`scopes.go`、规则码分配、审计、`geo_available`、`PUT` 合并；`internal/panel/deploy/memstore/waf.go` 同步 | API 测试；`crosstenant_test.go` 补规则和预设接口；越权 404；超限 409；审计内容不含值 | M（约 1 周） |
| **WP2a edge 规则判定** | agent-runtime | 新 `internal/agent/edge/wafrules.go`（规整化、条件、国家、CIDR）；`inspectWAF` 接入和事件合并；`wafplugin.Manager.Configure` 去掉 Rules；WAF 接口加计数方法；`errorpage` 加 429 页（该包归属表里没有，列入"Contract changes requested"） | 表驱动：第 4 节的每一种路径变形；每个预设的正反例；与伪造 WAF 的集成；`-race`；基准：50 条规则 ≤ 5 µs/请求 | M（约 1 周） |
| **WP2b 限速和事件合并** | agent-runtime | 新 `internal/agent/edge/wafrate.go`（分片表、双窗口、IPv6 /64、淘汰、过期清理）；事件 10 秒合并；`/_berth/metrics` 增加 `edge_waf_rate_overflow_total`、`edge_waf_rule_blocks_total` | 窗口边界、并发、100 万 key 的内存基准、满表放行、状态跨路由表保留 | M（约 4–5 天），依赖 WP2a |
| **WP3 引擎调整和回归表** | agent-runtime | `internal/wafengine/engine.go`：`APICompat` 的 `SecAction`；**把 1.5 节的实测做成永久测试** `TestCRSCoverage`（表：请求 → 期望规则 ID），升级 CRS 时能看到覆盖范围的变化 | PUT/PATCH/DELETE 放行、TRACE 仍拦、`text/plain`、`octet-stream`；`APICompat` 为假时行为不变 | S（约 1–2 天） |
| **WP4 路由和能力位** | orchestrator | `internal/panel/waf/manager.go` 把规则带进 `EdgeHost.WAF`；`routing/edge.go` 的 `guarded()` 和 W4 注释；`refresher.go` 按 `waf_rules` 能力分变体；节点 WAF 状态的提示 | `internal/panel/routing/waf_test.go`、`manager_test.go`：老节点警告、fail_closed 的 503 | S（约 2 天） |
| **WP5 网页** | web | `web/src/components/waf-settings.tsx`（规则栏、预设视图、规则对话框、事件规则名和过滤、`api_compat` 开关）；`web/src/lib/waf.ts` 类型和接口；`i18n/extensions.ts` 中英文；`mock/waf.ts`；CRS 短名静态表 | vitest（条件摘要、参数校验）；Playwright e2e（添加预设、编辑、事件显示规则名）；浏览器里逐页对比 | M（约 1 周），依赖 WP0 的 JSON 契约，可以用 mock 先行 |
| **WP6 CLI 和文档** | CLI（归属表里没有）/ integrator | `cli/catalog/specs_extensions.go` 加命令；`docs/WAF.md`、`docs/API.md`、`docs/ARCHITECTURE.md`（并改掉 W4 的说法）；本方案并入后删除或标注已实现；`docs/proposals/README.md` | CLI 的 specs 测试 | S（约 2 天） |
| **WP7 实机测试** | integrator + 一个会话 | 执行第 5 节；`scripts/` 下放一个只用 `curl` 的冒烟脚本；写报告 | 报告里的表 | M（约 2 天，不含机器） |
| **WP8（可选）编译键** | agent-runtime + integrator | 修 W2：profile 带一个只含影响编译字段的 `CompileKey`，引擎按它复用实例；Block、FailClosed、超时、ClientIP 不再触发重编译 | 引擎测试：改 Block 不重编译；32 个 profile 名额按 key 计 | S–M，等 T10 的数据再决定 |

**依赖：** WP0 先行；WP1、WP2a、WP3、WP4、WP5 之后并行；WP2b 接在 WP2a 后面；WP6 随各包进行；WP7 最后。**分期：** 想把风险压低，第一期做 WP0、WP1、WP2a、WP3、WP4、WP5 里不含限速和国家的预设（17 个里去掉 `login-rate-limit`、`signup-rate-limit`、`api-rate-limit`、`country-block`、`country-allow`，剩 12 个），第二期做 WP2b 和这些预设。因为这只是排序，推荐一起发，WP2b 是最需要实机数据的部分，在 WP7 里先验证。

**需要 integrator 落的契约变更（给其他归属方的前置）：** WP0 的全部内容；`internal/errorpage` 加 429 页；`wafwire` 不变；`proto` 只加一个能力位。

## 7. 默认决定

按推荐方案定下，不需要逐条确认；不同意哪条直接说。

1. **自定义规则在 edge 里判定，不生成 SecLang。** 原因见结论：做得到限速和国家，不重编译 CRS，插件没跑也生效。
2. **复制，不链接。** 升级不改变拦截行为，和通知模板一致；有新版本时只提示。
3. **规则里只有字面量，没有正则。** 没有 ReDoS，也不用审查用户写的表达式。
4. **没有任何预设自动应用。** "添加推荐规则"是一键预选，用户可以逐条取消；`rest-api-compat` 默认关，因为默认值会被反序列化到已有项目上。
5. **预设落在自己的默认动作上，block 规则在 log 模式的环境里只记录。** 已经在 block 模式的环境，添加时有"先只记录"开关，默认开。
6. **限速每个入口节点各算各的**，不做跨节点同步，文档写明上限是限额 × 节点数；T4b 的数据如果显示不可接受再评估。
7. **仓库配置第一期不能加规则。**
8. **规则码 970000–979999，项目内单调递增不复用。**
9. **事件按 `(规则, IP, 主机, 动作)` 10 秒合并**，节点计数保持精确。
10. **不做"允许"动作和请求头、查询串条件。** 误报用现有的 CRS 排除项处理；以后有需求再加。
11. **W2（编译键）等实机数据再决定**，不放进第一期。
