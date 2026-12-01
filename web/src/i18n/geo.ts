import { useLang } from '.'
const zh = {
  plugins: '插件',
  firewall: '防火墙',
  javascript: 'JavaScript 扩展',
  otel: 'OpenTelemetry',
  title: '地域路由',
  description:
    '请求到达入口后，优先转发到指定地域的健康副本。DNS 和 CDN 入口由你配置。',
  enable: '启用地域路由插件',
  save: '保存',
  saved: '设置已保存',
  source: 'IP 地理数据由 DB-IP 提供（CC BY 4.0）',
  database: '国家数据库',
  cityDatabase: '城市数据库',
  cityEnable: '城市级位置请求头',
  cityHint:
    '向应用请求添加 X-Berth-Client-City、-Region、-Latitude、-Longitude。入口节点会在国家库之外另外下载 DB-IP City Lite（解压后约 130 MB，每月更新），国家始终来自国家库。仅精确到城市；移动网络常被定位到运营商所在城市。',
  cityOnly: '城市数据库尚未加载',
  lifecycle:
    '启用后才下载数据。所有在用入口节点下载、校验并加载完成，且确认路由后才会显示已启用。关闭会卸载数据库，保留磁盘缓存。',
  defaultNode: '默认回退节点',
  automaticControl: '自动选择当前控制节点',
  deletedNode: '（节点已删除）',
  fallback:
    '未知地域或优先地域无健康副本时，使用默认节点上的同服务实例（自动选择时先用接收请求的入口节点本机副本）；不可用时选择其他健康副本，全部不可用返回 503。',
  country: '国家 / 地区代码',
  regions: '地域优先顺序',
  regionHint: '用逗号分隔，例如 us-west, sg。地域需先在节点页面配置。',
  add: '添加地域规则',
  remove: '删除',
  invalid:
    '国家代码须为两个大写字母且不能重复；地域使用小写字母、数字和连字符，每项最多 32 个字符。',
  invalidCountry: '须为两个大写字母，且不能与其他规则重复',
  invalidRegions: '每项须为小写字母开头，仅含小写字母、数字和连字符，最多 32 个字符，不能重复，最多 16 项',
  noNodes: '尚无在用入口节点',
  noRules: '尚无地域规则，开启的服务将使用默认回退顺序。',
  nodeRegion: '节点地域',
  editRegion: '配置地域',
  regionExample: '例如 hk、sg、us-west；留空表示未配置',
  regionManual:
    '按服务器的实际部署位置填写。IP 定位仅能近似识别位置，地域标签以管理员配置为准。',
  service: '服务地域优先',
  serviceHint:
    '只选择现有健康副本，不自动扩容。多地域副本的 CPU、内存及数据库连接成本需单独规划。',
  production: '生产环境',
  previews: '预览环境',
  pending: '插件尚未就绪，目前仍按普通负载均衡运行。',
  state: {
    disabled: '未启用',
    disabling: '停用中',
    preparing: '准备中',
    activating: '确认路由中',
    active: '已启用',
    ready: '数据库就绪',
    pending: '等待节点',
    offline: '离线',
    agent_too_old: '需要升级 Agent 或启用 Edge',
    downloading: '下载中',
    verifying: '校验与加载中',
    failed: '失败',
    unavailable: '不可用',
  } as Record<string, string>,
}
const en: typeof zh = {
  plugins: 'Plugins',
  firewall: 'Firewall',
  javascript: 'JavaScript extensions',
  otel: 'OpenTelemetry',
  title: 'Geographic routing',
  description:
    'After a request reaches ingress, prefer healthy replicas in the configured regions. You manage DNS and CDN entry points.',
  enable: 'Enable geographic routing',
  save: 'Save',
  saved: 'Settings saved',
  source: 'IP geolocation by DB-IP (CC BY 4.0)',
  database: 'Country database',
  cityDatabase: 'City database',
  cityEnable: 'City-level location headers',
  cityHint:
    'Adds X-Berth-Client-City, -Region, -Latitude and -Longitude to requests sent to your apps. Ingress nodes download DB-IP City Lite (about 130 MB unpacked, updated monthly) in addition to the country database, which still decides the country. City level only; mobile networks often resolve to the carrier\'s city.',
  cityOnly: 'City database not loaded yet',
  lifecycle:
    'Data downloads only after enabling. All serving ingress nodes must verify and load it and confirm routes before activation. Disabling unloads the reader and keeps the disk cache.',
  defaultNode: 'Default fallback node',
  automaticControl: 'Select the current control node automatically',
  deletedNode: '(deleted node)',
  fallback:
    'Unknown locations or unavailable regions use the same service on the default node (when picked automatically, a replica on the ingress node that received the request comes first), then other healthy replicas. No healthy replica returns 503.',
  country: 'Country / territory code',
  regions: 'Region preference order',
  regionHint:
    'Comma-separated, such as us-west, sg. Configure regions on nodes first.',
  add: 'Add region rule',
  remove: 'Remove',
  invalid:
    'Use unique two-letter uppercase country codes. Regions use lowercase letters, digits and hyphens, up to 32 characters.',
  invalidCountry: 'Must be two unique uppercase letters',
  invalidRegions:
    'Each region must start with a lowercase letter, use only lowercase letters, digits and hyphens, be unique, up to 32 characters and 16 regions',
  noNodes: 'No serving ingress nodes',
  noRules:
    'No region rules yet. Enabled services will use the default fallback order.',
  nodeRegion: 'Node region',
  editRegion: 'Configure region',
  regionExample: 'For example hk, sg, us-west; blank means unassigned',
  regionManual:
    'Use the actual deployment location. IP location is approximate; administrator configuration is authoritative.',
  service: 'Prefer regional replicas',
  serviceHint:
    'Uses existing healthy replicas without scaling automatically. Plan CPU, memory and database connections for each regional replica separately.',
  production: 'Production',
  previews: 'Previews',
  pending: 'The plugin is not ready. Ordinary load balancing remains active.',
  state: {
    disabled: 'Disabled',
    disabling: 'Disabling',
    preparing: 'Preparing',
    activating: 'Confirming routes',
    active: 'Active',
    ready: 'Database ready',
    pending: 'Waiting for node',
    offline: 'Offline',
    agent_too_old: 'Upgrade Agent or enable Edge',
    downloading: 'Downloading',
    verifying: 'Verifying and loading',
    failed: 'Failed',
    unavailable: 'Unavailable',
  },
}
export function useGeoText() {
  return useLang() === 'zh' ? zh : en
}
