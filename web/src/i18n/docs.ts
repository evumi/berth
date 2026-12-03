import { useLang } from '.'

// Labels of the public /docs pages. Guides and the command table come from the generated data
// (docsgen) in the viewer's language; command text itself is English everywhere.
const zh = {
  docs: '文档', home: 'Berth 首页', benchmark: '性能压测', console: '控制台', menu: '目录', openMenu: '打开目录', closeMenu: '关闭目录', github: 'GitHub', issues: '问题反馈',
  navLabel: '文档目录', search: '搜索命令', searchHint: '按 / 搜索',
  start: '开始', mcp: 'MCP', apps: '应用', platform: '平台', llms: 'llms.txt', reference: '命令参考', noMatch: '没有匹配的命令。',
  onThisPage: '本页', viewLabel: '查看方式', viewPage: '页面', viewMarkdown: 'Markdown',
  copyMarkdown: '复制 Markdown', copyPrompt: '复制提示词', copied: '已复制', copyFailed: '复制失败，请手动选择文字。',
  markdownLoading: '正在加载 Markdown', previous: '上一篇', next: '下一篇', previousCommand: '上一条', nextCommand: '下一条',
  prompt: '阅读 {url}，然后按它帮我操作我的 Berth 面板，地址是 {panel}。',
  indexTitle: '命令参考', indexLead: '全部 berth 命令，按组列出，并给出它调用的 API 路由和所需的 OAuth 权限范围。每条命令都有自己的页面。',
  scopes: '权限范围', commandCol: '命令', routeCol: '路由', scopeCol: '权限范围', commandCount: (n: number) => `${n} 条命令`,
  defaultScopes: '`berth login` 默认请求', highRiskScopes: '高风险，从不默认请求，用 `berth login --scopes` 添加',
  paramsDefault: '默认值', required: '必填', mcpTool: 'MCP',
  missingTitle: '文档数据还没有生成', missingBody: '在仓库根目录运行 make docs-data，然后刷新页面。',
  retry: '重试', notFoundTitle: '没有这个文档页', notFoundBody: '这个地址不在文档里。从左侧目录选一页，或查看命令参考。',
  commandsLink: '命令参考',
}
const en: typeof zh = {
  docs: 'Docs', home: 'Berth home', benchmark: 'Benchmark', console: 'Console', menu: 'Menu', openMenu: 'Open the menu', closeMenu: 'Close the menu', github: 'GitHub', issues: 'Issues',
  navLabel: 'Documentation', search: 'Search commands', searchHint: 'Press / to search',
  start: 'Get started', mcp: 'MCP', apps: 'Apps', platform: 'Platform', llms: 'llms.txt', reference: 'Command reference', noMatch: 'No matching commands.',
  onThisPage: 'On this page', viewLabel: 'View as', viewPage: 'Page', viewMarkdown: 'Markdown',
  copyMarkdown: 'Copy Markdown', copyPrompt: 'Copy prompt', copied: 'Copied', copyFailed: 'Copy failed. Select the text by hand.',
  markdownLoading: 'Loading Markdown', previous: 'Previous', next: 'Next', previousCommand: 'Previous', nextCommand: 'Next',
  prompt: 'Read {url}, then follow it for my Berth panel at {panel}.',
  indexTitle: 'Command reference', indexLead: 'Every berth command, by group, with the API route it calls and the OAuth scope it needs. Each command has its own page.',
  scopes: 'Scopes', commandCol: 'Command', routeCol: 'Route', scopeCol: 'Scope', commandCount: (n: number) => (n === 1 ? '1 command' : `${n} commands`),
  defaultScopes: '`berth login` requests these by default', highRiskScopes: 'High risk: never requested by default, add them with `berth login --scopes`',
  paramsDefault: 'Default', required: 'Required', mcpTool: 'MCP',
  missingTitle: 'The docs data has not been generated', missingBody: 'Run make docs-data in the repository root, then reload the page.',
  retry: 'Retry', notFoundTitle: 'No such docs page', notFoundBody: 'This address is not part of the docs. Pick a page from the menu or open the command reference.',
  commandsLink: 'Command reference',
}
export const docsText = { zh, en }
export function useDocsText() { return docsText[useLang()] }
