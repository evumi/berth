import { pickLang, useLang } from '.'

const zh = {
  title: 'Edge 日志',
  hint: '运行事件自动保存到平台，关闭窗口仍会采集。支持查看历史，不包含逐请求访问日志或原始错误详情。',
  retention: (days: number, mb: number) =>
    `按平台日志设置保留 ${days} 天，每个节点日志容量 ${mb} MB；每页 200 条。`,
  older: '更早日志',
  latest: '回到最新',
  history: '历史记录',
  pause: '暂停',
  resume: '继续',
  copy: '复制日志',
  copied: '已复制日志',
  copyFailed: '复制失败，请检查剪贴板权限',
  level: '日志级别',
  all: '全部级别',
  loading: '正在读取日志…',
  empty: '暂无符合条件的运行事件',
  offline: '节点已离线，以下为平台已保存的日志。',
  unsupported: '升级此节点 Agent 后可继续采集，已保存的日志仍可查看。',
  paused: '已暂停',
  live: '自动刷新中',
  failed: '读取失败，正在重试。',
}
const en: typeof zh = {
  title: 'Edge logs',
  hint: 'Runtime events are saved to the platform even when this window is closed. Browse history; request access logs and raw error details are excluded.',
  retention: (days: number, mb: number) =>
    `Platform retention: ${days} days, ${mb} MB per node; 200 entries per page.`,
  older: 'Older logs',
  latest: 'Back to latest',
  history: 'History',
  pause: 'Pause',
  resume: 'Resume',
  copy: 'Copy logs',
  copied: 'Logs copied',
  copyFailed: 'Copy failed. Check clipboard permissions.',
  level: 'Log level',
  all: 'All levels',
  loading: 'Reading logs…',
  empty: 'No matching runtime events',
  offline: 'Node offline. Saved platform history remains available.',
  unsupported:
    'Upgrade the node agent to collect new events. Saved history is still available.',
  paused: 'Paused',
  live: 'Auto-refreshing',
  failed: 'Could not read logs. Retrying.',
}
const ja: typeof zh = {
  title: 'Edge ログ',
  hint: '実行イベントはプラットフォームに自動保存され、このウィンドウを閉じても収集が続きます。履歴を閲覧できますが、リクエストごとのアクセスログや生のエラー詳細は含まれません。',
  retention: (days: number, mb: number) =>
    `プラットフォーム保持設定: ${days} 日間、ノードあたり ${mb} MB、1 ページ 200 件。`,
  older: '過去のログ',
  latest: '最新に戻る',
  history: '履歴',
  pause: '一時停止',
  resume: '再開',
  copy: 'ログをコピー',
  copied: 'ログをコピーしました',
  copyFailed: 'コピーに失敗しました。クリップボードの権限を確認してください。',
  level: 'ログレベル',
  all: 'すべてのレベル',
  loading: 'ログを読み込み中…',
  empty: '条件に一致する実行イベントはありません',
  offline: 'ノードはオフラインです。プラットフォームに保存済みの履歴を引き続き閲覧できます。',
  unsupported:
    '新しいイベントを収集するにはノードの Agent をアップグレードしてください。保存済みの履歴は引き続き閲覧できます。',
  paused: '一時停止中',
  live: '自動更新中',
  failed: 'ログを読み込めませんでした。再試行しています。',
}
const es: typeof zh = {
  title: 'Registros de Edge',
  hint: 'Los eventos de ejecución se guardan en la plataforma aunque cierres esta ventana. Puedes consultar el historial; no incluye registros de acceso por solicitud ni detalles de errores sin procesar.',
  retention: (days: number, mb: number) =>
    `Retención de la plataforma: ${days} ${days === 1 ? 'día' : 'días'}, ${mb} MB por nodo; 200 entradas por página.`,
  older: 'Registros anteriores',
  latest: 'Volver a los más recientes',
  history: 'Historial',
  pause: 'Pausar',
  resume: 'Reanudar',
  copy: 'Copiar registros',
  copied: 'Registros copiados',
  copyFailed: 'No se pudo copiar. Revisa los permisos del portapapeles.',
  level: 'Nivel de registro',
  all: 'Todos los niveles',
  loading: 'Leyendo registros…',
  empty: 'No hay eventos de ejecución coincidentes',
  offline: 'Nodo desconectado. El historial guardado en la plataforma sigue disponible.',
  unsupported:
    'Actualiza el Agent del nodo para recopilar nuevos eventos. El historial guardado sigue disponible.',
  paused: 'En pausa',
  live: 'Actualización automática',
  failed: 'No se pudieron leer los registros. Reintentando.',
}
export const edgeLogText = { zh, en, ja, es }
export const useEdgeLogText = () => pickLang(useLang(), edgeLogText)
