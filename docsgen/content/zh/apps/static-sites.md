---
nav: 静态站点与 Artifact 发布
summary: 零容器边缘静态站点与 Artifact 托管架构——通过 MCP、CLI、隔离沙箱与在线工作台一键发布交互式原型、文档与数据站点，支持同源服务代理与轻量持久化状态
---
# 静态站点与 Artifact 发布

Berth 静态站点（`kind: "static"`）由入口边缘节点直接以零容器方式托管：运行 `0` 个容器、不占用团队 CPU/内存配额与容器服务数上限。除常规前端构建产物外，它原生支持通过 MCP 工具、CLI、隔离沙箱或控制台工作台，将 AI 生成的交互式网页原型、单文件文档、演示稿、数据表与图表一键发布为带独立 HTTPS 域名、版本快照、访问控制、同源 API 代理与持久化 KV 状态的 Artifact 站点。

## 架构、存储与安全边界 {#architecture}

静态站点归属具体项目，与 HTTP 服务、Worker 和数据库同级管理。每次发布（Web 拖拽、Studio 在线编辑、CLI、MCP、沙箱导出或 Git 构建）都会走同一条不可变构建与分发流水线，并保留完整的 SSE 实时日志与部署历史：

| 维度 | 机制与默认约束 |
|---|---|
| 运行模型 | `kind: "static"`、`port: 0`、`instances: 0`。所有入口节点通过 mTLS gRPC 拉取并校验 SHA-256，本地缓存后直出静态响应，请求路径不依赖存储后端在线。 |
| 产物封装 | 内容寻址的不可变 `.site` 归档包（含 `_berth_manifest.json`）。打包阶段预压缩 Brotli 与 Gzip 变体，并编译 `_redirects` 与 `_headers`。 |
| 归档限额 | 单包最多 `20,000` 个文件、单文件上限 `32 MiB`、成品 `.site` 包上限 `256 MiB`、解压流上限 `512 MiB`。打包器拒绝符号链接、硬链接、设备节点、`..` 路径穿越与保留前缀（`_berth`、`_berth_manifest.json`、`.git`、`.berth`）。 |
| 存储后端 | 默认继承平台或组织配置，可在服务级覆盖：`local`（控制面本地磁盘）、`internal_s3`（项目托管 VaultS3）或 `external_s3`（R2 / S3 / OSS / MinIO）。每个环境默认保留最近 `5` 个快照（可配 `1–50`）用于秒级回滚。 |
| 组织配额 | 独立计入 `max_static_sites`（默认 `100`）与 `max_static_mb`（默认 `1024 MiB`），不消耗 `max_services`。 |
| 等待占位页 | 创建空静态站点后会立即签发生成域名（`<slug>-production.<org>.<base-domain>`）并响应等待页，页面自动轮询 `/_berth/static-ready`，首次发布变为 `live` 后自动刷新进入站点。 |

## 使用 AI 通过 MCP 一键发布 Artifact {#ai-publish}

Berth 内置专用 MCP 工具 `berth_publish_static`，可将 Claude Desktop、Claude Code、Cursor、VS Code 或 Codex 在对话中生成的交互式原型（类似 Claude Design / Claude Artifacts 的单文件或多文件 HTML/CSS/JS/SVG 产物）直接发布到自托管 HTTPS 域名，并实时等待分发完成。客户端接入方法见[连接 MCP](/docs/mcp/connect)。

### 1. 选择接入传输与权限范围

`berth_publish_static` 根据 MCP 传输方式自动适配两种输入通道：

| 传输方式 | 地址 / 命令 | 载荷方式与上限 | 适用场景 |
|---|---|---|---|
| Streamable HTTP | `https://berth.example.com/mcp` | 内联 JSON `files` / `upsert`（`utf8` 或 `base64`），单次请求上限 **1 MiB**；禁止传入本机路径 | 远程客户端（Claude Desktop、托管 Agent）在对话中直接生成并发布单文件 HTML/CSS/JS、Markdown、SVG、JSON/CSV 原型 |
| stdio | `berth mcp` | 支持内联 `files`，**额外支持本机 `dir`**（目录、`.zip`、`.tar.gz` 或单文件，遵循 `.berthignore`），产物上限 **256 MiB** | 本机编码 Agent（Claude Code、Cursor、Codex）构建 Vite / React / Tailwind 项目后直接发布 `./dist` |

所需 OAuth 权限范围：

- **`deploy`**：发布到已有静态站点（`replace` 或 `patch`）。
- **`services:write`**：首次调用时通过 `project` + `name` 自动创建新站点，或修改站点级元数据/路由/TTL/统计设置。
- **`logs:read`**：跟随 SSE 部署流直到 `status: "live"`（缺省时仅返回已受理部署）。
- **`services:read`**：更新前通过 `berth_read` 读取当前快照清单（`static files`）与单文件内容（`static file-read`）。

### 2. 一次性创建并发布交互式原型

:::tabs 选择发布模式
### 远程内联（files）

无需预先在控制台建站，传入 `org`、`project`、`name` 与 `files` 即可原子完成建站、签发域名、打包分发并返回上线 URL：

```json
{
  "tool": "berth_publish_static",
  "arguments": {
    "org": "org_example",
    "project": "prj_example",
    "name": "pricing-calculator",
    "artifact_kind": "site",
    "title": "Pricing Calculator Prototype",
    "description": "Interactive tier estimator generated in design review",
    "tags": ["design", "prototype"],
    "ttl_seconds": 604800,
    "files": [
      {
        "path": "index.html",
        "content": "<!doctype html><html lang=\"zh-CN\"><head><meta charset=\"utf-8\"><meta name=\"viewport\" content=\"width=device-width,initial-scale=1\"><title>Pricing Calculator</title><link rel=\"stylesheet\" href=\"./styles.css\"></head><body><main id=\"app\"></main><script type=\"module\" src=\"./app.js\"></script></body></html>"
      },
      {
        "path": "styles.css",
        "content": ":root{color-scheme:light dark}body{font-family:system-ui,sans-serif;margin:2rem auto;max-width:48rem;padding:0 1rem}"
      },
      {
        "path": "app.js",
        "content": "document.getElementById('app').innerHTML = '<h1>Interactive Artifact</h1>'"
      }
    ]
  }
}
```

二进制资产（PNG、WOFF2、PDF 等）在 `files` 中指定 `"encoding": "base64"` 即可。

### 本机目录（dir）

当本机编码 Agent 使用 Vite、Astro、Next.js 静态导出等构建出 `./dist` 时，直接传 `dir`（支持目录、归档或单文件，最大 256 MiB）：

```json
{
  "tool": "berth_publish_static",
  "arguments": {
    "org": "org_example",
    "project": "prj_example",
    "name": "design-system-preview",
    "dir": "./dist",
    "spa_fallback": true,
    "clean_urls": true,
    "message": "Initial build from local workspace"
  }
}
```

### 增量修补（patch）

多轮修改 Artifact 时，不要每次全量覆盖，改用 `mode: "patch"` 仅提交变更路径，并传入上次确认的 `base_deployment_id` 防止覆盖他人修改：

```json
{
  "tool": "berth_publish_static",
  "arguments": {
    "mode": "patch",
    "org": "org_example",
    "service": "svc_example",
    "base_deployment_id": "dep_reviewed",
    "message": "Adjust mobile card spacing",
    "upsert": [
      {
        "path": "styles.css",
        "content": ":root{color-scheme:light dark}body{font-family:system-ui,sans-serif;margin:1.5rem auto;max-width:48rem;padding:0 1rem}"
      }
    ],
    "delete": ["legacy.css"]
  }
}
```
:::

工具默认跟随部署流并在上线后返回结构化 JSON（包含 `url`、`service_id`、`deployment_id`、`status`、`file_count`、`size_bytes`、`unchanged` 与 `log_tail`）。必须确认 `status === "live"` 后再向用户交付地址；若遇 `409 version_conflict`，先用 `berth_read` 调用 `static files`、`static file-read` 或 `static diff` 对齐线上最新版本，再带新 `base_deployment_id` 重试（仅在明确需要强制覆盖时传 `force: true`）。

### 3. 配置 Agent 指令实现「设计即发布」

Berth MCP 服务端已内置 `publish-static-site` 与 `remix-artifact` 两个标准 Prompt。此外，可以在 `CLAUDE.md`、`AGENTS.md` 或客户端项目指令中加入以下规范，使 Agent 在生成原型、报告或演示页后自动发布到指定项目：

```markdown
When I ask you to create or update a web prototype, interactive artifact, report, or deck:
1. Build self-contained static assets using relative asset paths (`./styles.css`, `./app.js`). Never embed API tokens or secrets in browser files.
2. Publish directly to Berth via `berth_publish_static`:
   - Target `org: "org_example"`, `project: "prj_design"` (or reuse the existing `service` ID during follow-up edits).
   - Over local stdio MCP, build to `./dist` and pass `dir: "./dist"`. Over remote HTTP MCP, pass inline `files` (< 1 MiB total).
   - On follow-up revisions, inspect live files (`static files` / `static file-read`), then call `berth_publish_static` with `mode: "patch"` and `base_deployment_id`.
3. Wait until `status` is `"live"`. If deployment fails, inspect `log_tail` or `berth_logs` before retrying.
4. Put the live HTTPS URL on its own line at the end of your reply.
```

在控制台中打开任意静态站点并点击右上角 **CLI / MCP**，也可直接复制已预填真实 `org`、`service`、`env` 与 `base_deployment_id` 的 CLI 命令、MCP JSON 与提示词。

## 把静态站点做成完整的 Artifact 站点 {#artifact-site}

除了托管标准 HTML/JS/CSS 应用外，Berth 边缘层提供四组能力，让零容器静态站点具备交互式 Artifact 平台所需的自动渲染、状态持久化、后端能力扩展与安全嵌入特性。

### 1. 单文件提升与边缘自动渲染（`artifact_kind` / `auto_viewer`）

- **单 HTML 文件自动提升**：直接上传单个 `.html` 文件（如 `prototype.html`）时，打包器自动将其提升为站点根路径 `/index.html`，访问域名即可直接打开。
- **结构化单文件自动预览**：当发布包中不含 `index.html` 且仅有单个结构化文件时，入口边缘节点会以本地安全模板和严格 `nonce` CSP 直接渲染预览页（单文件预览上限 `256 KiB`，不加载任何外部脚本或远程图片）：

| 文件类型 | 自动 `artifact_kind` | 边缘渲染行为 |
|---|---|---|
| `.md`、`.markdown` | `doc` | 本地 Goldmark 渲染并自动生成侧边标题目录（TOC）；原始 HTML 与非 `http(s)` 链接会被转义剥离 |
| `.csv`、`.tsv`、`.json` | `data` | 自动解析为结构化表格（最多 `200` 行 × `32` 列，单元格上限 `4096` 字节）并提供原文件下载 |
| `.svg` | `diagram` | 安全内嵌矢量图预览页 |
| 图片 / PDF / 音频 / 视频 | `gallery`（需开启 `auto_viewer: true`） | 单文件自适应播放器/查看器；纯媒体多文件目录自动渲染分页画廊（每页 `100` 项） |

若希望关闭上述自动源码渲染而直接提供原始文件，将 `artifact_kind` 设为 `"site"` 即可。服务设置中的 `title` 与 `description` 会自动呈现在边缘预览页头部。

### 2. 零后端持久化状态（`/_berth/state/{key}`）

交互式原型经常需要保存用户偏好、表单草稿、评论或评审勾选状态，但又不想单独部署后端和数据库。只要项目启用了 KV 能力并在静态站点设置中开启 **轻量状态存储**（`state_enabled: true`），边缘节点就会在同一域名下暴露 `/_berth/state/{key}`：

- **存储隔离**：写入项目当前环境的 KV，键前缀为 `artifact:<service_id>:<key>`，**跨版本重新发布后数据依然保留**。
- **接口契约**：
  - `GET /_berth/state/{key}`：读取存储的 JSON（`200`，`application/json`，`Cache-Control: no-store`；不存在返回 `404`）。
  - `PUT /_berth/state/{key}`：写入合法 UTF-8 JSON，单值上限 **64 KiB**，成功返回 `204`（超限 `413`，非法 JSON `400`）。
  - `DELETE /_berth/state/{key}`：删除键，返回 `204`。
  - 键名需匹配正则 `[A-Za-z0-9][A-Za-z0-9_.-]{0,127}`。
- **权限与限流**：
  - `PUT` / `DELETE` 强制同源校验（校验 `Origin` / `Sec-Fetch-Site`）。
  - 默认仅允许通过项目访问保护（Berth Gate）登录的组织成员写入（仅持分享链接无写入权限）；若需向公开访客开放写入，须显式开启 `state_public_write: true`（切勿存放敏感数据）。
  - 入口限流为每 IP 每服务 **60 次读/分钟、20 次写/分钟**（超限返回 `429` 与 `Retry-After`）。

在 AI 生成的前端脚本中直接以同源相对路径读写即可：

```js
// 读取已保存的原型评审状态
const res = await fetch('/_berth/state/review-notes')
const state = res.ok ? await res.json() : { items: [] }

// 写入状态（最大 64 KiB UTF-8 JSON）
state.items.push({ id: crypto.randomUUID(), text: 'Update header contrast' })
await fetch('/_berth/state/review-notes', {
  method: 'PUT',
  headers: { 'Content-Type': 'application/json' },
  body: JSON.stringify(state),
})
```

### 3. 同项目同源后端代理（`proxy_routes`）

当静态 Artifact 需要调用真实业务逻辑、数据库查询或模型 API（避免在浏览器暴露密钥）时，可在站点设置中配置最多 **10 条**同源代理路由，将指定路径前缀转发给同组织、同项目、同环境下的 HTTP 服务或 Worker：

```json
{
  "proxy_routes": [
    { "prefix": "/api/", "service_id": "svc_worker_api", "strip_prefix": true }
  ]
}
```

- 前缀必须以 `/` 开头和结尾，禁止使用保留前缀 `/_berth/`，运行时按最长前缀匹配。
- 目标服务无需配置公网域名（可保持完全内网），浏览器端无 CORS 跨域问题，且代理请求自动继承当前静态站点的 Berth Gate 登录保护与 WAF 策略。
- 面向外部公网暴露私有后端接口时，目标服务仍需自行验证业务鉴权。

### 4. 路由规则、响应头、WASM 隔离与 iframe 嵌入

- **路由选项**：支持 `spa_fallback`（未匹配静态文件且非资产后缀时回退至 `/index.html`）、`clean_urls`（`/about` 自动解析 `/about.html` 或 `/about/index.html`）、`not_found_page`（默认 `/404.html`）以及 `directory_listing`。
- **`_redirects` 与 `_headers`**：既可放在仓库/上传根目录，也可在站点设置的 **路由规则** 中可视化编辑（服务级配置在打包时追加编译，且响应头覆写优先级高于产物内 `_headers`）。如需在浏览器运行 WebAssembly 多线程 / `SharedArrayBuffer`，可在设置中一键添加跨源隔离头（`Cross-Origin-Opener-Policy: same-origin` 与 `Cross-Origin-Embedder-Policy: require-corp`）。
- **外部嵌入**：在静态站点 **文件（工作台）** 顶栏点击「复制嵌入代码」，生成默认隔离的 iframe 片段，可直接嵌入内部文档、Wiki 或看板：

```html
<iframe src="https://pricing-calculator-production.acme.preview.example.com/" title="Berth" width="100%" height="600" sandbox="allow-scripts" loading="lazy" referrerpolicy="no-referrer"></iframe>
```

## CLI、控制台工作台、Git 与沙箱发布 {#workflows}

### CLI 发布与增量补丁

```bash
# 1. 首次发布目录、压缩包或单文件，自动建站并写入 .berth/site.json
berth publish ./dist --org org_example --project prj_example --name docs --spa --clean-urls

# 2. 后续在同一目录直接复用绑定与乐观锁（默认流式输出日志到 stderr，上线 URL 到 stdout）
berth publish -m "Refresh hero layout"

# 3. 仅推送个别变更文件（无需保留完整 dist 目录，JSON 上限 16 MiB）
berth static patch --file index.html=index.html --file assets/chart.png=chart.png --delete old.css -m "Fix chart"

# 4. 查看快照文件、读取内容、对比两个版本差异
berth static files --org org_example --deployment dep_live
berth static file-read --org org_example --deployment dep_live --path index.html
berth static diff --org org_example --service svc_example --from dep_old --to dep_live
```

CLI 与浏览器目录上传共用 `.berthignore` 规则（按路径段执行 Go `path.Match` 语法，自动忽略 `.git`、`.berth` 与系统元数据文件）。当多人或 Agent 并行更新触发 `409 version_conflict` 时，先检查报错提示中的线上 `deployment_id`，再显式传 `--base-deployment-id dep_live` 发布（确认强制覆盖才用 `--force`）。详见 [static publish-files](/docs/commands/static-publish-files)、[static patch](/docs/commands/static-patch) 与 [static diff](/docs/commands/static-diff)。

### 控制台工作台（Studio）

每个静态站点都在项目的 **服务** 视图（画布与卡片）中直接展示，点击进入后拥有与 Worker 对齐的专属导航：

- **概览**：7 天 Edge 流量趋势摘要、全页拖拽上传区（支持文件夹、`.zip`、`.tar.gz` 与单文件）、实时 SSE 部署进度与构建日志、访问控制与有效期状态。
- **文件（工作台 / Studio）**：全屏双栏 CodeMirror 代码编辑器与离线沙箱草稿预览（`sandbox="allow-scripts"` iframe，CSP 禁止外部网络请求），支持桌面/平板/手机视口切换、Prettier 格式化、新建/删除 UTF-8 文本文件（单文件 ≤ 4 MiB），点击「发布变更」走 `PATCH /static-files` 原子上线。
- **发布历史**：查看历次不可变快照文件清单、逐行**对比版本**（并排 / 统一视图）与秒级一键回滚。
- **日志 / 域名 / 流量分析 / 设置**：完整保留部署日志全文检索（`source=build`）、自定义域名与 HTTPS、Edge 流量面板，以及 `_redirects`、`_headers`、同源代理、KV 状态存储与元数据配置。

### Git 自动构建

创建静态站点时选择「从 Git 仓库构建」（或 CLI 传 `--kind static --repo-url ...`），支持 GitHub、GitLab 与 Gitea：

- 配置 `output_dir`（留空默认 `dist`）与可选 `build_command`（严格 exec 参数数组，不经 shell，例如 `["pnpm", "run", "build"]`）。
- 支持推送自动构建与 PR/MR 预览环境；静态构建期间仍可执行构建密钥挂载与日志脱敏，但最终仅将 `output_dir` 打包为 `.site` 交付边缘节点，零容器常驻。

### 从隔离沙箱直接发布 {#sandbox}

当 AI Agent 需要先在受控环境中运行脚本（如用 Node/Vite 编译 React 原型、用 Python 生成交互式图表或 HTML 报告）再公开发布时，可先在[隔离沙箱](/docs/apps/sandboxes)中生成产物，再直接从沙箱工作区发布到静态站点：

```bash
# 从运行中的沙箱导出 /home/user/dist 并新建静态站点
berth sandbox publish --org org_example --sandbox sbx_01abc \
  --path /home/user/dist --project prj_example --name quarterly-report --wait

# 更新已有静态站点（完全替换目标站点文件）
berth sandbox publish --org org_example --sandbox sbx_01abc \
  --path /home/user/dist --service svc_example --wait
```

控制面会通过 mTLS 通道直接向工作节点流式拉取 `/home/user` 下的指定路径，自动过滤符号链接与特殊文件，并在打包前应用沙箱私有变量脱敏规则；沙箱本身可保持 `network_mode: "isolated"` 完全断网运行。详见 [sandbox publish-static](/docs/commands/sandbox-publish-static)。

## 有效期、访问控制与流量观测 {#operations}

- **临时站点 TTL**：通过 `--ttl 24h` / `--ttl 7d`、`ttl_seconds`（最长 `365d`，`0` 清除）或在设置页配置到期时间。调度器每分钟扫描过期静态站点，自动触发暂停并撤回边缘路由（记录 `service.static_expired` 审计事件），同时保留快照历史以便延长有效期后恢复。
- **私有评审与签名分享链接**：静态站点直接复用项目级访问保护（Berth Gate）与带有效期的签名分享链接，适合团队内部设计评审或客户预览，无需在前端代码里硬编码密码。
- **零脚本 Edge 流量统计与 Evumi**：入口节点自动统计请求数、估算访客人次、传输字节与状态码分布，无需向 HTML 注入任何脚本；在站点概览页即可查看近 7 天趋势，完整报表见站点的 **流量分析** 页或运行 `berth static stats --org org_example --service svc_example --range 30d --table`。若组织接入了 Evumi 分析服务商，还可按需通过 `auto_evumi` 开关自动绑定深度统计（缺省策略为长期有效或剩余超过 24 小时的公开站点自动接入，可通过 `--auto-evumi=false` 关闭）。

## 相关文档 {#related}

- [服务、Git 与运维能力](/docs/apps/services)
- [隔离沙箱](/docs/apps/sandboxes)
- [连接 MCP](/docs/mcp/connect)
- [授权与权限范围](/docs/mcp/authorization)
- [命令参考](/docs/commands)（搜索 `static`）
