import { useLang } from '.'

// Labels of the public /docs pages. Guides and the command table come from the generated data
// (docsgen) in the viewer's language; command text itself is English everywhere.
const zh = {
  docs: '文档', home: 'Berth 首页', templates: '模板', benchmark: '性能压测', console: '控制台', menu: '目录', openMenu: '打开目录', closeMenu: '关闭目录', github: 'GitHub', issues: '问题反馈',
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
  docs: 'Docs', home: 'Berth home', templates: 'Templates', benchmark: 'Benchmark', console: 'Console', menu: 'Menu', openMenu: 'Open the menu', closeMenu: 'Close the menu', github: 'GitHub', issues: 'Issues',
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
const ja: typeof zh = {
  docs: 'ドキュメント', home: 'Berth ホーム', templates: 'テンプレート', benchmark: 'ベンチマーク', console: 'コンソール', menu: 'メニュー', openMenu: 'メニューを開く', closeMenu: 'メニューを閉じる', github: 'GitHub', issues: 'Issues',
  navLabel: 'ドキュメント目次', search: 'コマンドを検索', searchHint: '/ キーで検索',
  start: 'はじめに', mcp: 'MCP', apps: 'アプリ', platform: 'プラットフォーム', llms: 'llms.txt', reference: 'コマンドリファレンス', noMatch: '一致するコマンドがありません。',
  onThisPage: 'このページの内容', viewLabel: '表示形式', viewPage: 'ページ', viewMarkdown: 'Markdown',
  copyMarkdown: 'Markdown をコピー', copyPrompt: 'プロンプトをコピー', copied: 'コピーしました', copyFailed: 'コピーできませんでした。手動でテキストを選択してください。',
  markdownLoading: 'Markdown を読み込み中', previous: '前のページ', next: '次のページ', previousCommand: '前へ', nextCommand: '次へ',
  prompt: '{url} を読み、その内容に従って {panel} の Berth パネルを操作してください。',
  indexTitle: 'コマンドリファレンス', indexLead: 'すべての berth コマンドをグループ別に一覧表示し、呼び出す API ルートと必要な OAuth スコープを示します。各コマンドに個別ページがあります。',
  scopes: 'スコープ', commandCol: 'コマンド', routeCol: 'ルート', scopeCol: 'スコープ', commandCount: (n: number) => `${n} コマンド`,
  defaultScopes: '`berth login` がデフォルトで要求', highRiskScopes: '高リスク：デフォルトでは要求されません。`berth login --scopes` で追加してください',
  paramsDefault: 'デフォルト', required: '必須', mcpTool: 'MCP',
  missingTitle: 'ドキュメントデータがまだ生成されていません', missingBody: 'リポジトリのルートで make docs-data を実行してからページを再読み込みしてください。',
  retry: '再試行', notFoundTitle: 'ドキュメントページが見つかりません', notFoundBody: 'このアドレスはドキュメントに含まれていません。メニューからページを選ぶか、コマンドリファレンスを開いてください。',
  commandsLink: 'コマンドリファレンス',
}
const es: typeof zh = {
  docs: 'Documentación', home: 'Inicio de Berth', templates: 'Plantillas', benchmark: 'Benchmark', console: 'Consola', menu: 'Menú', openMenu: 'Abrir el menú', closeMenu: 'Cerrar el menú', github: 'GitHub', issues: 'Issues',
  navLabel: 'Documentación', search: 'Buscar comandos', searchHint: 'Pulsa / para buscar',
  start: 'Primeros pasos', mcp: 'MCP', apps: 'Aplicaciones', platform: 'Plataforma', llms: 'llms.txt', reference: 'Referencia de comandos', noMatch: 'No hay comandos que coincidan.',
  onThisPage: 'En esta página', viewLabel: 'Ver como', viewPage: 'Página', viewMarkdown: 'Markdown',
  copyMarkdown: 'Copiar Markdown', copyPrompt: 'Copiar prompt', copied: 'Copiado', copyFailed: 'Error al copiar. Selecciona el texto manualmente.',
  markdownLoading: 'Cargando Markdown', previous: 'Anterior', next: 'Siguiente', previousCommand: 'Anterior', nextCommand: 'Siguiente',
  prompt: 'Lee {url} y síguelo para operar mi panel de Berth en {panel}.',
  indexTitle: 'Referencia de comandos', indexLead: 'Todos los comandos de berth agrupados, con la ruta API que llaman y el alcance OAuth necesario. Cada comando tiene su propia página.',
  scopes: 'Alcances', commandCol: 'Comando', routeCol: 'Ruta', scopeCol: 'Alcance', commandCount: (n: number) => (n === 1 ? '1 comando' : `${n} comandos`),
  defaultScopes: '`berth login` solicita estos por defecto', highRiskScopes: 'Alto riesgo: nunca se solicitan por defecto; añádelos con `berth login --scopes`',
  paramsDefault: 'Predeterminado', required: 'Obligatorio', mcpTool: 'MCP',
  missingTitle: 'Los datos de la documentación aún no se han generado', missingBody: 'Ejecuta make docs-data en la raíz del repositorio y vuelve a cargar la página.',
  retry: 'Reintentar', notFoundTitle: 'Página de documentación no encontrada', notFoundBody: 'Esta dirección no forma parte de la documentación. Elige una página del menú o abre la referencia de comandos.',
  commandsLink: 'Referencia de comandos',
}
export const docsText = { zh, en, ja, es }
export function useDocsText() { return docsText[useLang()] }
