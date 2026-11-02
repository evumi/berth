import { useLang } from '.'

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
export const useEdgeLogText = () => (useLang() === 'zh' ? zh : en)
