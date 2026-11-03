import { useLang } from '.'
const zh = {
  title: '升级为入口节点',
  manage: '入口与 DNS',
  description:
    '保留现有服务和 Worker 角色，为此节点增加公网入口。准备完成前，请勿把 DNS 指向此节点。',
  start: '准备入口',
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
    verifying: '验证公网 HTTPS',
    activating: '完成入口接管',
    rolling_back: '关闭未通过验证的入口',
    ready: '入口已就绪，可以配置 DNS',
    failed: '准备失败',
  } as Record<string, string>,
  dns: '需要配置的 DNS 记录',
  type: '类型',
  value: '目标地址',
  hint: '在 DNS 服务商添加下列记录，保留仍在使用的旧入口。独立域名记录会覆盖泛域名，需要逐一核对。无需把所有域名切到此节点。',
  proxy:
    'Cloudflare 橙云会隐藏源站 IP，检测到代理不代表源站已指向此节点。请在 Cloudflare 核对记录内容，并使用 Full (strict)。',
  migration:
    '此节点可以转发面板请求；面板数据库、密钥和 Headscale 仍在原控制节点。迁移控制面需另外执行备份、单写者切换及端点更新。',
  commands: '查看 DNS 命令',
  cf: 'Cloudflare 添加记录命令',
  cfHint:
    '仅用于添加不存在的直连记录。在终端设置 CF_ZONE_ID 和 CF_API_TOKEN；已有同名记录请在 DNS 控制台修改，勿重复创建。开启橙云请在控制台操作。',
  states: {
    unchecked: '尚未检测',
    missing: '未解析或查询失败',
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
    verifying: 'Verify public HTTPS',
    activating: 'Finalize ingress activation',
    rolling_back: 'Close unverified public ingress',
    ready: 'Ingress ready — configure DNS',
    failed: 'Preparation failed',
  },
  dns: 'DNS records to configure',
  type: 'Type',
  value: 'Target address',
  hint: 'Add these records at your DNS provider and retain existing entrances still in use. Explicit hostname records override wildcards; check each one. You do not have to move every hostname here.',
  proxy:
    'Cloudflare orange cloud hides origin addresses. Detecting a proxy does not verify the origin. Check each record’s content in Cloudflare and use Full (strict).',
  migration:
    'This node can forward panel requests. The panel database, keys and Headscale remain on the original control node. Moving the control plane requires a separate backup, single-writer handoff and endpoint update.',
  commands: 'DNS commands',
  cf: 'Cloudflare add-record command',
  cfHint:
    'Only for new DNS-only records. Set CF_ZONE_ID and CF_API_TOKEN in your terminal. Edit existing records in your DNS console instead of creating duplicates. Enable orange cloud in the console if needed.',
  states: {
    unchecked: 'Not checked',
    missing: 'Missing or lookup failed',
    points_to_node: 'Includes this node',
    other_target: 'Other address',
    cloudflare_proxy: 'Cloudflare proxy · verify origin',
  },
}
export function useIngressText() {
  return useLang() === 'zh' ? zh : en
}
