import { useLang } from '.'
const zh = {
  title: '升级为入口节点',
  manage: '入口与 DNS',
  description:
    '保留现有服务和 Worker 角色，为此节点增加公网入口。准备完成前，请勿把 DNS 指向此节点。',
  start: '准备入口',
  progress: '入口准备进度',
  running: '进行中',
  completed: '已完成',
  pending: '待执行',
  background:
    '准备在后台继续，关闭窗口不会中断。首次安装和插件下载可能需要几分钟。',
  retry: '重新准备',
  retrying: '重试中',
  close: '关闭',
  check: '检测 DNS',
  loading: '正在读取入口状态…',
  error: '读取失败，请重试。',
  unsupported:
    '请先升级并连接此节点的 Agent。节点需已检测到公网 IP，或配置了实际 IPv4/IPv6 地址。',
  phases: {
    preparing: '安装内部 Traefik，启动 Edge',
    plugins: '等待已启用的插件就绪',
    routes: '同步证书和路由',
    opening: '开放公网入口',
    verifying: '验证公网 HTTPS 与应用后端',
    activating: '完成入口接管',
    rolling_back: '关闭未通过验证的入口',
    ready: '入口已就绪',
    failed: '准备失败',
  } as Record<string, string>,
  readySummary: (n: number, m: number) =>
    `入口已就绪：${n} 个域名可以切换，${m} 个暂时不能。`,
  readyExplain:
    '"入口已就绪"指此节点的公网 HTTPS 和面板中转已通过验证。每个域名还要单独验证：此节点能否访问它背后的每个实例。',
  recheck: '重新检测后端',
  rechecking: '正在检测后端…',
  checkedAt: (at: string) => `后端检测时间：${at}`,
  neverChecked: '后端尚未检测',
  dns: 'DNS 配置建议',
  blockedTitle: '暂时不能切换的域名',
  blockedHint:
    '这些域名背后没有此节点能访问的实例。切换它们会导致访问失败。先按提示处理，再重新检测后端。',
  backend: {
    served: '后端可达',
    partial: '部分后端可达',
    unserved: '后端不可达',
    unchecked: '后端未检测',
  } as Record<string, string>,
  partialWarning:
    '只有部分实例能从此节点访问。可以切换，但这个域名在此节点上只有部分容量。',
  placement: { local: '服务在此节点运行', region: '服务在此节点的地域运行', remote: '服务在其他地域' } as Record<string, string>,
  remoteWarning: (nodes: string) => `这个服务只在 ${nodes} 运行，不在此节点的地域。把域名指向这里可以访问，但每个请求都要跨地域转发；更合适的做法是指向离服务近的入口。`,
  reasons: {
    loopback_on_node: '实例发布在其他节点的 127.0.0.1 上，只有那个节点能访问',
    unreachable: '此节点无法连接到实例',
    unhealthy: '连接成功，但健康检查失败',
    agent_unavailable: '此节点的 Agent 没有响应检测',
  } as Record<string, string>,
  hints: {
    migrateRolling: (service: string, node: string) =>
      `迁移 ${service}：在节点 ${node} 上用网状网络地址重建这个实例，其他实例继续提供服务。`,
    migrateRestart: (service: string, node: string) =>
      `迁移 ${service}：在节点 ${node} 上重建它唯一的副本。重启期间服务会停止一次。`,
    noMesh: (service: string, node: string) =>
      `节点 ${node} 本身没有网状网络地址（未设置 --backend-ip）。先配置，再迁移 ${service}。`,
    unreachable: (node: string) =>
      `检查节点 ${node} 的网状网络策略和防火墙，然后重新检测。`,
    unhealthy: '检查服务的健康检查路径和实例日志，然后重新检测。',
    agent_unavailable: '检查此节点 Agent 的连接，然后重新检测。',
  },
  migrate: (service: string) => `迁移 ${service}`,
  migrating: (service: string) => `正在迁移 ${service}…`,
  migrateConfirmTitle: (service: string) => `迁移 ${service}？`,
  migrateConfirmBody: (service: string) =>
    `${service} 只运行一个副本并使用数据卷。迁移会先停止它，再用网状网络地址重建。重启期间服务不可用。`,
  migrateConfirm: '停止并迁移',
  migrateQueued: (service: string) => `已开始迁移 ${service}。完成后会自动重新检测后端。`,
  migrateDone: (service: string) => `${service} 迁移完成，正在重新检测后端。`,
  migrateFailed: (service: string) => `${service} 迁移失败。旧实例继续提供服务，详情见部署记录。`,
  migrateUnavailable: '没有可以迁移的实例。',
  replicasNote:
    '一个服务的多个副本不代表它运行在多个节点上，也不提供跨节点的高可用。副本可能都在同一个节点。',
  blockedMembers: '阻止此泛域名切换的域名',
  noRecordForBlocked: '这些域名切换后才会给出泛域名记录。',
  covered: '可由此泛域名覆盖的域名',
  coveredHint:
    '通常无需逐条添加这些域名。已有独立记录会优先于泛域名生效；若要切换到此节点，请修改对应记录。检测 DNS 时仍会逐个核对实际解析。',
  coveredMismatch:
    '部分域名未解析到此节点，请展开核对；仅在计划切换这些域名时修改 DNS。',
  type: '类型',
  value: '目标地址',
  hint: '只配置希望通过此节点访问的域名。优先使用下列泛域名，无需重复添加其覆盖的应用域名；未被覆盖的面板域名、自定义域名按需单独配置。已有记录请修改，不要重复添加。',
  proxy:
    'Cloudflare 橙云会隐藏源站 IP，检测到代理不代表源站已指向此节点。请在 Cloudflare 核对记录内容，并使用 Full (strict)。',
  migration:
    '此节点可以转发面板请求；面板数据库、密钥和 Headscale 仍在原控制节点。迁移控制面需另外执行备份、单写者切换及端点更新。',
  commands: '查看 DNS 命令',
  cf: 'Cloudflare 添加记录命令',
  cfHint:
    '仅用于添加不存在的直连记录。在终端设置 CF_ZONE_ID 和 CF_API_TOKEN；已有同名记录请在 DNS 控制台修改，勿重复创建。开启橙云请在控制台操作。',
  dnsOverall: {
    incomplete: 'DNS 检测未完成：部分域名查询失败或未检测，无法得出结论。请重新检测。',
    mismatch: 'DNS 检测完成：部分域名没有记录或指向其他地址。',
    proxied: 'DNS 检测完成：其余域名都指向此节点，但经 Cloudflare 代理的域名无法核对源站。',
    pointing: 'DNS 检测完成：所有域名都指向此节点。',
  } as Record<string, string>,
  dnsCounts: (s: {
    total: number
    points_to_node: number
    proxy: number
    other_target: number
    missing: number
    lookup_failed: number
    unchecked: number
  }) =>
    [
      `共 ${s.total} 个域名`,
      `指向此节点 ${s.points_to_node}`,
      s.proxy ? `Cloudflare 代理 ${s.proxy}` : '',
      s.other_target ? `指向其他地址 ${s.other_target}` : '',
      s.missing ? `没有记录 ${s.missing}` : '',
      s.lookup_failed ? `查询失败 ${s.lookup_failed}` : '',
      s.unchecked ? `未检测 ${s.unchecked}` : '',
    ]
      .filter(Boolean)
      .join(' · '),
  states: {
    unchecked: '尚未检测',
    missing: '没有记录',
    lookup_failed: '查询失败',
    points_to_node: '包含此节点',
    other_target: '指向其他地址',
    cloudflare_proxy: 'Cloudflare 代理 · 源站待核对',
  } as Record<string, string>,
}
const en: typeof zh = {
  title: 'Promote to ingress',
  manage: 'Ingress and DNS',
  description:
    'Keep existing services and the Worker role while adding a public ingress. Do not point DNS here until preparation completes.',
  start: 'Prepare ingress',
  progress: 'Ingress preparation progress',
  running: 'In progress',
  completed: 'Completed',
  pending: 'Pending',
  background:
    'Preparation continues in the background if you close this window. Initial installation and plugin downloads may take a few minutes.',
  retry: 'Retry preparation',
  retrying: 'Retrying',
  close: 'Close',
  check: 'Check DNS',
  loading: 'Loading ingress status…',
  error: 'Could not load status. Please retry.',
  unsupported:
    'Upgrade and connect this node’s Agent first. The node needs a detected or explicitly configured public IPv4/IPv6 address.',
  phases: {
    preparing: 'Install private Traefik and start Edge',
    plugins: 'Wait for enabled plugins',
    routes: 'Synchronize certificates and routes',
    opening: 'Open public ingress',
    verifying: 'Verify public HTTPS and application backends',
    activating: 'Finalize ingress activation',
    rolling_back: 'Close unverified public ingress',
    ready: 'Ingress ready',
    failed: 'Preparation failed',
  },
  readySummary: (n: number, m: number) =>
    `Ingress ready: ${n} hostname${n === 1 ? '' : 's'} can be switched, ${m} cannot yet.`,
  readyExplain:
    '"Ingress ready" means this node’s public HTTPS and panel relay passed verification. Each hostname is verified separately: can this node reach every instance behind it?',
  recheck: 'Re-check backends',
  rechecking: 'Checking backends…',
  checkedAt: (at: string) => `Backends checked at ${at}`,
  neverChecked: 'Backends not checked yet',
  dns: 'DNS configuration suggestions',
  blockedTitle: 'Hostnames that cannot be switched yet',
  blockedHint:
    'No instance behind these hostnames is reachable from this node. Switching them would make them fail. Follow the hint, then re-check backends.',
  backend: {
    served: 'Backends reachable',
    partial: 'Some backends reachable',
    unserved: 'Backends unreachable',
    unchecked: 'Backends not checked',
  },
  partialWarning:
    'Only some instances are reachable from this node. The hostname can be switched, with reduced capacity on this node.',
  placement: { local: 'Runs on this node', region: 'Runs in this node’s region', remote: 'Runs in another region' } as Record<string, string>,
  remoteWarning: (nodes: string) => `This service runs only on ${nodes}, outside this node’s region. Pointing the hostname here works, and every request crosses regions; an ingress near the service is the better target.`,
  reasons: {
    loopback_on_node: 'The instance is published on 127.0.0.1 of another node, which only that node can reach',
    unreachable: 'This node could not connect to the instance',
    unhealthy: 'Connected, but the health check failed',
    agent_unavailable: 'This node’s Agent did not answer the check',
  },
  hints: {
    migrateRolling: (service: string, node: string) =>
      `Migrate ${service}: the instance is recreated on node ${node} with the mesh address while the other instances keep serving.`,
    migrateRestart: (service: string, node: string) =>
      `Migrate ${service}: its single copy is recreated on node ${node}. The service stops once during the restart.`,
    noMesh: (service: string, node: string) =>
      `Node ${node} itself has no mesh backend address (--backend-ip not set). Configure it, then migrate ${service}.`,
    unreachable: (node: string) =>
      `Check the mesh policy and the firewall on node ${node}, then re-check.`,
    unhealthy: 'Check the service’s health path and the instance logs, then re-check.',
    agent_unavailable: 'Check this node’s Agent connection, then re-check.',
  },
  migrate: (service: string) => `Migrate ${service}`,
  migrating: (service: string) => `Migrating ${service}…`,
  migrateConfirmTitle: (service: string) => `Migrate ${service}?`,
  migrateConfirmBody: (service: string) =>
    `${service} runs one copy and keeps its data in volumes. Migrating stops it first, then recreates it with the mesh address. The service is unavailable during the restart.`,
  migrateConfirm: 'Stop and migrate',
  migrateQueued: (service: string) => `Migration of ${service} started. Backends are re-checked when it finishes.`,
  migrateDone: (service: string) => `${service} migrated. Re-checking backends.`,
  migrateFailed: (service: string) => `Migration of ${service} failed. The previous instances keep serving; see the deployment.`,
  migrateUnavailable: 'No instance can be migrated.',
  replicasNote:
    'Several replicas of a service do not mean it runs on more than one node, and do not give cross-node high availability. They may all be on one node.',
  blockedMembers: 'Hostnames blocking this wildcard',
  noRecordForBlocked: 'The wildcard record is suggested once these hostnames can be switched.',
  covered: 'Hostnames this wildcard can cover',
  coveredHint:
    'These hostnames usually need no separate records. Existing explicit records take precedence; update them if moving these hostnames here. Check DNS still verifies each hostname individually.',
  coveredMismatch:
    'Some hostnames do not resolve to this node. Expand to review; change DNS only for hostnames you intend to move.',
  type: 'Type',
  value: 'Target address',
  hint: 'Configure only the hostnames you want to serve through this node. Prefer the suggested wildcards without adding duplicate application records. Configure uncovered panel and custom domains separately as needed. Edit existing records instead of adding duplicates.',
  proxy:
    'Cloudflare orange cloud hides origin addresses. Detecting a proxy does not verify the origin. Check each record’s content in Cloudflare and use Full (strict).',
  migration:
    'This node can forward panel requests. The panel database, keys and Headscale remain on the original control node. Moving the control plane requires a separate backup, single-writer handoff and endpoint update.',
  commands: 'DNS commands',
  cf: 'Cloudflare add-record command',
  cfHint:
    'Only for new DNS-only records. Set CF_ZONE_ID and CF_API_TOKEN in your terminal. Edit existing records in your DNS console instead of creating duplicates. Enable orange cloud in the console if needed.',
  dnsOverall: {
    incomplete:
      'DNS check incomplete: some lookups failed or did not run, so there is no conclusion. Check again.',
    mismatch: 'DNS check complete: some hostnames have no record or point elsewhere.',
    proxied:
      'DNS check complete: the other hostnames point to this node, but the origin of those behind the Cloudflare proxy cannot be verified.',
    pointing: 'DNS check complete: every hostname points to this node.',
  },
  dnsCounts: (s) =>
    [
      `${s.total} hostname${s.total === 1 ? '' : 's'}`,
      `${s.points_to_node} pointing to this node`,
      s.proxy ? `${s.proxy} behind the Cloudflare proxy` : '',
      s.other_target ? `${s.other_target} pointing elsewhere` : '',
      s.missing ? `${s.missing} without a record` : '',
      s.lookup_failed ? `${s.lookup_failed} lookup${s.lookup_failed === 1 ? '' : 's'} failed` : '',
      s.unchecked ? `${s.unchecked} not checked` : '',
    ]
      .filter(Boolean)
      .join(' · '),
  states: {
    unchecked: 'Not checked',
    missing: 'No record',
    lookup_failed: 'Lookup failed',
    points_to_node: 'Includes this node',
    other_target: 'Other address',
    cloudflare_proxy: 'Cloudflare proxy · verify origin',
  },
}
export function useIngressText() {
  return useLang() === 'zh' ? zh : en
}
