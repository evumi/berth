# 静态站点与 Artifact 发布

**简体中文** | [English](STATIC-SITES.md)

Berth 静态站点（`kind: "static"`）由入口边缘节点以零容器方式直接提供服务（`instances: 0`、`port: 0`），不占用团队 CPU/内存与容器服务配额。除常规前端产物外，它支持通过 MCP、CLI、隔离沙箱或控制台 Studio 工作台，将 AI 生成的交互式原型、单文件文档、数据表与图表一键发布为具备独立 HTTPS 域名、不可变版本快照、访问控制、同源后端代理与持久化 KV 状态的 Artifact 站点。

> 本文档对应面板内置文档 `/docs/apps/static-sites`（以及 AI 客户端可直接读取的 `/docs/zh/apps/static-sites.md` 与 `/llms.txt`）。完整 API 契约见 [API.md](API.md#zero-container-edge-static-sites)，MCP 规范见 [MCP.md](MCP.md#publishing-a-static-site)，CLI 详情见 [cli/README.md](../cli/README.md#publish-a-static-site)。

## 1. 架构、存储与安全边界

静态站点归属具体项目，与 HTTP 服务、Worker、数据库同级展示在项目的 **服务** 视图中。无论来自 Web 拖拽、Studio 在线编辑、CLI、MCP、沙箱导出还是 Git 构建，所有发布均走同一条不可变 `.site` 打包与分发流水线，并完整保留 SSE 实时部署日志和历史快照：

| 维度 | 机制与默认约束 |
|---|---|
| 运行模型 | `kind: "static"`、`port: 0`、`instances: 0`。所有入口节点经 mTLS gRPC 拉取并校验 SHA-256，本地缓存后直出响应，运行时不依赖存储后端在线。 |
| 归档格式 | 内容寻址的不可变 `.site` 归档（含 `_berth_manifest.json`），打包时预压缩 Brotli 与 Gzip 变体并编译 `_redirects` / `_headers`。 |
| 硬性限额 | 单包最多 `20,000` 个文件、单文件 `32 MiB`、成品 `.site` 包 `256 MiB`、解压流 `512 MiB`。拒绝符号链接、硬链接、设备节点、`..` 路径穿越与保留前缀（`_berth`、`_berth_manifest.json`、`.git`、`.berth`）。 |
| 存储后端 | 默认继承平台或组织策略，支持服务级覆盖：`local`（控制面磁盘）、`internal_s3`（托管 VaultS3）或 `external_s3`（R2 / S3 / OSS / MinIO）。每环境默认保留最近 `5` 个版本（`1–50` 可配）用于秒级回滚。 |
| 组织配额 | 独立计入 `max_static_sites`（默认 `100`）与 `max_static_mb`（默认 `1024 MiB`），不计入 `max_services`。 |
| 等待占位页 | 创建空静态站点后立即分配生成域名（`<slug>-production.<org>.<base-domain>`）并返回等待页，轮询 `/_berth/static-ready`，首次发布上线后自动刷新。 |

## 2. 使用 AI 通过 MCP 一键发布 Artifact

Berth MCP 服务内置 `berth_publish_static` 工具，可让 Claude Desktop、Claude Code、Cursor、VS Code 或 Codex 将对话中生成的交互式页面、组件原型或静态构建产物（类似 Claude Design / Claude Artifacts 的交付体验）一键发布为可分享的 HTTPS 站点。客户端接入配置见 [MCP.md](MCP.md#connect-a-client)。

### 2.1 传输模式与权限范围

| 传输方式 | 地址 / 命令 | 输入载荷与上限 | 适用场景 |
|---|---|---|---|
| Streamable HTTP | `https://<panel>/mcp` | 内联 JSON `files` / `upsert`（`utf8` 或 `base64`），单次请求上限 **1 MiB**，不支持本机路径 | 远程客户端（Claude Desktop、托管 Agent）直接在对话中生成并发布单文件或多文件 HTML/CSS/JS、Markdown、SVG、CSV/JSON 原型 |
| stdio | `berth mcp` | 支持内联 `files`，**额外支持本机 `dir`**（目录、`.zip`、`.tar.gz` 或单文件，遵循 `.berthignore`），产物上限 **256 MiB** | 本机编码 Agent（Claude Code、Cursor、Codex）执行 Vite / React / Tailwind 构建后直接发布 `./dist` |

OAuth 权限范围：
- `deploy`：向已有静态站点执行全量替换或增量修补。
- `services:write`：首次通过 `project` + `name` 自动建站，或修改站点级元数据、路由规则、TTL、Evumi 配置。
- `logs:read`：跟随 SSE 部署流直到 `status: "live"`。
- `services:read`：通过 `berth_read` 读取当前快照清单（`static files`）与单文件内容（`static file-read`）。

### 2.2 典型 MCP 调用示例

**① 远程一键建站并发布交互式 HTML Artifact（Streamable HTTP / stdio 通用）：**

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

二进制文件（PNG、WOFF2、PDF 等）在条目中指定 `"encoding": "base64"`。

**② 本机目录发布（stdio `berth mcp`）：**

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

**③ 多轮迭代增量修补（`mode: "patch"` + 乐观锁）：**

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

返回结果包含 `url`、`service_id`、`deployment_id`、`status`、`file_count`、`size_bytes`、`unchanged` 与 `log_tail`。需确认 `status === "live"` 后再交付地址；遇 `409 version_conflict` 时，先经 `berth_read` 调用 `static files` / `static file-read` / `static diff` 对齐线上版本，再携带新 `base_deployment_id` 重试（仅明确强制覆盖时传 `force: true`）。

### 2.3 配置 Agent 规则实现「设计即发布」

除使用 MCP 内置 Prompt（`publish-static-site` / `remix-artifact`）外，可在 `CLAUDE.md`、`AGENTS.md` 或客户端项目指令中加入以下约定：

```markdown
When I ask you to create or update a web prototype, interactive artifact, report, or deck:
1. Build self-contained static assets using relative asset paths (`./styles.css`, `./app.js`). Never embed API tokens or secrets in browser files.
2. Publish directly to Berth via `berth_publish_static`:
   - Target `org: "org_example"`, `project: "prj_design"` (or reuse the existing `service` ID on follow-up edits).
   - Over local stdio MCP, build to `./dist` and pass `dir: "./dist"`. Over remote HTTP MCP, pass inline `files` (< 1 MiB total).
   - On follow-up revisions, inspect live files (`static files` / `static file-read`), then call `berth_publish_static` with `mode: "patch"` and `base_deployment_id`.
3. Wait until `status` is `"live"`. If deployment fails, inspect `log_tail` or `berth_logs` before retrying.
4. Put the live HTTPS URL on its own line at the end of your reply.
```

在控制台中进入任意静态站点并点击右上角 **CLI / MCP**，也可直接复制已预填真实 `org`、`service`、`env` 与 `base_deployment_id` 的命令、JSON 与提示词。

## 3. 把静态站点做成完整的 Artifact 站点

### 3.1 单文件提升与边缘自动预览（`artifact_kind` / `auto_viewer`）

- **单 HTML 自动提升**：直接上传单个 `.html` 文件（如 `prototype.html`）会自动提升为站点根路径 `/index.html`。
- **结构化单文件边缘渲染**：当包中无 `index.html` 且仅有单个结构化源文件时，入口节点以本地安全模板和严格 `nonce` CSP 直接渲染预览页（单文件预览上限 `256 KiB`，不加载任何外部脚本或远程图片）：

| 文件类型 | 自动 `artifact_kind` | 边缘渲染行为 |
|---|---|---|
| `.md`、`.markdown` | `doc` | Goldmark 本地渲染 + 自动标题目录（TOC）；原始 HTML 与非 `http(s)` 链接会被转义/剥离 |
| `.csv`、`.tsv`、`.json` | `data` | 转义表格预览（最多 `200` 行 × `32` 列，单元格上限 `4096` 字节）与原文件下载 |
| `.svg` | `diagram` | 安全内嵌 SVG 查看页 |
| 图片 / PDF / 音视频 | `gallery`（需开启 `auto_viewer: true`） | 单文件查看/播放页；纯媒体多文件目录自动渲染分页画廊（每页 `100` 项） |

将 `artifact_kind` 设为 `"site"` 可关闭自动源码渲染。`title` 与 `description` 会自动显示在边缘预览页头部。

### 3.2 零后端持久化状态（`/_berth/state/{key}`）

项目开启 KV 并在静态站点设置中启用 `state_enabled: true` 后，边缘节点会在同域名下提供 `/_berth/state/{key}`，数据持久化在项目环境 KV 的 `artifact:<service_id>:<key>` 命名空间下，**跨版本发布持久保留**：

- `GET /_berth/state/{key}`：读取 JSON（`200`，`application/json`，`Cache-Control: no-store`；不存在 `404`）。
- `PUT /_berth/state/{key}`：写入合法 UTF-8 JSON（最大 `64 KiB`），成功 `204`（超限 `413`，非法 JSON `400`）。
- `DELETE /_berth/state/{key}`：删除键，返回 `204`。
- 键名需匹配 `[A-Za-z0-9][A-Za-z0-9_.-]{0,127}`；`PUT` / `DELETE` 强制同源校验；默认仅允许通过 Berth Gate 登录的组织成员写入（仅持分享链接无写入权限），公开访客写入需显式开启 `state_public_write: true`。
- 单 IP 单服务限流：**60 次读/分钟、20 次写/分钟**（`429` + `Retry-After`）。

```js
const res = await fetch('/_berth/state/review-notes')
const state = res.ok ? await res.json() : { items: [] }

state.items.push({ id: crypto.randomUUID(), text: 'Update header contrast' })
await fetch('/_berth/state/review-notes', {
  method: 'PUT',
  headers: { 'Content-Type': 'application/json' },
  body: JSON.stringify(state),
})
```

### 3.3 同项目同源服务代理（`proxy_routes`）

需要调用后端逻辑、数据库或带密钥上游 API 时，可在站点设置中配置最多 **10 条**同源代理路由，将指定路径前缀转发给同组织、同项目、同环境内的 HTTP 服务或 Worker（无需公网域名，无 CORS 跨域，自动继承站点 Gate 与 WAF）：

```json
{
  "proxy_routes": [
    { "prefix": "/api/", "service_id": "svc_worker_api", "strip_prefix": true }
  ]
}
```

前缀必须以 `/` 开头和结尾，禁止使用 `/_berth/`，按最长前缀匹配。

### 3.4 路由规则、响应头、WASM 隔离与 iframe 嵌入

- 支持 `spa_fallback`、`clean_urls`、`not_found_page`、`directory_listing`，以及可视化 `_redirects` / `_headers` 规则编辑（服务级响应头优先级高于产物内 `_headers`；内置一键开启 COOP/COEP 供 WebAssembly `SharedArrayBuffer` 使用）。
- 在静态站点 **文件（工作台）** 顶栏点击「复制嵌入代码」可获取带 `sandbox="allow-scripts" referrerpolicy="no-referrer"` 的 `<iframe>` 片段。

## 4. CLI、Studio 工作台、Git 构建与沙箱导出

### CLI 发布与增量修补

```bash
# 首次发布目录、压缩包或单文件，自动建站并写入 .berth/site.json
# （.berth/site-hashes.json 是增量发布用的缓存，可随时删除）
berth publish ./dist --org org_example --project prj_example --name docs --spa --clean-urls

# 后续直接复用绑定与乐观锁（stderr 输出日志，stdout 单独输出上线 URL）
berth publish -m "Refresh hero layout"

# 仅推送变更文件（JSON 上限 16 MiB）
berth static patch --file index.html=index.html --file assets/chart.png=chart.png --delete old.css -m "Fix chart"

# 检查快照与版本差异
berth static files --org org_example --deployment dep_live
berth static file-read --org org_example --deployment dep_live --path index.html
berth static diff --org org_example --service svc_example --from dep_old --to dep_live
```

### 控制台 Studio 工作台

在项目的 **服务** 视图中点击静态站点进入专属工作台：
- **概览**：7 天 Edge 流量趋势、全页拖拽上传、SSE 实时部署进度与构建日志、访问控制与 TTL。
- **文件（工作台）**：全屏 CodeMirror 编辑器 + 离线沙箱草稿预览 iframe（CSP 禁止外网请求）、桌面/平板/手机视口切换、Prettier 格式化与原子发布。
- **发布历史 / 日志 / 域名 / 流量分析 / 设置**：快照文件清单、逐行版本对比、秒级回滚、构建日志检索（`source=build`）、自定义域名、Edge 流量报表与全部规则配置。

### 从隔离沙箱直接发布

先在断网 gVisor 沙箱中运行 Node/Vite/Python 脚本生成构建产物或可视化报告，再直接导出发布：

```bash
berth sandbox publish --org org_example --sandbox sbx_01abc \
  --path /home/user/dist --project prj_example --name quarterly-report --wait
```

控制面经 mTLS 直接从工作节点流式读取 `/home/user` 指定路径并执行沙箱密钥脱敏与链接过滤，沙箱全程无需访问外网或持有发布凭据。

## 5. 有效期、访问控制与流量统计

- **TTL 自动过期**：通过 `--ttl 24h` / `--ttl 7d`、`ttl_seconds`（上限 `365d`，`0` 清除）或在设置页配置到期时间；调度器每分钟扫描过期站点并暂停撤回边缘路由，同时保留历史快照以便延期恢复。
- **访问保护与签名分享链接**：直接复用项目级 Berth Gate 与限时签名分享链接，适合私有设计评审与客户演示。
- **Edge 流量与 Evumi**：入口节点零脚本自动统计请求、访客人次与传输量（站点概览 7 天趋势 + **流量分析** 页 + `berth static stats`）；配置了 Evumi 时可通过 `auto_evumi` 按需自动接入深度分析。
