export interface Strings {
  toolbar: string
  open: string
  logs: string
  share: string
  pr: string
  hide: string
  show: string
  logout: string
  production: string
  noMessage: string
  status: Record<string, string>
}

const zh: Strings = {
  toolbar: 'Berth 预览工具栏',
  open: '在 Berth 中打开',
  logs: '查看部署日志',
  share: '复制分享链接',
  pr: '打开 PR',
  hide: '隐藏工具栏',
  show: '显示 Berth 工具栏',
  logout: '退出预览登录',
  production: '生产',
  noMessage: '没有提交说明',
  status: {
    live: '运行中',
    healthy: '运行中',
    queued: '排队中',
    building: '构建中',
    starting: '启动中',
    switching: '切换中',
    failed: '失败',
    rolled_back: '已回滚',
    cancelled: '已取消',
    superseded: '已被替换',
    sleeping: '休眠中',
  },
}

const en: Strings = {
  toolbar: 'Berth preview toolbar',
  open: 'Open in Berth',
  logs: 'View deployment logs',
  share: 'Copy share link',
  pr: 'Open pull request',
  hide: 'Hide toolbar',
  show: 'Show Berth toolbar',
  logout: 'Sign out of preview',
  production: 'Production',
  noMessage: 'No commit message',
  status: {
    live: 'Live',
    healthy: 'Live',
    queued: 'Queued',
    building: 'Building',
    starting: 'Starting',
    switching: 'Switching',
    failed: 'Failed',
    rolled_back: 'Rolled back',
    cancelled: 'Cancelled',
    superseded: 'Superseded',
    sleeping: 'Sleeping',
  },
}

const ja: Strings = {
  toolbar: 'Berth プレビューツールバー',
  open: 'Berth で開く',
  logs: 'デプロイログを表示',
  share: '共有リンクをコピー',
  pr: 'PR を開く',
  hide: 'ツールバーを隠す',
  show: 'Berth ツールバーを表示',
  logout: 'プレビューからサインアウト',
  production: '本番',
  noMessage: 'コミットメッセージなし',
  status: {
    live: '稼働中',
    healthy: '稼働中',
    queued: '待機中',
    building: 'ビルド中',
    starting: '起動中',
    switching: '切り替え中',
    failed: '失敗',
    rolled_back: 'ロールバック済み',
    cancelled: 'キャンセル済み',
    superseded: '置換済み',
    sleeping: 'スリープ中',
  },
}

const es: Strings = {
  toolbar: 'Barra de vista previa de Berth',
  open: 'Abrir en Berth',
  logs: 'Ver registros de despliegue',
  share: 'Copiar enlace para compartir',
  pr: 'Abrir pull request',
  hide: 'Ocultar barra',
  show: 'Mostrar barra de Berth',
  logout: 'Cerrar sesión de vista previa',
  production: 'Producción',
  noMessage: 'Sin mensaje de commit',
  status: {
    live: 'Activo',
    healthy: 'Activo',
    queued: 'En cola',
    building: 'Compilando',
    starting: 'Iniciando',
    switching: 'Cambiando',
    failed: 'Fallido',
    rolled_back: 'Revertido',
    cancelled: 'Cancelado',
    superseded: 'Reemplazado',
    sleeping: 'En reposo',
  },
}

export function strings(lang: string | undefined): Strings {
  const norm = (lang || '').toLowerCase()
  if (norm.startsWith('zh')) return zh
  if (norm.startsWith('ja')) return ja
  if (norm.startsWith('es')) return es
  return en
}
