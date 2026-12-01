package gen

import "fmt"

// Lang is one language of the docs. English twins live under /docs, the others under /docs/<prefix>.
type Lang struct {
	Code   string // en, zh
	Prefix string // "" or "zh/"
	text   map[string]string
}

// T returns a UI string; a missing key is a programming error caught by the tests.
func (l *Lang) T(key string, args ...any) string {
	s, ok := l.text[key]
	if !ok {
		return "!" + key
	}
	if len(args) == 0 {
		return s
	}
	return fmt.Sprintf(s, args...)
}

// Languages lists the site languages, English first.
func Languages() []*Lang { return []*Lang{langEN, langZH} }

var langEN = &Lang{Code: "en", Prefix: "", text: map[string]string{
	"sep.comma":    ", ",
	"sep.semi":     "; ",
	"group.start":    "Get started",
	"group.mcp":      "MCP",
	"group.apps":     "Apps",
	"group.platform": "Platform",
	"group.ref":      "Command reference",
	"tabs.usage":   "Call it with",
	"llms.summary": "A lightweight self-hosted PaaS. The CLI and MCP use the caller's own token against the same /api/v1, so roles, scopes, organization binding and audit match the web UI.",
	"llms.intro":   "Links are root-relative: every Berth panel serves this file from its own domain, so put your panel's address in front of them. Each documentation page has a Markdown twin at its URL plus .md. All pages in one file are at /llms-full.txt.",
	"full.title":   "Berth documentation, full text",
	"full.summary": "Every documentation page in navigation order, each one preceded by its source URL.",
	"source":       "Source",

	"idx.title":   "Command reference",
	"idx.summary": "Every command with its route and required scope, by group",
	"idx.lead":    "Every `berth` command, by group, with the API route it calls and the OAuth scope it needs. Each command has its own page.",
	"idx.scopes":  "Scopes",
	"idx.default": "`berth login` requests these by default: %s.",
	"idx.high":    "High-risk scopes are never requested by default; add them with `berth login --scopes`: %s.",
	"idx.cmd":     "Command",
	"idx.route":   "Route",
	"idx.scope":   "Scope",

	"h.usage":       "Usage",
	"h.params":      "Parameters",
	"meta.route":    "Route",
	"meta.scope":    "Scope",
	"meta.mcp":      "MCP tool",
	"meta.aliases":  "Aliases",
	"meta.effect":   "Effect",
	"meta.wait":     "Wait",
	"meta.risk":     "High risk",
	"scope.default": "`%s`, requested by `berth login` by default",
	"scope.extra":   "`%s`, not requested by default; add it with `berth login --scopes %s`",
	"effect.read":   "Read only, idempotent",
	"effect.write":  "Changes state",
	"effect.destr":  "destructive",
	"effect.idem":   "idempotent",
	"effect.nidem":  "not idempotent",
	"wait.row":      "`--wait` is available: it follows the deployment to a final status",
	"wait.param":    "Write the build log to stderr until the deployment reaches a final status, print the final deployment JSON and exit non-zero unless it went live.",
	"risk.row":      "Needs the high-risk scope `%s`, which `berth login` never requests by default",
	"tab.cli":       "CLI",
	"tab.mcp":       "MCP",
	"tab.http":      "HTTP",
	"p.flag":        "Flag",
	"p.where":       "Goes in",
	"p.required":    "Required",
	"p.desc":        "Description",
	"p.default":     "Default",
	"req.yes":       "Required",
	"req.no":        "Optional",
	"where.path":    "path `{%s}`",
	"where.query":   "query `%s`",
	"where.body":    "JSON body `%s`",
	"where.data":    "whole JSON body (MCP: `data`)",
	"where.cli":     "CLI only",
	"where.wait":    "CLI only",
	"org.note":      "The `org` parameter is left out of the CLI and MCP examples: it falls back to `BERTH_ORG`.",

	"mcp.rollback":   "`berth_deploy` with `rollback_of`",
	"mcp.na.term":    "Not available over MCP: interactive shells stay with the CLI (`berth ssh`)",
	"mcp.na.binary":  "Not available over MCP: binary transfers stay with the CLI",
	"mcp.na.secret":  "Not available over MCP: the answer is a secret value, which never goes to a model; run it with the CLI in a terminal",
	"mcp.na.stream":  "Not available over MCP as a stream; `berth_deploy` follows a deployment it starts",
	"mcp.hidden":     "hidden unless the server runs with `berth mcp --enable-high-risk` or the URL is `/mcp?high_risk=1`",
	"mcp.remote":     "never available over remote MCP: scope `%s` is not granted to third-party clients",
	"mcp.readonly":   "not offered with `--read-only`",
	"mcp.redact":     "the answer's %s is replaced with `<withheld over MCP>`",
	"mcp.tool.cmt":   "Runs with %s.",
	"mcp.hidden.cmt": "Hidden unless high risk is enabled (see the MCP tool row).",
	"mcp.deploy.cmt": "Runs with berth_deploy; wait defaults to true.",
	"mcp.logs.cmt":   "Runs with berth_logs; it returns recent lines and never follows.",
	"mcp.rb.cmt":     "Runs with berth_deploy; with rollback_of only org is taken.",
}}

var langZH = &Lang{Code: "zh", Prefix: "zh/", text: map[string]string{
	"sep.comma":    "，",
	"sep.semi":     "；",
	"group.start":    "开始",
	"group.mcp":      "MCP",
	"group.apps":     "应用",
	"group.platform": "平台",
	"group.ref":      "命令参考",
	"tabs.usage":   "调用方式",
	"llms.summary": "自托管的轻量 PaaS。CLI 和 MCP 用调用者自己的令牌访问同一套 /api/v1，角色、权限范围、组织绑定和审计与网页界面一致。",
	"llms.intro":   "链接是相对根路径的：每个 Berth 面板都在自己的域名下提供这个文件，请在链接前加上你的面板地址。每个文档页的 URL 加上 .md 就是它的 Markdown 版本。全部页面拼成的文件在 /llms-full.txt。",
	"full.title":   "Berth 文档全文",
	"full.summary": "全部文档页按目录顺序拼成一个文件，每页以来源地址开头。",
	"source":       "来源",

	"idx.title":   "命令参考",
	"idx.summary": "全部命令，按组列出路由和所需权限",
	"idx.lead":    "全部 `berth` 命令，按组列出，并给出它调用的 API 路由和所需的 OAuth 权限范围。每条命令都有自己的页面。",
	"idx.scopes":  "权限范围",
	"idx.default": "`berth login` 默认请求：%s。",
	"idx.high":    "高风险权限范围从不默认请求，用 `berth login --scopes` 添加：%s。",
	"idx.cmd":     "命令",
	"idx.route":   "路由",
	"idx.scope":   "权限范围",

	"h.usage":       "用法",
	"h.params":      "参数",
	"meta.route":    "路由",
	"meta.scope":    "所需权限",
	"meta.mcp":      "MCP 工具",
	"meta.aliases":  "别名",
	"meta.effect":   "影响",
	"meta.wait":     "等待",
	"meta.risk":     "高风险",
	"scope.default": "`%s`，`berth login` 默认请求",
	"scope.extra":   "`%s`，默认不请求；用 `berth login --scopes %s` 添加",
	"effect.read":   "只读，可重复执行",
	"effect.write":  "会改动",
	"effect.destr":  "有破坏性",
	"effect.idem":   "可重复执行",
	"effect.nidem":  "不可重复执行",
	"wait.row":      "支持 `--wait`：跟随部署直到最终状态",
	"wait.param":    "把构建日志写到 stderr，直到部署到达最终状态，然后打印最终的部署 JSON；没有上线则退出码非零。",
	"risk.row":      "需要高风险权限 `%s`，`berth login` 默认从不请求",
	"tab.cli":       "CLI",
	"tab.mcp":       "MCP",
	"tab.http":      "HTTP",
	"p.flag":        "参数",
	"p.where":       "位置",
	"p.required":    "必填",
	"p.desc":        "说明",
	"p.default":     "默认值",
	"req.yes":       "必填",
	"req.no":        "可选",
	"where.path":    "路径 `{%s}`",
	"where.query":   "查询参数 `%s`",
	"where.body":    "JSON 字段 `%s`",
	"where.data":    "整个 JSON 请求体（MCP：`data`）",
	"where.cli":     "仅 CLI",
	"where.wait":    "仅 CLI",
	"org.note":      "CLI 和 MCP 的示例里省略了 `org` 参数：它缺省时读取 `BERTH_ORG`。",

	"mcp.rollback":   "`berth_deploy`，带 `rollback_of`",
	"mcp.na.term":    "MCP 上不提供：交互式 shell 只能用 CLI（`berth ssh`）",
	"mcp.na.binary":  "MCP 上不提供：二进制传输只能用 CLI",
	"mcp.na.secret":  "MCP 上不提供：答案本身是密钥，不会交给模型；请在终端用 CLI 运行",
	"mcp.na.stream":  "MCP 上不提供流式输出；`berth_deploy` 会跟随它自己发起的部署",
	"mcp.hidden":     "默认隐藏，服务器用 `berth mcp --enable-high-risk` 启动，或 URL 为 `/mcp?high_risk=1` 时才显示",
	"mcp.remote":     "远程 MCP 上始终不提供：权限范围 `%s` 不授予第三方客户端",
	"mcp.readonly":   "`--read-only` 时不提供",
	"mcp.redact":     "答案里的 %s 被替换为 `<withheld over MCP>`",
	"mcp.tool.cmt":   "由 %s 执行。",
	"mcp.hidden.cmt": "默认隐藏，开启高风险后才显示（见“MCP 工具”一行）。",
	"mcp.deploy.cmt": "由 berth_deploy 执行；wait 默认为 true。",
	"mcp.logs.cmt":   "由 berth_logs 执行；返回最近的日志行，不持续跟随。",
	"mcp.rb.cmt":     "由 berth_deploy 执行；带 rollback_of 时只接受 org。",
}}
