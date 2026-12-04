import { useLang } from '.'

// Text of the public landing page (components/landing). zh is the design's copy; en follows the
// design system's voice. The machine-readable entry is always labelled literally `llms.txt`.
const zh = {
  navLabel: '主导航', navCli: 'CLI', navMcp: 'MCP', navSandboxes: '沙箱', navCommands: '命令', navBenchmark: '性能压测', navDocs: '文档', navConsole: '控制台', navInstall: '安装 CLI',
  copy: '复制', copiedLive: '已复制',

  // Hero
  heroAria: '演示：同一次部署的三种发起方式',
  h1: '你能点的，命令行能跑，agent 也能做。',
  clauseWeb: '你能点的，', clauseCli: '命令行能跑，', clauseMcp: 'agent 也能做。',
  playWeb: '你能点的：播放从控制台部署', playCli: '命令行能跑：播放从命令行部署', playMcp: 'agent 也能做：播放 agent 通过 MCP 部署',
  heroLabel: 'Berth CLI 与 MCP', heroLead: '同一套 API，同一组权限，同一种审计记录。',
  readDocs: '阅读文档', labelWeb: '控制台', labelCli: 'CLI', labelMcp: 'MCP · Claude Code',
  running: '运行中', deploy: '部署', deploying: '部署中',
  mcpPrompt: '把 0123abc 部署到生产环境。', toolCall: '工具调用',
  rowRequest: '请求', rowDeployment: '部署', rowInstances: '实例', rowAudit: '审计日志',
  permission: '权限', role: '角色',
  waitingRequest: '等待请求', notStarted: '未开始', live: '已上线',
  segNames: ['构建', '推送', '启动', '健康检查'],
  instancesSwitched: (n: number) => `${n}/3 已切到 0123abc`,
  auditVia: { web: '控制台', cli: 'CLI', mcp: 'MCP · Claude Code' },
  auditWhat: (dep: string) => `创建部署 ${dep}`,

  // Four commands
  stepsTitle: '四条命令，从安装到上线',
  steps: [
    { title: '安装', sub: 'Homebrew 或发布目录的二进制' },
    { title: '登录', sub: '浏览器里确认，终端不输密码' },
    { title: '部署', sub: '跟到结束，没上线则退出码非零' },
    { title: '接入 agent', sub: '用你的凭据，可以只读' },
  ],
  installing: '下载并安装', installProgress: '安装进度',
  installedLead: '已安装，', installedTail: ' 列出全部命令',
  consentAria: '浏览器里的授权确认页', consentTitle: 'Berth CLI 请求访问', consentSub: '默认权限，不含高风险权限',
  roleOwner: '所有者', roleMember: '成员', allow: '允许', allowed: '已允许',
  loggedIn: '已登录，终端里没有输入密码',
  buildLogs: ['克隆 0123abc', '构建镜像', '启动实例，健康检查通过'],
  liveExit: '已上线，退出码 0', sixTools: '六个工具，用的是你登录时的权限',

  // llms.txt
  llmsLead: '任何页面加 .md，就是它的 Markdown。',
  viewsAria: '选择视图', viewPage: '页面',
  docDesc: '把一次部署排入队列。', docRoute: '路由', docScope: '所需权限', docTool: 'MCP 工具',
  mdFallback: [
    '# berth deployment create', '', '把一次部署排入队列。', '',
    '- 路由：`POST /api/v1/orgs/{org}/services/{service}/deployments`',
    '- 所需权限：`deploy`', '- MCP 工具：`berth_deploy`', '', '## 用法', '',
    '```bash', 'berth deploy --service svc_web --env env_prod --ref 0123abc --wait', '```',
  ],
  indexFallback: (o: string) => [
    '# Berth', '', '> 自托管的轻量 PaaS。CLI 和 MCP 用调用者自己的令牌访问同一套 /api/v1。', '',
    '## 开始', `- [安装](${o}/docs/cli/install.md)`, `- [第一次部署](${o}/docs/cli/first-deploy.md)`, '',
    '## MCP', `- [连接 MCP](${o}/docs/mcp/connect.md)`, '',
    '## 命令参考', `- [deployment create](${o}/docs/commands/deployment-create.md)`, `- [命令索引](${o}/docs/commands.md)`,
  ],

  // MCP permissions
  mcpTitle: '给 agent 的权限，不会比你多', mcpLead: '每次调用都用你的令牌，过同样的三道检查。',
  readOnly: '只读模式',
  colCall: 'agent 的调用', gateRole: '角色', gateScopes: '权限范围', gateOrg: '组织', scopesValue: '默认权限', colResult: '结果',
  verdict: {
    allowed: '通过', allowedAsk: '通过，客户端先确认', ownerOnly: '拒绝：仅所有者', needAdmin: '拒绝：缺 platform:admin',
    notFound: '未找到', notOnMcp: 'MCP 不提供', readOnly: '只读模式下不提供',
  },
  legendReach: '到达 API', legendStop: '被这道检查拦下', legendNone: '没有发出',
  clientsAria: '选择客户端', terminal: '终端', mcpGuide: '接入文档',

  // Isolated sandboxes
  sbxTitle: '隔离沙箱：关在 gVisor 里跑，用完即焚',
  sbxLead: '给 agent、脚本与临时预览用的短生命周期容器：默认 gVisor 用户态内核、完全断网、输出脱敏，空闲 0 MB 内存。',
  sbxModesAria: '选择沙箱网络与预览模式',
  sbxModes: { isolated: '完全断网', allowlist: '域名白名单', preview: '临时预览' },
  sbxSteps: ['gVisor 启动', '执行与脱敏', '边界检查', '超时回收'],
  sbxNodeLabel: '工作节点 · Docker / Podman',
  sbxIdleRam: '空闲 0 MB',
  sbxChamberTitle: 'gVisor (runsc)',
  sbxChamberMeta: 'UID 1000:1000 · CapDrop ALL · 只读根 + tmpfs',
  sbxEnvLine: 'API_KEY',
  sbxRedactedBadge: '已脱敏',
  sbxTtlLabel: '闲置 5m 回收 · 24h 硬上限',
  sbxBoundaryWall: '隔离',
  sbxBoundaryProxy: '代理',
  sbxBoundaryEdge: 'Edge',
  sbxBoundaryDst: '目标',
  sbxVerdict: {
    noNic: '无网卡，已隔离',
    proxyAllow: '200 放行',
    proxyDeny: '403 代理拦截',
    fwDrop: 'iptables 丢弃',
    gateBlock: '401 / Gate 拦截',
    tokenStrip: '200 · 剥离令牌',
    portRevoked: '404 已撤销',
  },
  sbxSpecs: ['gVisor 默认强制', 'Ghostty PTY 终端', 'CLI 与 MCP 同源', 'Docker / Podman L2 隔离'],
  sbxGuide: '沙箱文档',

  // Command map
  cmdTitle: (n: number) => `${n} 条命令，一格一条`, cmdTitleBare: '每条命令一格',
  cmdSearchAria: '搜索命令', countMatch: (n: number) => `${n} 条匹配`, countAll: (n: number) => `全部 ${n} 条`,
  legendRead: '只读', legendWrite: '会改动', legendCurrent: '当前',
  kindRead: '只读', kindWrite: '会改动', scopeLabel: '权限', mcpLabel: 'MCP', mcpNone: '不提供',
  cmdDocs: '看这条命令的文档', noMatch: '没有匹配的命令。',
  cmdEmpty: '命令清单还没有生成。运行下面的命令生成它。', cmdLoading: '正在加载命令',

  // Closing
  endWords: ['装上，', '登录，', '部署。'], osAria: '选择系统', copyCommand: '复制命令',
  nextLabel: '接着',
  versionNote: '把 vX.Y.Z 换成实际版本，并用 SHA256SUMS 核对',
  versionNotePinned: (v: string) => `当前版本 ${v}，下载后请用 SHA256SUMS 核对`,
  moreAria: '更多', tileCli: 'CLI 参考', tileCliSub: (n: number) => `${n} 条命令的路由和权限`, tileCliSubBare: '每条命令的路由和权限',
  tileMcp: 'MCP 接入', tileMcpSub: '五种客户端的配置',
  tileBench: '性能压测', tileBenchSub: '2 核 4G 真机 6,484 QPS 实测',
  tileLlms: 'llms.txt', tileLlmsSub: '每个页面的 Markdown',
  tileGithub: 'GitHub', tileGithubSub: '源码和发布',
  footGithub: 'GitHub', footIssues: '问题反馈',
  footTag: 'Berth，自托管的轻量 PaaS', langZh: '中文', langEn: 'English', langLabel: '语言',
}

const en: typeof zh = {
  navLabel: 'Main', navCli: 'CLI', navMcp: 'MCP', navSandboxes: 'Sandboxes', navCommands: 'Commands', navBenchmark: 'Benchmark', navDocs: 'Docs', navConsole: 'Console', navInstall: 'Install CLI',
  copy: 'Copy', copiedLive: 'Copied',

  heroAria: 'Demo: three ways to start the same deployment',
  h1: 'What you click, the CLI runs, agents can do.',
  clauseWeb: 'What you click,', clauseCli: 'the CLI runs,', clauseMcp: 'agents can do.',
  playWeb: 'What you click: play a deployment from the console', playCli: 'The CLI runs: play a deployment from the CLI', playMcp: 'Agents can do: play an agent deploying through MCP',
  heroLabel: 'Berth CLI and MCP', heroLead: 'One API, one set of permissions, one kind of audit record.',
  readDocs: 'Read the docs', labelWeb: 'Console', labelCli: 'CLI', labelMcp: 'MCP · Claude Code',
  running: 'Running', deploy: 'Deploy', deploying: 'Deploying',
  mcpPrompt: 'Deploy 0123abc to production.', toolCall: 'Tool call',
  rowRequest: 'Request', rowDeployment: 'Deployment', rowInstances: 'Instances', rowAudit: 'Audit log',
  permission: 'Scope', role: 'Role',
  waitingRequest: 'Waiting', notStarted: 'Not started', live: 'Live',
  segNames: ['Build', 'Push', 'Start', 'Health check'],
  instancesSwitched: (n: number) => `${n}/3 switched to 0123abc`,
  auditVia: { web: 'Console', cli: 'CLI', mcp: 'MCP · Claude Code' },
  auditWhat: (dep: string) => `Created deployment ${dep}`,

  stepsTitle: 'Four commands, from install to live',
  steps: [
    { title: 'Install', sub: 'Homebrew, or a binary from the releases' },
    { title: 'Log in', sub: 'Confirm in the browser; no password in the terminal' },
    { title: 'Deploy', sub: 'Follows to the end; exits non-zero if it does not go live' },
    { title: 'Connect an agent', sub: 'Uses your credentials; can be read-only' },
  ],
  installing: 'Downloading and installing', installProgress: 'Install progress',
  installedLead: 'Installed. ', installedTail: ' lists every command',
  consentAria: 'The consent page in the browser', consentTitle: 'Berth CLI requests access', consentSub: 'Default scopes, no high-risk scopes',
  roleOwner: 'Owner', roleMember: 'Member', allow: 'Allow', allowed: 'Allowed',
  loggedIn: 'Signed in, and no password was typed in the terminal',
  buildLogs: ['Cloning 0123abc', 'Building the image', 'Starting instances, health check passed'],
  liveExit: 'Live, exit code 0', sixTools: 'Six tools, using the permissions you signed in with',

  llmsLead: 'Add .md to any docs page to get its Markdown.',
  viewsAria: 'Choose a view', viewPage: 'Page',
  docDesc: 'Queue a deployment.', docRoute: 'Route', docScope: 'Required scope', docTool: 'MCP tool',
  mdFallback: [
    '# berth deployment create', '', 'Queue a deployment.', '',
    '- Route: `POST /api/v1/orgs/{org}/services/{service}/deployments`',
    '- Required scope: `deploy`', '- MCP tool: `berth_deploy`', '', '## Usage', '',
    '```bash', 'berth deploy --service svc_web --env env_prod --ref 0123abc --wait', '```',
  ],
  indexFallback: (o: string) => [
    '# Berth', '', '> A lightweight self-hosted PaaS. The CLI and MCP reach the same /api/v1 with the caller’s own token.', '',
    '## Start', `- [Install](${o}/docs/cli/install.md)`, `- [First deployment](${o}/docs/cli/first-deploy.md)`, '',
    '## MCP', `- [Connect MCP](${o}/docs/mcp/connect.md)`, '',
    '## Command reference', `- [deployment create](${o}/docs/commands/deployment-create.md)`, `- [Command index](${o}/docs/commands.md)`,
  ],

  mcpTitle: 'An agent gets no more access than you have', mcpLead: 'Every call uses your token and passes the same three checks.',
  readOnly: 'Read-only mode',
  colCall: 'Agent call', gateRole: 'Role', gateScopes: 'Scopes', gateOrg: 'Organization', scopesValue: 'default', colResult: 'Result',
  verdict: {
    allowed: 'Allowed', allowedAsk: 'Allowed, the client asks first', ownerOnly: 'Denied: owners only', needAdmin: 'Denied: needs platform:admin',
    notFound: 'Not found', notOnMcp: 'Not available over MCP', readOnly: 'Not available in read-only mode',
  },
  legendReach: 'Reaches the API', legendStop: 'Stopped at this check', legendNone: 'Not sent',
  clientsAria: 'Choose a client', terminal: 'Terminal', mcpGuide: 'MCP guide',

  sbxTitle: 'Isolated sandboxes: run in gVisor, gone when done',
  sbxLead: 'Ephemeral containers for untrusted code, agents, and live previews: gVisor user-space kernel, zero network by default, redacted output, 0 MB idle RAM.',
  sbxModesAria: 'Choose sandbox isolation mode',
  sbxModes: { isolated: 'Isolated', allowlist: 'Allowlist', preview: 'Preview port' },
  sbxSteps: ['gVisor boot', 'Exec & redact', 'Boundary checks', 'TTL cleanup'],
  sbxNodeLabel: 'Worker node · Docker / Podman',
  sbxIdleRam: '0 MB idle',
  sbxChamberTitle: 'gVisor (runsc)',
  sbxChamberMeta: 'UID 1000:1000 · CapDrop ALL · ro-rootfs + tmpfs',
  sbxEnvLine: 'API_KEY',
  sbxRedactedBadge: 'redacted',
  sbxTtlLabel: '5m idle TTL · 24h hard cap',
  sbxBoundaryWall: 'No NIC',
  sbxBoundaryProxy: 'Proxy',
  sbxBoundaryEdge: 'Edge',
  sbxBoundaryDst: 'Dst',
  sbxVerdict: {
    noNic: 'Blocked: no NIC',
    proxyAllow: '200 allowed',
    proxyDeny: '403 proxy denied',
    fwDrop: 'iptables dropped',
    gateBlock: '401 / Gate check',
    tokenStrip: '200 · token stripped',
    portRevoked: '404 revoked',
  },
  sbxSpecs: ['gVisor by default', 'Ghostty PTY terminal', 'Same CLI & MCP', 'Docker & Podman L2'],
  sbxGuide: 'Sandboxes guide',

  cmdTitle: (n: number) => `${n} commands, one cell each`, cmdTitleBare: 'One cell per command',
  cmdSearchAria: 'Search commands', countMatch: (n: number) => `${n} matching`, countAll: (n: number) => `All ${n}`,
  legendRead: 'Read-only', legendWrite: 'Changes state', legendCurrent: 'Current',
  kindRead: 'Read-only', kindWrite: 'Changes state', scopeLabel: 'Scope', mcpLabel: 'MCP', mcpNone: 'not available',
  cmdDocs: 'Read this command’s docs', noMatch: 'No matching commands.',
  cmdEmpty: 'The command list has not been generated yet. Run this command to create it.', cmdLoading: 'Loading commands',

  endWords: ['Install, ', 'log in, ', 'deploy.'], osAria: 'Choose a system', copyCommand: 'Copy command',
  nextLabel: 'Then',
  versionNote: 'Replace vX.Y.Z with the release you want and check it against SHA256SUMS',
  versionNotePinned: (v: string) => `Release ${v} — check the download against SHA256SUMS`,
  moreAria: 'More', tileCli: 'CLI reference', tileCliSub: (n: number) => `Route and scope of ${n} commands`, tileCliSubBare: 'Route and scope of every command',
  tileMcp: 'MCP guide', tileMcpSub: 'Setup for five clients',
  tileBench: 'Benchmark', tileBenchSub: 'Real 2 vCPU ceilings up to 6,484 QPS',
  tileLlms: 'llms.txt', tileLlmsSub: 'Markdown for every page',
  tileGithub: 'GitHub', tileGithubSub: 'Source and releases',
  footGithub: 'GitHub', footIssues: 'Issues',
  footTag: 'Berth, a lightweight self-hosted PaaS', langZh: '中文', langEn: 'English', langLabel: 'Language',
}

export type LandingText = typeof zh
export { zh as landingZh, en as landingEn }
export function useLandingText(): LandingText {
  return useLang() === 'zh' ? zh : en
}
