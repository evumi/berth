// Realistic in-memory data for VITE_MOCK=1. Shapes follow src/lib/types.ts exactly.
import type {
  ApiToken,
  AuditEntry,
  BerthNode,
  CronJob,
  CronRun,
  Deployment,
  DeployEvent,
  Domain,
  Environment,
  Backup,
  BackupTarget,
  GitHubRepo,
  NotificationSettings,
  Template,
  Instance,
  Member,
  Org,
  Project,
  Role,
  RegistryCredential,
  Service,
  ShareLink,
  UpdateStatus,
  User,
  Variable,
} from '@/lib/types'

const now = Date.now()
import { mockDNS, mockDomainState } from './domain-dns'

export const ago = (min: number) => new Date(now - min * 60_000).toISOString()

export const users: User[] = [
  { id: 'usr_lin', email: 'lin@harbor.dev', name: '林小舟', created_at: ago(60 * 24 * 90) },
  { id: 'usr_chen', email: 'chen@harbor.dev', name: '陈一帆', created_at: ago(60 * 24 * 60) },
  { id: 'usr_ada', email: 'ada@harbor.dev', name: 'Ada Park', created_at: ago(60 * 24 * 30) },
  { id: 'usr_wu', email: 'wu@harbor.dev', name: '吴桐', created_at: ago(60 * 24 * 8) },
]

export const orgs: Org[] = [
  {
    id: 'org_harbor',
    slug: 'harbor',
    name: '港湾科技',
    created_at: ago(60 * 24 * 90),
    max_services: 0,
    max_memory_mb: 0,
    max_cpu_milli: 0,
    max_previews: 0,
    max_public_ports: 0,
    max_sandboxes: 0,
    max_sandbox_cpu_milli: 0,
    max_sandbox_memory_mb: 0,
    terminal_for_members: false,
  },
  {
    id: 'org_side',
    slug: 'side',
    name: 'Side Projects',
    created_at: ago(60 * 24 * 20),
    max_services: 10,
    max_memory_mb: 4096,
    max_cpu_milli: 4000,
    max_previews: 3,
    max_public_ports: 5,
    max_sandboxes: 5,
    max_sandbox_cpu_milli: 4000,
    max_sandbox_memory_mb: 4096,
    terminal_for_members: false,
  },
]

export const memberships: { org_id: string; user_id: string; role: Role; created_at: string }[] = [
  { org_id: 'org_harbor', user_id: 'usr_lin', role: 'owner', created_at: ago(60 * 24 * 90) },
  { org_id: 'org_harbor', user_id: 'usr_chen', role: 'member', created_at: ago(60 * 24 * 60) },
  { org_id: 'org_harbor', user_id: 'usr_ada', role: 'member', created_at: ago(60 * 24 * 30) },
  { org_id: 'org_harbor', user_id: 'usr_wu', role: 'viewer', created_at: ago(60 * 24 * 8) },
  { org_id: 'org_side', user_id: 'usr_lin', role: 'owner', created_at: ago(60 * 24 * 20) },
]

export function membersOf(org: string): Member[] {
  return memberships
    .filter((m) => m.org_id === org)
    .map((m) => ({ user: users.find((u) => u.id === m.user_id)!, role: m.role }))
}

export const projects: Project[] = [
  {
    id: 'prj_shop',
    org_id: 'org_harbor',
    slug: 'shop',
    name: '在线商城',
    created_at: ago(60 * 24 * 40),
    previews_enabled: true,
    preview_idle_hours: 24,
    preview_copy_keys: ['LOG_LEVEL', 'NEXT_PUBLIC_SITE_URL'],
  },
  {
    id: 'prj_blog',
    org_id: 'org_harbor',
    slug: 'blog',
    name: '技术博客',
    created_at: ago(60 * 24 * 25),
    previews_enabled: false,
    preview_idle_hours: 24,
  },
  {
    id: 'prj_internal',
    org_id: 'org_harbor',
    slug: 'internal-tools',
    name: 'Internal tools',
    created_at: ago(60 * 24 * 6),
    previews_enabled: true,
    preview_idle_hours: 12,
  },
  // Regional KV and queues: two cells (hk, sg), one of them still being created on first load.
  {
    id: 'prj_edge',
    org_id: 'org_harbor',
    slug: 'edge',
    name: 'edge-api',
    created_at: ago(60 * 24 * 9),
    previews_enabled: true,
    preview_idle_hours: 12,
  },
]

export const environments: Environment[] = [
  env('env_shop_prod', 'prj_shop', 'production', 'production', 'active'),
  env('env_edge_prod', 'prj_edge', 'production', 'production', 'active'),
  {
    ...env('env_shop_pr42', 'prj_shop', 'preview', 'pr-42', 'active'),
    pr_number: 42,
    branch: 'feat/checkout-v2',
    head_sha: '9f1c2ab7e0d4',
    last_active: ago(12),
    url: 'https://web-pr-42.harbor.preview.berth.example.com',
  },
  {
    ...env('env_shop_pr45', 'prj_shop', 'preview', 'pr-45', 'pending_approval'),
    pr_number: 45,
    branch: 'contrib/fix-typo',
    head_sha: '1b0e33c9aa21',
    from_fork: true,
    last_active: ago(30),
  },
  {
    ...env('env_shop_pr38', 'prj_shop', 'preview', 'pr-38', 'sleeping'),
    pr_number: 38,
    branch: 'chore/upgrade-deps',
    head_sha: '77aa0c1d3e9f',
    last_active: ago(60 * 30),
    url: 'https://web-pr-38.harbor.preview.berth.example.com',
  },
  {
    // Closed PR: the API still lists it (status deleted); the UI must hide it.
    ...env('env_shop_pr31', 'prj_shop', 'preview', 'pr-31', 'deleted'),
    pr_number: 31,
    branch: 'feat/old-cart',
    head_sha: '0c0ffee00d1e',
    last_active: ago(60 * 24 * 9),
  },
  env('env_blog_prod', 'prj_blog', 'production', 'production', 'active'),
  env('env_internal_prod', 'prj_internal', 'production', 'production', 'active'),
]

function env(id: string, project: string, kind: Environment['kind'], name: string, status: Environment['status']): Environment {
  return { id, org_id: 'org_harbor', project_id: project, kind, name, status, created_at: ago(60 * 24 * 20) }
}

const health = { path: '/healthz', interval_seconds: 2, timeout_seconds: 2, healthy_threshold: 2, start_timeout_seconds: 120 }

function svc(p: Partial<Service> & Pick<Service, 'id' | 'project_id' | 'slug' | 'name' | 'source'>): Service {
  return {
    org_id: 'org_harbor',
    port: 3000,
    public: true,
    replicas: 2,
    strategy: 'bluegreen',
    health,
    resources: { cpu_milli: 1000, memory_mb: 512 },
    drain_seconds: 30,
    stop_grace_seconds: 10,
    stateful: false,
    created_at: ago(60 * 24 * 30),
    ...p,
    deployment_regions: p.deployment_regions ?? [],
  }
}

export const services: Service[] = [
  svc({
    id: 'svc_edge_worker',
    project_id: 'prj_edge',
    slug: 'worker',
    name: 'worker',
    port: 0,
    public: false,
    replicas: 1,
    source: { type: 'image', image: 'ghcr.io/harbor/edge-worker:1.4.0' },
    health: { ...health, path: '' },
    resources: { cpu_milli: 500, memory_mb: 256 },
    deployment_regions: ['hk'],
  }),
  svc({
    id: 'svc_web',
    project_id: 'prj_shop',
    slug: 'web',
    name: 'web',
    source: { type: 'git', repo_url: 'https://github.com/harbor/shop-web.git', branch: 'main', github_repo_id: 7001 },
  }),
  svc({
    id: 'svc_api',
    project_id: 'prj_shop',
    slug: 'api',
    name: 'api',
    port: 8080,
    replicas: 3,
    strategy: 'rolling',
    source: { type: 'git', repo_url: 'https://github.com/harbor/shop-api.git', github_repo_id: 7002, branch: 'main', subdir: 'server' },
    resources: { cpu_milli: 2000, memory_mb: 1024 },
  }),
  svc({
    id: 'svc_worker',
    project_id: 'prj_shop',
    slug: 'worker',
    name: 'worker',
    port: 0,
    public: false,
    replicas: 1,
    source: { type: 'image', image: 'ghcr.io/harbor/shop-worker:2.3.1' },
    // One argument with spaces: the settings form must send it back untouched.
    command: ['sh', '-c', 'npm run migrate && npm start'],
    health: { ...health, path: '' },
    resources: { cpu_milli: 500, memory_mb: 256 },
  }),
  svc({
    id: 'svc_pg',
    project_id: 'prj_shop',
    slug: 'main-db',
    name: 'main-db',
    port: 5432,
    public: false,
    replicas: 1,
    strategy: 'recreate',
    stateful: true,
    source: { type: 'database', database_kind: 'postgres', database_version: '17', image: 'postgres:17.11-alpine' },
    health: { ...health, path: '' },
    resources: { cpu_milli: 1000, memory_mb: 1024 },
    volumes: [{ name: 'data', mount_path: '/var/lib/postgresql/data' }],
    // The first region is where the primary belongs; it runs on tokyo-1 (hk), which the members card says.
    deployment_regions: ['us-west', 'hk'],
  }),
  svc({
    id: 'svc_blog',
    project_id: 'prj_blog',
    slug: 'site',
    name: 'site',
    port: 80,
    replicas: 1,
    // Uploaded images live in a volume, so the site starts out stateful (settings: volume overlap).
    strategy: 'recreate',
    stateful: true,
    volumes: [{ name: 'uploads', mount_path: '/usr/share/nginx/html/uploads' }],
    source: { type: 'image', image: 'nginx:1.27-alpine' },
    health: { ...health, path: '/' },
  }),
]

const commits = [
  ['a3f9c21', '修复购物车数量为 0 时的显示问题'],
  ['8e2d104', 'feat: 结算页支持优惠券'],
  ['5bc7e90', 'chore: 升级 Next.js 到 16.2'],
  ['d41a7f3', '首页首屏加载提速 40%'],
  ['2c90be5', 'fix: 订单列表分页错位'],
  ['f07e6a8', '新增商品详情图片懒加载'],
] as const

export const deployments: Deployment[] = []
export const events = new Map<string, DeployEvent[]>()
export const buildLogs = new Map<string, string>()
export const instances: Instance[] = []

let depSeq = 100
export function newDepId() {
  // Deterministic, so a deep link to a fixture deployment survives a reload of the mock.
  const n = depSeq++
  return `dep_${n.toString(36)}mock${(Math.imul(n, 2654435761) >>> 0).toString(36).padStart(6, '0').slice(0, 6)}`
}

function addDep(d: Partial<Deployment> & Pick<Deployment, 'service_id' | 'environment_id' | 'status'>, minutesAgo: number, took = 3) {
  const s = services.find((x) => x.id === d.service_id)!
  const dep: Deployment = {
    id: newDepId(),
    org_id: 'org_harbor',
    project_id: s.project_id,
    trigger: 'push',
    created_by: 'usr_lin',
    created_at: ago(minutesAgo),
    started_at: ago(minutesAgo),
    finished_at: d.status === 'live' || d.status === 'superseded' || d.status === 'failed' ? ago(minutesAgo - took) : undefined,
    image: s.source.type === 'git' ? `berth/${s.id}:${minutesAgo}` : s.source.image,
    ...d,
  }
  deployments.push(dep)
  events.set(dep.id, standardEvents(dep, d.status))
  return dep
}

export function standardEvents(dep: Deployment, upTo: Deployment['status']): DeployEvent[] {
  const base = Date.parse(dep.created_at)
  const steps: [Deployment['status'], string, number][] = [
    ['queued', 'Deployment queued', 0],
    ['building', 'Building image on node harbor-1', 4],
    ['starting', 'Starting 2 instances', 74],
    ['healthy', 'All instances passed health checks', 96],
    ['switching', 'Switching traffic to the new version', 99],
    ['live', 'Live. Old instances drain in 30 s', 104],
  ]
  const out: DeployEvent[] = []
  for (const [st, msg, sec] of steps) {
    out.push({ deployment_id: dep.id, at: new Date(base + sec * 1000).toISOString(), status: st, message: msg })
    if (st === upTo) break
    if (upTo === 'failed' && st === 'starting') {
      out.push({
        deployment_id: dep.id,
        at: new Date(base + 130_000).toISOString(),
        status: 'failed',
        message: dep.error ?? 'failed',
      })
      break
    }
  }
  return out
}

// web: healthy history with one failure
commits.forEach(([sha, msg], i) => {
  const status = i === 0 ? 'live' : i === 2 ? 'failed' : 'superseded'
  addDep(
    {
      service_id: 'svc_web',
      environment_id: 'env_shop_prod',
      status,
      commit_sha: sha + '4b1e9d0c2a',
      commit_message: msg,
      trigger: i === 3 ? 'manual' : i === 4 ? 'rollback' : 'push',
      error: status === 'failed' ? '健康检查没通过：/healthz 返回 502（连续 60 次）。程序可能没监听 3000 端口。' : undefined,
      created_by: i % 2 ? 'usr_chen' : 'usr_lin',
    },
    40 + i * 60 * 7,
    2 + (i % 3),
  )
})
// web: older history, beyond log retention (more than 10, and older than 5 days)
const olderCommits = [
  ['7d3e1f0', 'feat: 会员积分页'],
  ['b19a2c4', 'fix: 支付回调重复入账'],
  ['46c0d8e', 'chore: 依赖安全更新'],
  ['e5f7a31', '商品搜索支持拼音'],
  ['0a9b6d2', 'feat: 售后申请流程'],
  ['c37e4b8', 'fix: iOS 上图片上传失败'],
  ['92d1f5a', '首页推荐位改版'],
  ['1f8c0e7', 'chore: 日志接入'],
] as const
olderCommits.forEach(([sha, msg], i) => {
  const status = i === 3 ? 'failed' : i === 5 ? 'rolled_back' : i === 6 ? 'cancelled' : 'superseded'
  addDep(
    {
      service_id: 'svc_web',
      environment_id: 'env_shop_prod',
      status,
      commit_sha: sha + '0d1e2f3a4b',
      commit_message: msg,
      trigger: i === 2 ? 'manual' : 'push',
      error: status === 'failed' ? '构建失败：pnpm install 超时。' : undefined,
      created_by: i % 2 ? 'usr_lin' : 'usr_chen',
      ...(status === 'cancelled' || status === 'rolled_back' ? { finished_at: ago(60 * 24 * (3 + i * 2) - 2) } : {}),
    },
    60 * 24 * (3 + i * 2),
    3,
  )
})

/** Log retention as the panel applies it: per service and environment, logs stay for the 10 newest deployments created in the last 5 days; running and live ones always keep theirs. */
export function applyRetention(service?: string, env?: string) {
  const groups = new Map<string, Deployment[]>()
  for (const d of deployments) {
    if ((service && d.service_id !== service) || (env && d.environment_id !== env)) continue
    const k = d.service_id + '|' + d.environment_id
    groups.set(k, [...(groups.get(k) ?? []), d])
  }
  const since = Date.now() - 5 * 24 * 3600_000
  for (const g of groups.values()) {
    g.sort((a, b) => b.created_at.localeCompare(a.created_at))
    g.forEach((d, i) => {
      const prunable = ['failed', 'rolled_back', 'superseded', 'cancelled'].includes(d.status) && !d.logs_pruned
      if (prunable && (i >= 10 || Date.parse(d.created_at) < since)) {
        d.logs_pruned = true
        events.delete(d.id)
        buildLogs.delete(d.id)
      }
    })
  }
}

/** ?faildeps=N (mock switch): N failed deployments of web, all newer than the live one. */
export function addFailedRun(n: number) {
  for (let i = 0; i < n; i++)
    addDep({ service_id: 'svc_web', environment_id: 'env_shop_prod', status: 'failed', trigger: 'push', commit_sha: 'bad0' + i.toString(16).padStart(8, '0'), commit_message: `broken build ${i + 1}`, error: 'build failed' }, 35 - i * 0.9, 1)
}
// api: live + one in progress (building)
addDep({ service_id: 'svc_api', environment_id: 'env_shop_prod', status: 'live', commit_sha: 'c0ffee12ab', commit_message: '订单接口增加幂等键' }, 60 * 26)
addDep({ service_id: 'svc_api', environment_id: 'env_shop_prod', status: 'superseded', commit_sha: 'b4d3e5f6a7', commit_message: '库存扣减改为乐观锁' }, 60 * 50)
export const activeApiDep = addDep(
  {
    service_id: 'svc_api',
    environment_id: 'env_shop_prod',
    status: 'building',
    commit_sha: 'e7a1b2c3d4f5',
    commit_message: 'perf: 商品搜索加缓存，P99 从 480ms 降到 90ms',
    trigger: 'push',
    created_by: 'usr_chen',
    finished_at: undefined,
  },
  0.4,
)
// worker: failed last
addDep({ service_id: 'svc_worker', environment_id: 'env_shop_prod', status: 'superseded', trigger: 'manual' }, 60 * 30)
addDep(
  {
    service_id: 'svc_worker',
    environment_id: 'env_shop_prod',
    status: 'failed',
    trigger: 'config',
    error: '容器启动后 3 秒就退出了（退出码 1）。看一下「日志」里最后几行，通常是缺少环境变量 REDIS_URL。',
  },
  18,
)
addDep({ service_id: 'svc_pg', environment_id: 'env_shop_prod', status: 'live', trigger: 'manual' }, 60 * 24 * 12)
addDep({ service_id: 'svc_blog', environment_id: 'env_blog_prod', status: 'live', trigger: 'manual' }, 60 * 5)
// An earlier attempt with a private ghcr.io image: the panel's refusal wording (internal/panel/deploy/pullerror.go).
addDep(
  {
    service_id: 'svc_blog',
    environment_id: 'env_blog_prod',
    status: 'failed',
    trigger: 'manual',
    image: 'ghcr.io/harbor/site:1.4',
    error:
      'Could not pull ghcr.io/harbor/site:1.4 on node node_sg1: the registry ghcr.io refused access, and no registry credential was used for ghcr.io. ghcr.io needs a classic personal access token with read:packages for a private image (a GitHub App token does not work). Add one in Settings → Registry credentials (user: the GitHub username), then choose it on the service. Registry said: pull ghcr.io/harbor/site:1.4: Error response from daemon: Head "https://ghcr.io/v2/harbor/site/manifests/1.4": denied.',
  },
  60 * 6,
)
addDep(
  { service_id: 'svc_web', environment_id: 'env_shop_pr42', status: 'live', trigger: 'pr', commit_sha: '9f1c2ab7e0d4', commit_message: '结算页 v2' },
  12,
)

applyRetention()

for (const d of deployments) {
  if (d.status === 'live') {
    const s = services.find((x) => x.id === d.service_id)!
    for (let i = 0; i < s.replicas; i++) {
      instances.push({
        id: `ins_${s.slug}${i + 1}${d.environment_id.slice(-4)}`,
        org_id: 'org_harbor',
        deployment_id: d.id,
        service_id: s.id,
        environment_id: d.environment_id,
        // The blog runs on singapore-1, which is offline: the terminal explains that.
        node_id: s.id === 'svc_blog' ? 'node_sg1' : i % 2 ? 'node_tokyo2' : 'node_tokyo1',
        container_id: Math.random().toString(16).slice(2, 14),
        backend_addr: `100.64.0.${10 + i}:${32000 + i}`,
        state: 'healthy',
        weight: 1,
        created_at: d.created_at,
      })
    }
  }
}

export const sampleBuildLog = (sha: string) =>
  [
    `#0 cloning https://github.com/harbor/shop-api @ ${sha.slice(0, 7)}`,
    '#1 [internal] load build definition from Dockerfile',
    '#1 transferring dockerfile: 812B done',
    '#2 [internal] load metadata for docker.io/library/node:22-alpine',
    '#2 DONE 0.9s',
    '#3 [deps 1/4] FROM docker.io/library/node:22-alpine@sha256:4e1a…',
    '#3 CACHED',
    '#4 [deps 2/4] WORKDIR /app',
    '#5 [deps 3/4] COPY package.json pnpm-lock.yaml ./',
    '#6 [deps 4/4] RUN --mount=type=cache,target=/root/.local/share/pnpm pnpm install --frozen-lockfile',
    '#6 1.204 Lockfile is up to date, resolution step is skipped',
    '#6 3.871 Packages: +412',
    '#6 9.554 Done in 9.3s',
    '#6 DONE 10.1s',
    '#7 [build 1/2] COPY . .',
    '#8 [build 2/2] RUN pnpm build',
    '#8 0.812 > shop-api@3.8.0 build',
    '#8 0.813 > tsc -p tsconfig.build.json',
    '#8 6.002 warning: src/legacy/cart.ts uses deprecated API `Buffer()`',
    '#8 7.330 build finished in 6.5s',
    '#8 DONE 7.6s',
    '#9 exporting to image',
    '#9 exporting layers 1.3s done',
    '#9 naming to berth/svc_api:dep_… done',
  ]

/** The source image a deployment of s runs (git deployments run the image Berth built). */
export const deployImage = (d: Deployment, s: Service) => (s.source.type === 'git' ? d.image ?? `berth/${s.id}:${d.id}` : s.source.image ?? d.image ?? '')

/** Container start-up output per kind of service, as the agent streams it (redacted). */
function startupOutput(s: Service): string[] {
  if (s.source.type === 'database')
    return [
      'The files belonging to this database system will be owned by user "postgres".',
      'fixing permissions on existing directory /var/lib/postgresql/data ... ok',
      'PostgreSQL init process complete; ready for start up.',
      '2026-10-26 09:12:04.211 UTC [1] LOG:  starting PostgreSQL 17.11 on x86_64-pc-linux-musl',
      '2026-10-26 09:12:04.213 UTC [1] LOG:  listening on IPv4 address "0.0.0.0", port 5432',
      '2026-10-26 09:12:04.240 UTC [1] LOG:  database system is ready to accept connections',
    ]
  if (s.source.type === 'image' && (s.source.image ?? '').startsWith('nginx'))
    return [
      '/docker-entrypoint.sh: /docker-entrypoint.d/ is not empty, will attempt to perform configuration',
      '/docker-entrypoint.sh: Launching /docker-entrypoint.d/20-envsubst-on-templates.sh',
      '/docker-entrypoint.sh: Configuration complete; ready for start up',
      '2026/10/26 09:12:04 [notice] 1#1: nginx/1.27.5',
      '2026/10/26 09:12:04 [notice] 1#1: start worker processes',
    ]
  if (s.port === 0) return ['> shop-worker@2.3.1 start', 'connecting to redis at redis://***@redis:6379', 'worker ready, polling queue "orders"']
  return ['> shop@3.8.0 start', '> next start -p 3000', '  ▲ Next.js 16.2.0', '  - Local: http://localhost:3000', ' ✓ Ready in 412ms']
}

/** Output of a failed start and the agent's verdict: a crash for a worker, a wrong port for an app. */
function failedStart(s: Service): [string[], string] {
  if (s.port === 0)
    return [
      [
        '> shop-worker@2.3.1 start',
        'connecting to redis at redis://***@redis:6379',
        'Error: getaddrinfo ENOTFOUND redis',
        '    at GetAddrInfoReqWrap.onlookup [as oncomplete] (node:dns:120:26)',
        'npm ERR! Lifecycle script `start` failed with error: exit code 1',
      ],
      '3.1s: container is not running: exited with code 1',
    ]
  return [
    ['> shop@3.8.0 start', '> next start -p 8080', '  ▲ Next.js 16.2.0', '  - Local: http://localhost:8080', ' ✓ Ready in 398ms'],
    `2m0s: not healthy within 2m0s: GET ${s.health.path || '/'}: 502 Bad Gateway`,
  ]
}

/**
 * The run phase of a deployment log as the panel writes it: pull (image sources) or the local
 * image, each instance's start, its start-up output until the health check, then the result.
 */
export function runPhaseLog(d: Deployment, s: Service, outcome: 'live' | 'failed' | 'running'): string[] {
  const image = deployImage(d, s)
  const node = 'tokyo-1 (node_tokyo1)'
  const n = Math.max(1, s.replicas)
  const out = ['==> Deploy', `Starting ${n} instance(s) of ${image} (${s.strategy} strategy).`]
  if (s.source.type === 'git') out.push(`Using image ${image} built by Berth; nothing to pull on node ${node}.`)
  else
    out.push(
      `Pulling ${image} on node ${node}…`,
      '  1/4 layers complete, 3.2 MB of 18.6 MB downloaded',
      '  3/4 layers complete, 14.9 MB of 18.6 MB downloaded',
      '  Digest: sha256:4e1a9b2c7d0f3e5a8b6c1d2e9f0a7b3c5d8e1f4a6b9c2d5e8f1a3b6c9d2e5f8a',
      `  Status: Downloaded newer image for ${image}`,
      '  4 layers (1 already present), 18.6 MB downloaded',
      `Pulled ${image} on node ${node} in 3.6s.`,
    )
  const failed = outcome === 'failed'
  for (let i = 0; i < (failed ? 1 : n); i++) {
    const inst = `${s.slug.replace(/[^a-z0-9]/g, '').slice(0, 4)}${i + 1}k7q2m`.slice(0, 8)
    out.push(`Creating instance ${inst} on node ${node}…`, `Started container 3f9a2c41b0e${i} for instance ${inst}.`)
    if (s.port > 0) {
      const probe = s.source.type === 'database' && s.source.database_kind ? `${s.source.database_kind} probe` : s.health.path ? `HTTP ${s.health.path}` : 'TCP'
      out.push(`Waiting for instance ${inst} to pass its health check (${probe} on port ${s.port}); its output follows.`)
    }
    const [crash, verdict] = failedStart(s)
    const lines = failed ? crash : startupOutput(s)
    if (s.port > 0 || failed) out.push(...lines.map((l) => `[${inst}] ${l}`))
    if (failed) out.push(`Instance ${inst} failed its health check after ${verdict}`)
    else if (s.port > 0) out.push(`Instance ${inst} is healthy (0.${4 + i}s).`)
    else out.push(`Instance ${inst} has no port, so it is not health checked.`)
  }
  if (outcome === 'running') return out
  if (failed) return [...out, '==> Failed', d.error ?? 'The deployment failed.']
  return [...out, `All ${n} instance(s) passed their health checks.`, 'Switching traffic to the new version.', '==> Live', 'Deployment is live.']
}

/** The whole stored deployment log of a finished fixture deployment. */
export function sampleDeployLog(d: Deployment, s: Service): string {
  const lines: string[] = []
  if (s.source.type === 'git') lines.push('==> Build', 'Building on node tokyo-1 (node_tokyo1).', ...sampleBuildLog(d.commit_sha ?? 'abcdef0'))
  // A git deployment that failed in its build never reached the run phase.
  const buildFailed = d.status === 'failed' && /build|构建/i.test(d.error ?? '')
  if (buildFailed) lines.push('#8 ERROR: process "/bin/sh -c pnpm build" did not complete successfully: exit code: 1', '==> Failed', d.error ?? '')
  else if (d.status === 'cancelled') lines.push('==> Cancelled', 'Deployment cancelled. The previous version was not changed.')
  else lines.push(...runPhaseLog(d, s, d.status === 'failed' ? 'failed' : 'live'))
  return lines.join('\n') + '\n'
}

export const variables: (Variable & { environment_id: string })[] = [
  v('DATABASE_URL', 'env_shop_prod', 'a1b2', undefined, false, 60 * 24 * 3),
  v('REDIS_URL', 'env_shop_prod', '6379', undefined, false, 60 * 24 * 3),
  v('STRIPE_SECRET_KEY', 'env_shop_prod', 'x9Qe', 'svc_api', false, 60 * 50),
  v('NEXT_PUBLIC_SITE_URL', 'env_shop_prod', '.com', 'svc_web', true, 60 * 30),
  v('SENTRY_AUTH_TOKEN', 'env_shop_prod', 'f00d', 'svc_web', true, 60 * 30),
  v('SESSION_SECRET', 'env_shop_prod', 'Zk3P', 'svc_web', false, 60 * 24 * 10),
  v('LOG_LEVEL', 'env_shop_prod', 'info', undefined, false, 60 * 24 * 10),
  v('POSTGRES_USER', 'env_shop_prod', '_app', 'svc_pg', false, 60 * 24 * 12),
  v('POSTGRES_PASSWORD', 'env_shop_prod', 'q7Rk', 'svc_pg', false, 60 * 24 * 12),
  v('POSTGRES_DB', 'env_shop_prod', 'shop', 'svc_pg', false, 60 * 24 * 12),
  v('POSTGRES_URL', 'env_shop_prod', 'able', 'svc_api', false, 60 * 24 * 12),
  v('DATABASE_URL', 'env_shop_pr42', 'pr42', undefined, false, 60 * 2),
]

function v(key: string, env: string, last4: string, service_id: string | undefined, build_time: boolean, minAgo: number) {
  return {
    id: `var_${key.toLowerCase()}_${env.slice(-4)}`,
    key,
    last4,
    service_id,
    build_time,
    environment_id: env,
    org_id: 'org_harbor',
    project_id: 'prj_shop',
    updated_at: ago(minAgo),
    updated_by: 'usr_lin',
  }
}

/** Project API tokens (Cloudflare Queues REST compatibility); revoked ones are dropped. */
export const apiTokens: (ApiToken & { project_id: string })[] = [
  {
    id: 'tok_billing',
    project_id: 'prj_shop',
    name: 'billing-worker',
    environment_id: 'env_shop_prod',
    environment_name: 'production',
    permissions: ['queues:consume'],
    prefix: 'bat_k3f9q2mz',
    created_by: 'usr_chen',
    created_by_email: 'chen@harbor.dev',
    created_at: ago(60 * 24 * 12),
    expires_at: new Date(now + 78 * 86_400_000).toISOString(),
    last_used_at: ago(4),
  },
  {
    id: 'tok_old',
    project_id: 'prj_shop',
    name: 'import-script',
    environment_id: 'env_shop_prod',
    environment_name: 'production',
    permissions: ['queues:send'],
    prefix: 'bat_p7w2a9xd',
    created_by: 'usr_lin',
    created_by_email: 'lin@harbor.dev',
    created_at: ago(60 * 24 * 40),
    expires_at: ago(60 * 24 * 10),
    last_used_at: null,
  },
]

export const shareLinks: ShareLink[] = [
  shl('shl_1', 'env_shop_pr42', 'web-pr-42.harbor.preview.berth.example.com', 'usr_chen', 'chen@harbor.dev', 60 * 3, 60 * 21),
  shl('shl_2', 'env_shop_pr42', 'web-pr-42.harbor.preview.berth.example.com', 'usr_lin', 'lin@harbor.dev', 60 * 30, -60 * 6),
  { ...shl('shl_3', 'env_shop_pr42', 'web-pr-42.harbor.preview.berth.example.com', 'usr_ada', 'ada@harbor.dev', 60 * 50, 60 * 118), revoked_at: ago(60 * 26) },
]

/** A link created `createdMin` ago that expires in `expiresMin` (negative: already expired). */
function shl(id: string, env: string, host: string, by: string, email: string, createdMin: number, expiresMin: number): ShareLink {
  return {
    id,
    org_id: 'org_harbor',
    environment_id: env,
    host,
    created_by: by,
    created_by_email: email,
    created_at: ago(createdMin),
    expires_at: ago(-expiresMin),
    revoked_at: null,
  }
}

export const domains: Domain[] = [
  { ...dom('dom_web_gen', 'svc_web', 'env_shop_prod', 'web-production.harbor.berth.example.com', true, 'issued'), routing: { mode: 'wildcard', cross_region: true, remote_ingress: ['frankfurt-1'], placement_dns: false } },
  dom('dom_web_shop', 'svc_web', 'env_shop_prod', 'shop.harbor.dev', false, 'issued'),
  dom('dom_web_www', 'svc_web', 'env_shop_prod', 'www.harbor-shop.cn', false, 'waiting_dns'),
  { ...dom('dom_api_gen', 'svc_api', 'env_shop_prod', 'api-production.harbor.berth.example.com', true, 'issued'), routing: { mode: 'nearest', addresses: ['198.51.100.20'], cross_region: false, placement_dns: true } },
  dom('dom_api_custom', 'svc_api', 'env_shop_prod', 'api.harbor.dev', false, 'failed', 'DNS 记录还没指向入口节点（解析到 203.0.113.9，应为 198.51.100.20）'),
  dom('dom_web_pr42', 'svc_web', 'env_shop_pr42', 'web-pr-42.harbor.preview.berth.example.com', true, 'issued'),
  dom('dom_blog_gen', 'svc_blog', 'env_blog_prod', 'site-production.harbor.berth.example.com', true, 'issued'),
]

function dom(id: string, svc: string, env: string, hostname: string, generated: boolean, cert: Domain['cert_status'], err?: string): Domain {
  const d: Domain = {
    id,
    org_id: 'org_harbor',
    service_id: svc,
    environment_id: env,
    hostname,
    generated,
    cert_status: cert,
    cert_error: err,
    created_at: ago(60 * 24 * 5),
  }
  // Custom domains: issued ones pass DNS, waiting ones have no records yet, failed ones point elsewhere.
  if (!generated) d.dns = mockDNS(hostname, cert === 'issued' ? 'valid' : cert === 'failed' ? 'invalid' : 'not_found')
  d.state = mockDomainState(d)
  return d
}

export const nodes: BerthNode[] = [
  {
    id: 'node_tokyo1',
    name: 'tokyo-1',
    region: 'hk',
    status: 'online',
    ingress: true,
    worker: true,
    arch: 'amd64',
    builder: false,
    cordoned: false,
    backend_ip: '100.64.0.1',
    public_ip: '198.51.100.20',
    mesh_relayed: false,
    runsc: true,
    version: '0.4.2',
    container_engine: 'docker',
    engine_version: '29.5.2',
    tailscale_version: '1.104.7',
    cpu_milli: 8000,
    memory_mb: 16384,
    last_seen: ago(0.1),
    created_at: ago(60 * 24 * 90),
    control: { path: 'mesh', remote_addr: '100.64.0.1:51822', dial_addr: '100.64.0.1:7001' },
    s3_gateway: { connections: 6, environments: 2, dial_failures: 0, members_down: 0 },
    edge_cache: {
      enabled: true, hits: 18420, misses: 2310, stale: 96, revalidated: 41, bypass: 5120,
      memory_bytes: 83_886_080, disk_bytes: 402_653_184, entries: 1934, evictions: 12,
      hosts: [{ host: 'shop.example.com', hits: 17000, misses: 1800 }, { host: 'web-pr-42.harbor.preview.example.com', hits: 1420, misses: 510 }],
    },
  },
  {
    id: 'node_tokyo2',
    name: 'tokyo-2',
    region: 'us-west',
    status: 'online',
    ingress: false,
    worker: true,
    arch: 'amd64',
    builder: false,
    cordoned: false,
    backend_ip: '100.64.0.2',
    mesh_relayed: false,
    runsc: true,
    version: '0.4.2',
    container_engine: 'docker',
    engine_version: '29.5.2',
    tailscale_version: '1.104.7',
    cpu_milli: 4000,
    memory_mb: 8192,
    last_seen: ago(0.2),
    created_at: ago(60 * 24 * 40),
    control: { path: 'mesh', remote_addr: '100.64.0.2:40112', dial_addr: '100.64.0.1:7001' },
    s3_gateway: { connections: 3, environments: 1, dial_failures: 41, members_down: 1 },
  },
  {
    id: 'node_home',
    name: 'home-nas',
    status: 'online',
    ingress: false,
    worker: false,
    arch: 'arm64',
    builder: true,
    cordoned: false,
    backend_ip: '100.64.0.7',
    mesh_relayed: true,
    runsc: false,
    warnings: [
      'Container network isolation is not enforced: containers on this node can reach mesh and host addresses. Reason: iptables: permission denied (the agent is not running as root)',
      'Mesh traffic is relayed through DERP (direct UDP between nodes is blocked): it works, with extra latency through the control node. Open UDP 41641 between nodes.',
      'gVisor (runsc) is not installed: user containers run with the default runc runtime.',
    ],
    version: '0.4.1',
    container_engine: 'podman',
    engine_version: '6.1.3',
    cpu_milli: 4000,
    memory_mb: 32768,
    last_seen: ago(0.3),
    created_at: ago(60 * 24 * 10),
    control: {
      path: 'public',
      remote_addr: '203.0.113.77:60214',
      dial_addr: '198.51.100.20:7001',
      switch_error: 'tcp 100.64.0.1:7001: timed out (no mesh route, or the ACL denies it)',
    },
  },
  {
    id: 'node_sg1',
    name: 'singapore-1',
    status: 'offline',
    ingress: true,
    worker: true,
    arch: 'amd64',
    builder: false,
    cordoned: true,
    backend_ip: '100.64.0.9',
    public_ip: '203.0.113.44',
    mesh_relayed: false,
    runsc: true,
    version: '0.4.0',
    container_engine: 'docker',
    engine_version: '28.3.0',
    cpu_milli: 2000,
    memory_mb: 4096,
    last_seen: ago(60 * 5),
    created_at: ago(60 * 24 * 15),
  },
]

export const audit: AuditEntry[] = [
  ['usr_chen', 'deployment.create', 'deployment:dep_api_now', 0.5],
  ['usr_lin', 'variable.set', 'variable:var_stripe', 50, '{"environment_id":"env_shop_prod","key":"STRIPE_SECRET_KEY","service_id":""}'],
  ['usr_ada', 'domain.create', 'domain:dom_web_www', 60 * 3],
  ['usr_lin', 'member.add', 'user:usr_wu', 60 * 24 * 8, '{"role":"viewer"}'],
  ['usr_chen', 'deployment.rollback', 'deployment:dep_web_r', 60 * 24 * 2],
  ['usr_lin', 'member.role', 'user:usr_wu', 60 * 24 * 10, '{"role":"member"}'],
  ['usr_lin', 'service.create', 'service:svc_worker', 60 * 24 * 12],
  ['usr_lin', 'project.create', 'project:prj_internal', 60 * 24 * 6],
  ['usr_ada', 'variable.copy', 'environment:env_shop_pr42', 60 * 2, '{"keys":["DATABASE_URL"]}'],
  ['usr_lin', 'org.update', 'org:org_harbor', 60 * 24 * 20],
].map(([actor, action, target, min, meta], i) => ({
  id: `aud_${i}`,
  org_id: 'org_harbor',
  actor_id: actor as string,
  action: action as string,
  target: target as string,
  meta: meta as string | undefined,
  at: ago(min as number),
}))
audit.sort((a, b) => b.at.localeCompare(a.at))

// Repositories of the org's GitHub App installations (two accounts).
const repo = (id: number, full: string, branch: string, priv: boolean, inst: number): GitHubRepo => ({
  id,
  full_name: full,
  clone_url: `https://github.com/${full}.git`,
  html_url: `https://github.com/${full}`,
  default_branch: branch,
  private: priv,
  installation_id: inst,
})
export const githubRepos: GitHubRepo[] = [
  repo(7001, 'harbor/shop-web', 'main', false, 51),
  repo(7002, 'harbor/shop-api', 'main', true, 51),
  repo(7003, 'harbor/shop-admin', 'main', true, 51),
  repo(7004, 'harbor/blog', 'master', false, 51),
  repo(7005, 'harbor/infra', 'main', true, 51),
  repo(7006, 'harbor/design-tokens', 'trunk', false, 51),
  repo(7007, 'harbor/mobile-app', 'develop', true, 51),
  repo(7101, 'linxz/notes', 'main', false, 52),
  repo(7102, 'linxz/side-project', 'main', true, 52),
]

// ---------- P2 ----------
const text = (zh: string, en: string) => ({ zh, en })
export const registryCredentials: RegistryCredential[] = []

export const templates: Template[] = [
  {
    id: 'evumi',
    name: 'Evumi',
    icon: 'evumi',
    category: 'analytics',
    source: 'builtin',
    website: 'https://github.com/evumi/evumi',
    description: text('注重隐私的网站分析，每个团队一个 DuckDB 数据库，存放在 analytics 卷或 Cloudflare R2。', 'Privacy-friendly web analytics with per-team DuckDB databases in a volume or Cloudflare R2.'),
    services: ['analytics', 'app'],
    database: { name: 'evumi-redis', kind: 'redis', link_to: ['app', 'analytics'] },
    duckdb: { service: 'analytics', mount_path: '/data/analytics', r2: { bucket: 'R2_BUCKET', endpoint: 'R2_ENDPOINT', region: 'R2_REGION', prefix: 'R2_PREFIX', access_key_id: 'R2_ACCESS_KEY_ID', secret_access_key: 'R2_SECRET_ACCESS_KEY' } },
    variables: [
      { key: 'APP_URL', description: text('Evumi 的公开地址。', 'Public URL of Evumi.'), required: true },
      { key: 'BETTER_AUTH_SECRET', description: text('用于签名登录会话的密钥。', 'Secret used to sign login sessions.'), generate: 'secret', required: false },
      { key: 'R2_BUCKET', description: text('可选，存放 DuckDB 数据库的 R2 bucket。', 'Optional R2 bucket for the DuckDB databases.'), required: false },
    ],
  },
  {
    id: 'vaultwarden',
    name: 'Vaultwarden',
    icon: 'vaultwarden',
    category: 'security',
    source: 'builtin',
    website: 'https://github.com/dani-garcia/vaultwarden',
    description: text('兼容 Bitwarden 客户端的轻量密码管理服务。', 'Lightweight password manager compatible with Bitwarden clients.'),
    services: ['vaultwarden'],
    variables: [
      { key: 'DOMAIN', description: text('公开地址，留空自动使用 Berth 分配的公网地址。', 'Public URL; leave empty to use the URL assigned by Berth.'), default: '', required: false },
      { key: 'ADMIN_TOKEN', description: text('进入 /admin 管理页的令牌，留空关闭。', 'Token for the /admin page; leave empty to disable it.'), default: '', required: false },
      { key: 'SIGNUPS_ALLOWED', description: text('是否允许任何人注册。', 'Whether anyone may sign up.'), default: 'false', required: false },
    ],
  },
  {
    id: 'vaults3',
    name: 'VaultS3',
    icon: 'vaults3',
    category: 'files',
    source: 'builtin',
    website: 'https://github.com/Kodiqa-Solutions/VaultS3',
    description: text(
      '轻量的 S3 兼容对象存储，自带网页控制台（/dashboard/）。S3 客户端以服务地址为 endpoint，使用路径风格（path-style）访问。部署在数据库以外的服务器上时，也可以作为 Berth 数据库备份的存储。',
      "Lightweight S3-compatible object storage with a web dashboard at /dashboard/. Point S3 clients at the service URL with path-style addressing. On a server other than your databases' it can also hold Berth's database backups.",
    ),
    services: ['vaults3'],
    variables: [
      { key: 'VAULTS3_ACCESS_KEY', description: text('管理员 Access Key，即控制台和 S3 客户端的用户名。', 'Admin access key, the user name for the dashboard and S3 clients.'), default: 'vaults3-admin', required: false },
      {
        key: 'VAULTS3_SECRET_KEY',
        description: text(
          '管理员 Secret Key，即控制台密码。成员和所有者可在 Berth 变量页查看自动生成的值并登录。',
          'Admin secret key, the dashboard password. Members and owners can reveal the generated value on the Berth variables page to sign in.',
        ),
        generate: 'password',
        required: false,
      },
      { key: 'VAULTS3_DEFAULT_BUCKETS', description: text('启动时自动创建的存储桶，逗号分隔（可选），例如 uploads,backups。', 'Buckets to create on start, comma-separated (optional), e.g. uploads,backups.'), default: '', required: false },
    ],
  },
  {
    id: 'uptime-kuma',
    name: 'Uptime Kuma',
    icon: 'uptime-kuma',
    category: 'monitoring',
    source: 'builtin',
    website: 'https://uptime.kuma.pet',
    description: text('好看的自托管可用性监控，支持多种告警方式。', 'A fancy self-hosted uptime monitor with many alert channels.'),
    services: ['uptime-kuma'],
    variables: [],
  },
  {
    id: 'memos',
    name: 'Memos',
    icon: 'memos',
    category: 'productivity',
    source: 'builtin',
    website: 'https://usememos.com',
    description: text('轻量的随手记笔记服务，数据保存在卷中的 SQLite 里。', 'Lightweight note-taking service for quick thoughts, stored in SQLite on a volume.'),
    services: ['memos'],
    variables: [],
  },
  {
    id: 'otel-lgtm',
    name: 'Grafana LGTM (OTel)',
    icon: 'grafana',
    category: 'monitoring',
    source: 'builtin',
    website: 'https://github.com/grafana/docker-otel-lgtm',
    description: text('一体化自托管 OpenTelemetry 观测栈（Grafana、Tempo 链路、Prometheus 指标、Loki 日志）。', 'All-in-one self-hosted OpenTelemetry stack (Grafana UI, Tempo traces, Prometheus metrics, Loki logs).'),
    services: ['otel-lgtm'],
    variables: [
      { key: 'GF_SECURITY_ADMIN_USER', description: text('Grafana 管理员用户名。', 'Grafana administrator username.'), default: 'admin', required: false },
      { key: 'GF_SECURITY_ADMIN_PASSWORD', description: text('Grafana 管理员密码。', 'Grafana administrator password.'), generate: 'password', required: false },
    ],
  },
  {
    id: 'jaeger',
    name: 'Jaeger (OTel)',
    icon: 'jaeger',
    category: 'monitoring',
    source: 'builtin',
    website: 'https://www.jaegertracing.io/',
    description: text('基于 OpenTelemetry Collector 构建的 Jaeger v2 一体化自托管链路追踪后端。', 'Self-hosted Jaeger v2 all-in-one distributed tracing backend built on OpenTelemetry Collector.'),
    services: ['jaeger'],
    variables: [],
  },
  {
    id: 'victoriatraces',
    name: 'VictoriaTraces',
    icon: 'victoriatraces',
    category: 'monitoring',
    source: 'builtin',
    website: 'https://docs.victoriametrics.com/victoriatraces/',
    description: text('VictoriaMetrics 开源的轻量高性能分布式链路追踪数据库。', 'High-performance, low-memory self-hosted distributed tracing database by VictoriaMetrics.'),
    services: ['victoriatraces'],
    variables: [
      { key: 'RETENTION_PERIOD', description: text('Trace 数据保留周期（例如 7d、30d）。', 'Trace retention period (e.g. 7d, 30d).'), default: '7d', required: false },
    ],
  },
  {
    id: 'blog',
    kind: 'git',
    name: 'Blog',
    icon: 'blog',
    category: 'cms',
    source: 'builtin',
    repo: 'https://github.com/evumi/berth-template-blog',
    branch: 'main',
    description: text('基于 Worker 与 D2 的个人博客，内置文章发布与后台管理。', 'A personal blog on a Worker and D2, with posts and an admin area.'),
    services: [],
    database: { name: 'd2', kind: 'libsql', link_to: ['worker'] },
    variables: [
      { key: 'ADMIN_EMAILS', description: text('可以登录后台的邮箱，多个用逗号分隔。', 'Emails allowed to sign in to the admin area, comma separated.'), required: true },
      { key: 'BETTER_AUTH_SECRET', description: text('登录会话的签名密钥，由面板生成。', 'Signing secret for login sessions, generated by the panel.'), generate: 'secret', required: false },
      { key: 'SITE_NAME', description: text('博客的站点名称。', 'Name of the blog shown in the header.'), default: 'My blog', required: false },
    ],
  },
  {
    id: 'imagegen',
    kind: 'git',
    name: 'Image generation',
    icon: 'imagegen',
    category: 'ai',
    source: 'builtin',
    repo: 'https://github.com/evumi/berth-template-imagegen',
    branch: 'main',
    description: text('基于 Worker 的 AI 生图服务，提供每日免费额度，数据存放在 D2。', 'An AI image generator on a Worker, with a free daily quota and data kept in D2.'),
    services: [],
    database: { name: 'd2', kind: 'libsql', link_to: ['worker'] },
    variables: [
      { key: 'AGNES_API_KEY', description: text('生图服务的 API 密钥。', 'API key for the image generation service.'), required: true },
      { key: 'BETTER_AUTH_SECRET', description: text('登录会话的签名密钥，由面板生成。', 'Signing secret for login sessions, generated by the panel.'), generate: 'secret', required: false },
      { key: 'FREE_DAILY_QUOTA', description: text('每位用户每天的免费生图次数。', 'Free images per user per day.'), default: '5', required: false },
    ],
  },
]

export const links: Record<string, string[]> = { svc_pg: ['svc_api'] }
export const backupHours: Record<string, number> = { svc_pg: 3 }
export const backupSchedules: Record<string, import('@/lib/types').BackupSchedule> = {}

/** Database external access (production only), as stored by the panel. */
export interface ExternalRow {
  tls?: boolean
  enabled: boolean
  requested_port: number
  port: number
  allow_cidrs: string[]
  node_id: string
  /** A port the old container still publishes (closed, reserved) until it is replaced. */
  closing_ports?: number[]
  /** TLS certificate issuer: "self_signed" (default) or "platform". */
  tls_issuer?: 'self_signed' | 'platform'
  /** Host for platform-issued certificate. */
  host?: string
  /** Host source for platform certificate. */
  host_source?: 'platform' | ''
  /** Platform-issued certificate hostnames. */
  tls_hosts?: string[]
  /** Legacy plaintext ports that should be replaced. */
  legacy_plaintext_ports?: number[]
}
export const externalAccess: Record<string, ExternalRow> = {
  svc_pg: { enabled: true, requested_port: 0, port: 23817, allow_cidrs: ['203.0.113.0/24', '2001:db8:42::/48'], node_id: 'node_tokyo1' },
}

const bk = (id: string, minAgo: number, status: Backup['status'], size: number, trigger = 'scheduled', error?: string): Backup => {
  const at = ago(minAgo)
  return {
    id,
    service_id: 'svc_pg',
    environment_id: 'env_shop_prod',
    status,
    trigger,
    object_key: status === 'failed' ? '' : `berth/org_harbor/svc_pg/${at.replace(/\.\d+Z$/, 'Z')}.sql.gz`,
    size_bytes: size,
    error,
    at,
    finished_at: status === 'running' ? undefined : ago(minAgo - 2),
  }
}
export const backups: Backup[] = [
  bk('bak_5', 60 * 7, 'succeeded', 48_211_904),
  bk('bak_4', 60 * 20, 'succeeded', 47_993_120, 'manual'),
  bk('bak_3', 60 * 31, 'failed', 0, 'scheduled', 'pg_dump exited with status 1: connection to server was lost'),
  bk('bak_2', 60 * 55, 'succeeded', 47_105_536),
  bk('bak_1', 60 * 24 * 16, 'expired', 46_022_656),
]

export let backupTarget: BackupTarget | null = {
  endpoint: 'https://s3.ap-northeast-1.amazonaws.com',
  region: 'ap-northeast-1',
  bucket: 'harbor-backups',
  prefix: 'berth',
  access_key: 'AKIAIOSFODNN7EXAMPLE',
  secret_key_last4: 'kL9q',
  retention_days: 14,
  updated_at: ago(60 * 24 * 5),
}
export function setBackupTarget(t: BackupTarget | null) {
  backupTarget = t
}

export const notifications: NotificationSettings = {
  language: 'zh',
  items: [
    { id: 'nch_slack', kind: 'slack', secret_last4: 'Xy7Q', events: ['deployment.failed', 'container.crash_loop', 'backup.failed'], created_at: ago(60 * 24 * 9), updated_at: ago(60 * 24 * 9) },
    { id: 'nch_mail', kind: 'email', target: 'ops@harbor.dev', events: ['node.offline', 'certificate.expiring', 'certificate.failed', 'uptime.down', 'service.health_failing'], created_at: ago(60 * 24 * 7), updated_at: ago(60 * 24 * 7) },
    { id: 'nch_hook', kind: 'webhook', secret_last4: 'e91c', events: [], created_at: ago(60 * 24 * 2), updated_at: ago(60 * 24 * 2) },
    { id: 'nch_feishu', kind: 'feishu', secret_last4: 'b7Kd', events: ['deployment.failed', 'service.http_errors', 'uptime.down'], created_at: ago(60 * 24), updated_at: ago(60 * 24) },
    { id: 'nch_tg', kind: 'telegram', target: '5730421986', secret_last4: 'Wq3Z', format: 'widget', events: ['deployment.failed', 'deployment.live', 'service.cpu_high'], created_at: ago(60 * 5), updated_at: ago(60 * 5) },
  ],
}

// ---------- config (one JSON document per environment) ----------

export type ConfigRow = {
  version: number
  document: Record<string, unknown>
  action: 'update' | 'rollback' | 'snapshot'
  source_version: number
  created_at: string
  created_by: string
}

const shopConfigV1 = {
  site: { name: 'Harbor Shop', support_email: 'help@harbor.example.com' },
  features: { checkout_v2: false, wishlist: true },
}
const shopConfigV2 = { ...shopConfigV1, features: { checkout_v2: true, wishlist: true } }
const shopConfigV3 = {
  ...shopConfigV2,
  limits: { cart_items: 50, upload_mb: 10 },
  banner: { enabled: true, text: '双十一满 300 减 50', until: '2026-11-12T00:00:00Z' },
}
const shopConfigV4 = { ...shopConfigV3, stripe_secret_key: 'sk_live_DEMO_PLACEHOLDER_NOT_A_KEY', regions: ['cn-east', 'cn-north', 'ap-southeast'] }

/** Versions per environment, oldest first; the last one is current. */
export const configVersions: Record<string, ConfigRow[]> = {
  env_shop_prod: [
    { version: 1, document: shopConfigV1, action: 'update', source_version: 0, created_at: ago(60 * 24 * 9), created_by: 'usr_lin' },
    { version: 2, document: shopConfigV2, action: 'update', source_version: 0, created_at: ago(60 * 24 * 6), created_by: 'usr_chen' },
    { version: 3, document: shopConfigV3, action: 'update', source_version: 0, created_at: ago(60 * 26), created_by: 'usr_lin' },
    { version: 4, document: shopConfigV4, action: 'update', source_version: 0, created_at: ago(60 * 3), created_by: 'usr_chen' },
  ],
  env_shop_pr42: [{ version: 1, document: shopConfigV3, action: 'snapshot', source_version: 0, created_at: ago(60 * 20), created_by: '' }],
}

export const configTokens: Record<string, { created_at: string; previous_valid_until?: string }> = {
  env_shop_prod: { created_at: ago(60 * 24 * 9) },
  env_shop_pr42: { created_at: ago(60 * 20) },
  env_shop_pr38: { created_at: ago(60 * 24 * 4) },
}

// Self-update (docs/API.md "Updates"): the panel runs v0.4.2, v0.5.0 is out and signed.
export const updateStatus: UpdateStatus = {
  current: 'v0.4.2',
  dev: false,
  latest: 'v0.5.0',
  available: true,
  publishing: false,
  signed: true,
  notes: [
    '## What’s new',
    '',
    '- **Self-update**: the panel checks for new versions and upgrades itself and the node agents.',
    '- Preview environments wake up 2× faster.',
    '- `berth-agent` reports its architecture in Hello.',
    '',
    '## Fixes',
    '',
    '* Fixed a crash when a compose file had an empty `ports:` list (#412)',
    '* Database backups to S3 retry on 503 — see [the docs](https://example.com/docs/backups).',
    '',
    '<script>alert("not html")</script>',
    '',
    '```ts',
    'const example: string = "<script>literal</script>"',
    '```',
    '```sql',
    'SELECT name FROM services WHERE active = true;',
    '```',
    '```unknown',
    'literal <b>code</b>',
    '```',
    '',
    '**Full Changelog**: https://github.com/evumi/berth/compare/v0.4.2...v0.5.0',
  ].join('\n'),
  release_url: 'https://github.com/evumi/berth/releases/tag/v0.5.0',
  published_at: ago(60 * 26),
  checked_at: ago(42),
  next_check_at: new Date(now + 318 * 60_000).toISOString(),
  error: '',
  error_code: '',
  settings: {
    release_base_url: 'https://releases.evumi.dev/berth',
    auto_upgrade: false,
    window_start: '03:00',
    window_end: '05:00',
    prerelease: false,
  },
  restart: 'systemd',
  upgrade: { state: 'idle' },
  last_result: { from: 'v0.4.1', to: 'v0.4.2', ok: true, rolled_back: false, at: ago(60 * 24 * 12) },
  nodes: [
    { id: 'node_tokyo1', name: 'tokyo-1', ingress: true, status: 'online', version: 'v0.4.2', update: 'current' },
    { id: 'node_tokyo2', name: 'tokyo-2', ingress: false, status: 'online', version: 'v0.4.2', update: 'current' },
    { id: 'node_home', name: 'home-nas', ingress: false, status: 'online', version: 'v0.4.1', update: 'pending' },
    {
      id: 'node_old',
      name: 'legacy-box',
      ingress: false,
      status: 'online',
      version: 'v0.3.9',
      update: 'manual',
      manual_command:
        "A=$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/'); curl -fsSLo /tmp/berth-agent https://panel.harbor.dev/downloads/berth-agent-linux-$A && sudo install -m 0755 /tmp/berth-agent /usr/local/bin/berth-agent && sudo systemctl restart berth-agent",
    },
    { id: 'node_sg1', name: 'singapore-1', ingress: true, status: 'offline', version: 'v0.4.0', update: 'offline' },
  ],
}

// ---------- capabilities and KV ----------

export interface CapState {
  cron: boolean
  kv: boolean
  queues: boolean
  alarms: boolean
  valkey: {
    status: 'none' | 'provisioning' | 'ready' | 'failed' | 'deleting'
    error: string
    memory_limit_mb: number
    used_bytes: number
    node_id: string
    updated_at: string
    members: number
    member_status: { ordinal: number; role: 'primary' | 'replica'; node_id: string; running: boolean }[]
    /** `regional`: one Valkey per region; the fields above are the home cell's. */
    mode?: 'single' | 'regional'
  }
  /** Regional mode: every region in fallback order, home first. */
  regions?: string[]
  /** When a provisioning/deleting instance settles (ms since epoch). */
  settleAt?: number
}

/** A non-home Valkey cell of a regional project. */
export interface MockCell {
  region: string
  status: 'provisioning' | 'ready' | 'failed' | 'deleting'
  error: string
  members: number
  used_bytes: number
  node_id: string
  /** GETs of the capabilities seen while provisioning: the cell is ready after a few. */
  polls: number
  updated_at: string
}

/** Non-home cells by project. */
export const valkeyCells: Record<string, MockCell[]> = {
  prj_edge: [{ region: 'sg', status: 'provisioning', error: '', members: 1, used_bytes: 0, node_id: '', polls: 0, updated_at: ago(1) }],
}

const noValkey = (): CapState['valkey'] => ({ status: 'none', error: '', memory_limit_mb: 64, used_bytes: 0, node_id: '', updated_at: ago(60 * 24 * 25), members: 1, member_status: [] })

// prj_shop: KV, queues and alarms on with a running instance; prj_blog: nothing; prj_internal: cron only.
export const capabilities: Record<string, CapState> = {
  prj_shop: {
    cron: false,
    kv: true,
    queues: true,
    alarms: true,
    valkey: { status: 'ready', error: '', memory_limit_mb: 64, used_bytes: 3_712_448, node_id: 'node_tokyo1', updated_at: ago(60 * 24 * 3), members: 1, member_status: [] },
  },
  prj_edge: {
    cron: false,
    kv: true,
    queues: true,
    alarms: true,
    regions: ['hk', 'sg'],
    valkey: { status: 'ready', error: '', memory_limit_mb: 64, used_bytes: 1_204_224, node_id: 'node_tokyo1', updated_at: ago(60 * 24 * 2), members: 1, member_status: [], mode: 'regional' },
  },
  prj_blog: { cron: false, kv: false, queues: false, alarms: false, valkey: noValkey() },
  prj_internal: { cron: true, kv: false, queues: false, alarms: false, valkey: noValkey() },
}
export const capsOf = (project: string): CapState =>
  (capabilities[project] ??= { cron: false, kv: false, queues: false, alarms: false, valkey: noValkey() })

export interface KvEntry {
  type: string
  /** utf8 text, or base64 when `binary`. */
  value: string
  binary?: boolean
  size?: number
  expiresAt?: number
}

const kvSeed = (): Map<string, KvEntry> => {
  const m = new Map<string, KvEntry>()
  const later = (s: number) => now + s * 1000
  m.set('config:feature-flags', { type: 'string', value: JSON.stringify({ checkout_v2: true, gift_cards: false }) })
  m.set('greeting', { type: 'string', value: '你好，Berth' })
  m.set('stats:orders:today', { type: 'string', value: '1284' })
  m.set('rate:ip:203.0.113.7', { type: 'string', value: '17', expiresAt: later(48) })
  m.set('cart:usr_8812', { type: 'hash', value: '{"sku_1001":"2","sku_2040":"1"}', size: 96 })
  m.set('queue:emails', { type: 'list', value: '["welcome:usr_8812","receipt:ord_5521"]', size: 210 })
  m.set('leaderboard:weekly', { type: 'zset', value: '[["lin",420],["chen",388]]', size: 180 })
  m.set('thumb:sku_1001', { type: 'string', value: 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==', binary: true })
  for (let i = 1; i <= 64; i++) {
    const id = (0x3a7f + i * 977).toString(16)
    m.set(`session:${id}`, { type: 'string', value: JSON.stringify({ user: `usr_${1000 + i}`, cart: i % 3 }), expiresAt: later(3600 * (i % 5 + 1) + i * 37) })
  }
  for (let i = 1; i <= 6; i++) m.set(`cache:product:${1000 + i}`, { type: 'string', value: JSON.stringify({ id: 1000 + i, name: `商品 ${i}`, price: 99 * i }), expiresAt: later(600 + i * 60) })
  return m
}

// ---------- cron (prj_shop; cron is off there unless ?cron=on) ----------

export type CronJobRow = Omit<CronJob, 'service_name' | 'next_run_at' | 'paused_reason' | 'last_run'>
/** A run; `endsAt` (ms) moves a mock run from running to its outcome, `outcome` is that outcome. */
export type CronRunRow = CronRun & { project_id: string; startsAt?: number; endsAt?: number; outcome?: Partial<CronRun> }

const cronJob = (j: Omit<CronJobRow, 'project_id' | 'created_at' | 'updated_at' | 'enabled' | 'previews' | 'environment_id'> & Partial<CronJobRow>): CronJobRow => ({
  project_id: 'prj_shop',
  enabled: true,
  previews: false,
  environment_id: '',
  created_at: ago(60 * 24 * 8),
  updated_at: ago(60 * 24 * 2),
  ...j,
})

export const cronJobs: CronJobRow[] = [
  cronJob({
    id: 'crj_cleanup',
    service_id: 'svc_api',
    name: 'cleanup',
    schedule: '0 3 * * *',
    target: { kind: 'command', command: ['node', 'scripts/cleanup.js', '--older-than', '30d'] },
    timeout_seconds: 3600,
    source: 'berth.json',
    environment_id: 'env_shop_prod',
  }),
  cronJob({
    id: 'crj_digest',
    service_id: 'svc_api',
    name: 'digest',
    schedule: '*/15 * * * *',
    target: { kind: 'http', method: 'POST', path: '/api/cron/digest' },
    timeout_seconds: 30,
    previews: true,
    source: 'berth.json',
    environment_id: 'env_shop_prod',
  }),
  cronJob({
    id: 'crj_sitemap',
    service_id: 'svc_web',
    name: 'api-cron-sitemap',
    schedule: '0 */6 * * *',
    target: { kind: 'http', method: 'GET', path: '/api/cron/sitemap' },
    timeout_seconds: 30,
    source: 'vercel.json',
    environment_id: 'env_shop_prod',
  }),
  cronJob({
    id: 'crj_report',
    service_id: 'svc_worker',
    name: 'weekly-report',
    schedule: '0 8 * * 1',
    target: { kind: 'command', command: ['node', 'dist/report.js', '--weekly', '--to', 'ops@harbor.dev'] },
    timeout_seconds: 1800,
    source: 'ui',
  }),
  cronJob({
    id: 'crj_smoke',
    service_id: 'svc_web',
    name: 'smoke-test',
    schedule: '0 * * * *',
    target: { kind: 'http', method: 'GET', path: '/healthz?deep=1' },
    timeout_seconds: 10,
    previews: true,
    source: 'ui',
  }),
  cronJob({
    id: 'crj_warm',
    service_id: 'svc_web',
    name: 'warm-cache',
    schedule: '*/5 * * * *',
    target: { kind: 'http', method: 'POST', path: '/internal/warm-cache' },
    timeout_seconds: 60,
    enabled: false,
    source: 'ui',
  }),
]

const minAgo = (m: number) => now - m * 60_000
function cronRun(job: CronJobRow, env: string, i: number, startedMin: number, r: Partial<CronRun>): CronRunRow {
  const start = minAgo(startedMin)
  const dur = r.duration_ms ?? 0
  return {
    id: `crr_${job.id.slice(4)}_${env.slice(9)}_${i}`,
    project_id: job.project_id,
    job_id: job.id,
    job_name: job.name,
    service_id: job.service_id,
    environment_id: env,
    trigger: 'schedule',
    status: 'succeeded',
    scheduled_at: new Date(Math.floor(start / 60_000) * 60_000).toISOString(),
    started_at: new Date(start).toISOString(),
    finished_at: r.status === 'running' || r.status === 'queued' || r.status === 'skipped' ? undefined : new Date(start + dur).toISOString(),
    node_id: 'node_tokyo1',
    error: '',
    ...r,
  }
}

const J = (id: string) => cronJobs.find((j) => j.id === id)!
export const cronRuns: CronRunRow[] = [
  // cleanup: daily, one failure two days ago.
  ...[0, 1, 2, 3, 4, 5].map((d) =>
    cronRun(J('crj_cleanup'), 'env_shop_prod', d, 60 * 24 * d + 60 * 5, d === 2 ? { status: 'failed', exit_code: 1, duration_ms: 4_210, error: 'exited with code 1' } : { exit_code: 0, duration_ms: 38_000 + d * 1_700 }),
  ),
  // digest: one running now, then a skipped slot, a timeout, a cancel and successes.
  cronRun(J('crj_digest'), 'env_shop_prod', 0, 0.4, { status: 'running', duration_ms: null }),
  cronRun(J('crj_digest'), 'env_shop_prod', 1, 15, { status: 'skipped', started_at: undefined, error: 'the previous run was still running' }),
  cronRun(J('crj_digest'), 'env_shop_prod', 2, 30, { http_status: 200, duration_ms: 812 }),
  cronRun(J('crj_digest'), 'env_shop_prod', 3, 45, { status: 'timed_out', duration_ms: 30_000, error: 'no response within 30s' }),
  cronRun(J('crj_digest'), 'env_shop_prod', 4, 60, { status: 'cancelled', duration_ms: 3_100, trigger: 'manual', triggered_by: 'usr_chen', error: 'cancelled by a member' }),
  cronRun(J('crj_digest'), 'env_shop_prod', 5, 75, { http_status: 200, duration_ms: 640, trigger: 'catchup' }),
  // sitemap (vercel.json): a 500, then fine.
  cronRun(J('crj_sitemap'), 'env_shop_prod', 0, 60 * 2, { http_status: 200, duration_ms: 1_920 }),
  cronRun(J('crj_sitemap'), 'env_shop_prod', 1, 60 * 8, { status: 'failed', http_status: 500, duration_ms: 230, error: 'HTTP 500' }),
  // smoke-test: production and the preview.
  cronRun(J('crj_smoke'), 'env_shop_prod', 0, 22, { http_status: 200, duration_ms: 95 }),
  cronRun(J('crj_smoke'), 'env_shop_pr42', 0, 22, { http_status: 200, duration_ms: 120 }),
  // warm-cache: disabled since a queued run was cancelled.
  cronRun(J('crj_warm'), 'env_shop_prod', 0, 60 * 26, { status: 'cancelled', started_at: undefined, error: 'cancelled before it started', trigger: 'manual', triggered_by: 'usr_lin' }),
]

export function cronLogFor(r: CronRunRow): string {
  const job = J(r.job_id) ?? cronJobs.find((j) => j.id === r.job_id)
  if (r.status === 'skipped') return ''
  if (job?.target.kind === 'http') {
    const t = job.target
    const lines = [`==> ${t.method} ${t.path} on instance ${'a1b2c3d4'}`]
    if (r.http_status) lines.push(`<== HTTP ${r.http_status} in ${r.duration_ms ?? 0} ms`, r.http_status >= 400 ? '{"error":"sitemap generator crashed"}' : '{"ok":true,"sent":42}')
    if (r.status === 'timed_out') lines.push('no response within 30s; the request was abandoned')
    if (r.status === 'running') lines.push('waiting for the response…')
    return lines.join('\n') + '\n'
  }
  const lines = [
    `==> Running ${JSON.stringify(job?.target.kind === 'command' ? job.target.command : [])} on node tokyo-1`,
    'Connecting to postgres://app:***@main-db:5432/shop',
    'DATABASE_URL=***',
    'Deleted 1,284 expired sessions',
    'Deleted 312 abandoned carts older than 30 days',
  ]
  if (r.status === 'failed') lines.push('Error: connect ECONNREFUSED 10.0.3.7:5432', '    at TCPConnectWrap.afterConnect [as oncomplete] (node:net:1611:16)', '==> Exited with code 1')
  else if (r.status === 'succeeded') lines.push(`==> Exited with code 0 after ${Math.round((r.duration_ms ?? 0) / 1000)}s`)
  return lines.join('\n') + '\n'
}

const edgeKv = (region: string): Map<string, KvEntry> => {
  const m = new Map<string, KvEntry>()
  m.set('greeting', { type: 'string', value: `hello from ${region}` })
  m.set(`edge:${region}:cache:home`, { type: 'string', value: '<html>…</html>', expiresAt: now + 600_000 })
  for (let i = 1; i <= (region === 'hk' ? 9 : 4); i++) m.set(`session:${region}:${i}`, { type: 'string', value: JSON.stringify({ user: `usr_${i}`, region }), expiresAt: now + 3600_000 * i })
  return m
}

export const kvData: Record<string, Map<string, KvEntry>> = {
  env_shop_prod: kvSeed(),
  // Regional project: the home cell's data is under the environment, other cells' under `<env>@<region>`.
  env_edge_prod: edgeKv('hk'),
  'env_edge_prod@sg': edgeKv('sg'),
  // Previews share one capability scope per project (see capabilityScope), not one per PR.
  env_resources_prj_shop: new Map([
    ['greeting', { type: 'string', value: 'hello from PR #42' }],
    ['session:pr42a', { type: 'string', value: '{"user":"usr_test"}', expiresAt: now + 1800_000 }],
  ]),
}

// ---------- queues and alarms ----------
// One state per (environment, queue) and one alarm state per environment. Production and PR #42
// have data; other previews of prj_shop start from production's definitions (see queueEnv).

export interface MockMessage {
  id: string
  attempts: number
  published_at: string
  state: 'ready' | 'in_flight' | 'delayed' | 'dead'
  body: unknown
  content_type: 'json' | 'text' | 'bytes'
  last_status?: number
  last_error?: string
  reason?: string
  dead_at?: string
  key?: string
  scheduled_time?: string
}

export type MockDead = MockMessage & { dead_at: string; size: number }

export interface MockDelivery {
  message_id: string
  attempt: number
  source: 'queue' | 'alarm'
  result: 'ok' | 'failed' | 'retry' | 'dead' | 'ack' | 'expired'
  status: number
  duration_ms: number
  error?: string
  at: string
  node_id: string
}

export interface MockQueueState {
  name: string
  mode: 'push' | 'pull'
  consumer_service_id: string
  path: string
  max_batch_size: number
  max_batch_timeout: number
  concurrency: number
  max_attempts: number
  timeout_seconds: number
  retention_seconds: number
  route_to_consumers?: boolean
  created_at: string
  updated_at: string
  ready: number
  in_flight: number
  delayed: number
  delivered_1h: number
  failed_1h: number
  series: { minute: string; published: number; delivered: number; failed: number }[]
  deliveries: MockDelivery[]
  /** Dead letters, newest first. */
  dlq: MockDead[]
  /** Messages sent from the panel, readable by id. */
  messages: Map<string, MockMessage>
}

export interface MockAlarmState {
  target: { consumer_service_id: string; path: string; timeout_seconds: number; updated_at: string } | null
  pending: { key: string; id: string; scheduled_time: string; data: unknown }[]
  dead: MockDead[]
  deliveries: MockDelivery[]
  delivered_1h: number
  failed_1h: number
}

let qseq = 0x5a1f
export const msgId = () => `msg_${(qseq++).toString(36)}${((qseq * 2654435761) >>> 0).toString(36)}`

/** A deterministic 60-minute series that looks like real traffic. */
function qseries(scale: number, failEvery: number, seed: number): MockQueueState['series'] {
  const start = Math.floor(now / 60_000) * 60_000 - 59 * 60_000
  return Array.from({ length: 60 }, (_, i) => {
    const wave = Math.sin((i + seed) / 7) * 0.45 + Math.sin((i * 3 + seed) / 11) * 0.2 + 1
    const published = Math.max(0, Math.round(scale * wave))
    const failed = failEvery && (i + seed) % failEvery === 0 ? Math.max(1, Math.round(published * 0.3)) : 0
    return { minute: new Date(start + i * 60_000).toISOString(), published, delivered: Math.max(0, published - failed), failed }
  })
}

function qdeliveries(kind: 'push' | 'pull' | 'alarm', n: number, seed: number): MockDelivery[] {
  const out: MockDelivery[] = []
  for (let i = 0; i < n; i++) {
    const r = (i * 7 + seed) % 13
    const at = new Date(now - i * 37_000 - (seed % 5) * 1000).toISOString()
    const node_id = i % 3 === 0 ? 'node_sg1' : 'node_tokyo1'
    const base = { message_id: msgId(), at, node_id, source: kind === 'alarm' ? ('alarm' as const) : ('queue' as const) }
    if (kind === 'pull') {
      const result = r === 3 ? ('expired' as const) : ('ack' as const)
      out.push({ ...base, attempt: r % 4 === 0 ? 2 : 1, result, status: 0, duration_ms: 400 + r * 310 })
      continue
    }
    if (r === 4) out.push({ ...base, attempt: 2, result: 'failed', status: 500, duration_ms: 182, error: 'HTTP 500: smtp relay refused connection' })
    else if (r === 9) out.push({ ...base, attempt: 3, result: 'failed', status: 0, duration_ms: 30_000, error: 'timeout' })
    else if (r === 11) out.push({ ...base, attempt: 5, result: 'dead', status: 422, duration_ms: 64, error: 'HTTP 422: unknown template "welcome-v0"' })
    else if (r === 6 && kind === 'push') out.push({ ...base, attempt: 1, result: 'retry', status: 200, duration_ms: 51 })
    else out.push({ ...base, attempt: r === 2 ? 2 : 1, result: 'ok', status: r % 5 === 0 ? 204 : 200, duration_ms: 28 + ((r * 37) % 260) })
  }
  return out
}

function qdead(n: number, seed: number, alarm = false): MockDead[] {
  const reasons: [number, string][] = [
    [500, 'smtp relay refused connection'],
    [0, 'timeout'],
    [422, 'unknown template "welcome-v0"'],
    [0, 'connection reset'],
  ]
  return Array.from({ length: n }, (_, i) => {
    const [status, error] = reasons[(i + seed) % reasons.length]!
    const body = alarm ? { order: 5400 + i, action: 'close-unpaid' } : { to: `user${1000 + i}@example.com`, template: i % 2 ? 'receipt' : 'welcome-v0', order: 5500 + i }
    return {
      id: msgId(),
      attempts: alarm ? 7 : 5,
      published_at: ago(60 * (i + 2) + seed),
      state: 'dead' as const,
      body,
      content_type: 'json' as const,
      last_status: status || undefined,
      last_error: error,
      reason: 'max_attempts',
      dead_at: ago(15 * (i + 1) + seed),
      size: JSON.stringify(body).length,
      ...(alarm ? { key: `order:${5400 + i}:expire`, scheduled_time: ago(15 * (i + 1) + seed + 2) } : {}),
    }
  })
}

function qstate(p: Partial<MockQueueState> & Pick<MockQueueState, 'name' | 'mode'>): MockQueueState {
  return {
    consumer_service_id: '',
    path: '',
    max_batch_size: 10,
    max_batch_timeout: 5,
    concurrency: 10,
    max_attempts: 5,
    timeout_seconds: 30,
    retention_seconds: 604800,
    created_at: ago(60 * 24 * 12),
    updated_at: ago(60 * 24 * 2),
    ready: 0,
    in_flight: 0,
    delayed: 0,
    delivered_1h: 0,
    failed_1h: 0,
    series: qseries(0, 0, 0),
    deliveries: [],
    dlq: [],
    messages: new Map(),
    ...p,
  }
}

export const qstateNew = qstate

const sums = (s: MockQueueState['series']) => ({ delivered_1h: s.reduce((a, p) => a + p.delivered, 0), failed_1h: s.reduce((a, p) => a + p.failed, 0) })

function shopProdQueues(): MockQueueState[] {
  const es = qseries(14, 9, 0)
  const ts = qseries(3, 0, 5)
  const ws = qseries(40, 0, 2)
  return [
    qstate({ name: 'emails', mode: 'push', consumer_service_id: 'svc_worker', path: '/jobs/emails', ready: 12, in_flight: 3, delayed: 4, series: es, ...sums(es), deliveries: qdeliveries('push', 64, 0), dlq: qdead(3, 0) }),
    qstate({
      name: 'thumbnails',
      mode: 'push',
      consumer_service_id: 'svc_api',
      path: '/internal/thumbnails?size=640',
      max_batch_size: 1,
      max_batch_timeout: 0,
      concurrency: 4,
      max_attempts: 3,
      timeout_seconds: 120,
      retention_seconds: 86400,
      series: ts,
      ...sums(ts),
      deliveries: qdeliveries('push', 12, 3).map((d) => ({ ...d, result: 'ok' as const, status: 200, error: undefined })),
    }),
    qstate({
      name: 'webhooks-out',
      mode: 'pull',
      max_batch_size: 50,
      concurrency: 20,
      max_attempts: 8,
      timeout_seconds: 60,
      retention_seconds: 3 * 86400,
      ready: 248,
      in_flight: 10,
      delayed: 2,
      series: ws,
      ...sums(ws),
      deliveries: qdeliveries('pull', 30, 1),
      dlq: qdead(1, 2),
    }),
  ]
}

function shopPr42Queues(): MockQueueState[] {
  const es = qseries(2, 6, 4)
  const at = ago(60 * 24 * 2)
  return [
    qstate({ name: 'emails', mode: 'push', consumer_service_id: 'svc_worker', path: '/jobs/emails', ready: 1, series: es, ...sums(es), deliveries: qdeliveries('push', 9, 2), dlq: qdead(1, 1), created_at: at }),
    qstate({ name: 'thumbnails', mode: 'push', consumer_service_id: 'svc_api', path: '/internal/thumbnails?size=640', max_batch_size: 1, max_batch_timeout: 0, concurrency: 4, max_attempts: 3, timeout_seconds: 120, retention_seconds: 86400, created_at: at }),
    qstate({ name: 'webhooks-out', mode: 'pull', max_batch_size: 50, concurrency: 20, max_attempts: 8, timeout_seconds: 60, retention_seconds: 3 * 86400, ready: 7, series: qseries(1, 0, 1), deliveries: qdeliveries('pull', 4, 5), created_at: at }),
  ]
}

function pending(n: number, seed: number): MockAlarmState['pending'] {
  return Array.from({ length: n }, (_, i) => ({
    key: i % 3 === 1 ? `cart:usr_${8800 + i}:remind` : i % 3 === 2 ? `trial:org_${410 + i}:ends` : `order:${5521 + i}:expire`,
    id: msgId(),
    scheduled_time: new Date(now + (i + 1) * (17 + seed) * 60_000).toISOString(),
    data: { order: 5521 + i, action: i % 3 === 1 ? 'remind' : 'close-unpaid' },
  }))
}

function edgeQueues(): MockQueueState[] {
  const es = qseries(9, 12, 3)
  const ws = qseries(5, 0, 8)
  return [
    qstate({ name: 'orders', mode: 'push', consumer_service_id: 'svc_edge_worker', path: '/jobs/orders', ready: 7, in_flight: 2, delayed: 1, series: es, ...sums(es), deliveries: qdeliveries('push', 30, 2), dlq: qdead(2, 1) }),
    qstate({ name: 'exports', mode: 'pull', ready: 3, series: ws, ...sums(ws), deliveries: qdeliveries('pull', 12, 4), max_batch_size: 20 }),
  ]
}

/** Queue data of the cells other than home: `<env>@<region>` → queue name → state (made on first read). */
export const queueCells: Record<string, Map<string, MockQueueState>> = {}

export const queueData: Record<string, Map<string, MockQueueState>> = {
  env_shop_prod: new Map(shopProdQueues().map((x) => [x.name, x])),
  env_edge_prod: new Map(edgeQueues().map((x) => [x.name, x])),
  env_shop_pr42: new Map(shopPr42Queues().map((x) => [x.name, x])),
}

export const alarmData: Record<string, MockAlarmState> = {
  env_shop_prod: {
    target: { consumer_service_id: 'svc_worker', path: '/alarms', timeout_seconds: 30, updated_at: ago(60 * 24 * 4) },
    pending: pending(7, 0),
    dead: qdead(2, 1, true),
    deliveries: qdeliveries('alarm', 24, 1),
    delivered_1h: 38,
    failed_1h: 2,
  },
  env_shop_pr42: { target: null, pending: pending(2, 9), dead: [], deliveries: [], delivered_1h: 0, failed_1h: 0 },
}

/** Preview definitions are independent from production. */
export function queueEnv(envId: string): Map<string, MockQueueState> {
  return (queueData[envId] ??= new Map())
}

/** A queue's messages, deliveries and numbers in one non-home cell; the definition stays the home queue's. */
export function queueCellState(envId: string, region: string, def: MockQueueState): MockQueueState {
  const m = (queueCells[`${envId}@${region}`] ??= new Map())
  let s = m.get(def.name)
  if (!s) {
    const series = qseries(def.mode === 'push' ? 4 : 2, 0, 6 + region.length)
    s = qstate({ name: def.name, mode: def.mode, ready: def.mode === 'push' ? 2 : 0, in_flight: 1, series, ...sums(series), deliveries: qdeliveries(def.mode === 'push' ? 'push' : 'pull', 8, 5), dlq: [] })
    m.set(def.name, s)
  }
  return s
}

export function alarmEnv(envId: string): MockAlarmState {
  return (alarmData[envId] ??= { target: null, pending: [], dead: [], deliveries: [], delivered_1h: 0, failed_1h: 0 })
}
