import { pickLang, useLang } from '.'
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
const ja: typeof zh = {
  plugins: 'プラグイン',
  firewall: 'ファイアウォール',
  javascript: 'JavaScript 拡張',
  otel: 'OpenTelemetry',
  title: '地域ルーティング',
  description:
    'リクエストが Ingress に到達した後、設定したリージョンの正常なレプリカへ優先的に転送します。DNS と CDN のエントリポイントは利用者が管理します。',
  enable: '地域ルーティングを有効化',
  save: '保存',
  saved: '設定を保存しました',
  source: 'IP 位置情報提供: DB-IP（CC BY 4.0）',
  database: '国データベース',
  cityDatabase: '都市データベース',
  cityEnable: '都市レベルの位置情報ヘッダー',
  cityHint:
    'アプリへのリクエストに X-Berth-Client-City、-Region、-Latitude、-Longitude を付与します。Ingress ノードは国データベースに加えて DB-IP City Lite（展開後約 130 MB、毎月更新）をダウンロードしますが、国の判定は引き続き国データベースが使われます。精度は都市レベルまでで、モバイル回線では通信事業者の所在都市として判定されることがあります。',
  cityOnly: '都市データベースがまだ読み込まれていません',
  lifecycle:
    'データは有効化後にダウンロードされます。稼働中のすべての Ingress ノードで検証・読み込みとルート確認が完了してから有効化されます。無効化するとリーダーをアンロードし、ディスクキャッシュは保持します。',
  defaultNode: 'デフォルトのフォールバックノード',
  automaticControl: '現在のコントロールノードを自動選択',
  deletedNode: '（削除済みノード）',
  fallback:
    '地域が不明な場合や優先リージョンに正常なレプリカがない場合は、デフォルトノード上の同一サービス（自動選択時はリクエストを受信した Ingress ノードのローカルレプリカを優先）、次に他の正常なレプリカへ転送します。正常なレプリカがない場合は 503 を返します。',
  country: '国・地域コード',
  regions: 'リージョン優先順',
  regionHint:
    'カンマ区切り（例: us-west, sg）。先にノードページでリージョンを設定してください。',
  add: 'リージョンルールを追加',
  remove: '削除',
  invalid:
    '国コードは重複しない英大文字 2 文字にしてください。リージョンは英小文字・数字・ハイフンのみ、各 32 文字以内です。',
  invalidCountry: '重複しない英大文字 2 文字で指定してください',
  invalidRegions:
    '各リージョンは英小文字で始まり、英小文字・数字・ハイフンのみ、32 文字以内、重複不可、最大 16 件です',
  noNodes: '稼働中の Ingress ノードはありません',
  noRules:
    'リージョンルールはまだありません。有効化したサービスはデフォルトのフォールバック順を使用します。',
  nodeRegion: 'ノードリージョン',
  editRegion: 'リージョンを設定',
  regionExample: '例: hk, sg, us-west（空欄で未設定）',
  regionManual:
    'サーバーの実際の設置場所を入力してください。IP による位置判定は概算であり、管理者の設定が優先されます。',
  service: 'リージョン内レプリカを優先',
  serviceHint:
    '既存の正常なレプリカのみを選択し、自動スケールは行いません。各リージョンのレプリカの CPU・メモリ・データベース接続数は個別に計画してください。',
  production: '本番環境',
  previews: 'プレビュー環境',
  pending: 'プラグインの準備がまだ完了していないため、通常のロードバランシングが動作しています。',
  state: {
    disabled: '無効',
    disabling: '無効化中',
    preparing: '準備中',
    activating: 'ルート確認中',
    active: '有効',
    ready: 'データベース準備完了',
    pending: 'ノード待機中',
    offline: 'オフライン',
    agent_too_old: 'Agent の更新または Edge の有効化が必要',
    downloading: 'ダウンロード中',
    verifying: '検証と読み込み中',
    failed: '失敗',
    unavailable: '利用不可',
  },
}
const es: typeof zh = {
  plugins: 'Complementos',
  firewall: 'Firewall',
  javascript: 'Extensiones JavaScript',
  otel: 'OpenTelemetry',
  title: 'Enrutamiento geográfico',
  description:
    'Cuando una solicitud llega a un nodo de entrada, prioriza las réplicas saludables en las regiones configuradas. Tú gestionas los puntos de entrada DNS y CDN.',
  enable: 'Activar enrutamiento geográfico',
  save: 'Guardar',
  saved: 'Ajustes guardados',
  source: 'Geolocalización IP por DB-IP (CC BY 4.0)',
  database: 'Base de datos de países',
  cityDatabase: 'Base de datos de ciudades',
  cityEnable: 'Cabeceras de ubicación por ciudad',
  cityHint:
    'Añade X-Berth-Client-City, -Region, -Latitude y -Longitude a las solicitudes enviadas a tus aplicaciones. Los nodos de entrada descargan DB-IP City Lite (aprox. 130 MB descomprimido, actualización mensual) además de la base de países, que sigue determinando el país. Solo tiene precisión a nivel de ciudad; las redes móviles suelen resolverse a la ciudad del operador.',
  cityOnly: 'La base de datos de ciudades todavía no está cargada',
  lifecycle:
    'Los datos se descargan solo tras activar la función. Todos los nodos de entrada en servicio deben verificarlos, cargarlos y confirmar las rutas antes de activarse. Al desactivarla se descarga el lector y se conserva la caché en disco.',
  defaultNode: 'Nodo de respaldo predeterminado',
  automaticControl: 'Seleccionar automáticamente el nodo de control actual',
  deletedNode: '(nodo eliminado)',
  fallback:
    'Si la ubicación es desconocida o la región preferida no tiene réplicas saludables, se usa el mismo servicio en el nodo predeterminado (en selección automática, primero una réplica en el nodo de entrada que recibió la solicitud) y después otras réplicas saludables. Sin réplicas saludables devuelve 503.',
  country: 'Código de país / territorio',
  regions: 'Orden de preferencia de regiones',
  regionHint:
    'Separadas por comas, por ejemplo us-west, sg. Configura primero las regiones en los nodos.',
  add: 'Añadir regla regional',
  remove: 'Eliminar',
  invalid:
    'Usa códigos de país únicos de dos letras mayúsculas. Las regiones usan letras minúsculas, dígitos y guiones, hasta 32 caracteres.',
  invalidCountry: 'Deben ser dos letras mayúsculas únicas',
  invalidRegions:
    'Cada región debe empezar por una letra minúscula, usar solo minúsculas, dígitos y guiones, ser única, tener hasta 32 caracteres y un máximo de 16 regiones',
  noNodes: 'No hay nodos de entrada en servicio',
  noRules:
    'Todavía no hay reglas regionales. Los servicios activados usarán el orden de respaldo predeterminado.',
  nodeRegion: 'Región del nodo',
  editRegion: 'Configurar región',
  regionExample: 'Por ejemplo hk, sg, us-west; vacío significa sin asignar',
  regionManual:
    'Indica la ubicación real de despliegue. La ubicación por IP es aproximada; la configuración del administrador prevalece.',
  service: 'Priorizar réplicas regionales',
  serviceHint:
    'Usa las réplicas saludables existentes sin escalar automáticamente. Planifica por separado la CPU, la memoria y las conexiones de base de datos de cada réplica regional.',
  production: 'Producción',
  previews: 'Vistas previas',
  pending: 'El complemento todavía no está listo. Sigue activo el balanceo de carga habitual.',
  state: {
    disabled: 'Desactivado',
    disabling: 'Desactivando',
    preparing: 'Preparando',
    activating: 'Confirmando rutas',
    active: 'Activo',
    ready: 'Base de datos lista',
    pending: 'Esperando al nodo',
    offline: 'Desconectado',
    agent_too_old: 'Actualiza el Agent o activa Edge',
    downloading: 'Descargando',
    verifying: 'Verificando y cargando',
    failed: 'Con fallos',
    unavailable: 'No disponible',
  },
}
export const geoText = { zh, en, ja, es }

export function useGeoText() {
  return pickLang(useLang(), geoText)
}
