import { artifactEvumi, installAnalyticsMock, analyticsEnabled, setAnalytics } from './analytics'
import { installOTelMock, otelCapabilityEnabled, otelPluginEnabled, setOtelCapability, getMockOtelWarmDays, setMockOtelWarmDays } from './otel'
import { installTelemetryMock } from './telemetry'
import { installGeoMock } from './geo'
import { installTransferMock } from './transfer'
import { installDbImportMock } from './db-import'
import { installEdgeCacheMock } from './edge-cache'
import { installGitConnectionsMock } from './git-connections'
import { installEdgeOverviewMock } from './edge-overview'
import { installCloudComputeMock } from './cloud-compute'
import { installWAFMock } from './waf'
import { installMoeMock } from './moe'
import { installLogHistoryMock } from './log-history'
import { installAlertsMock } from './alerts'
import { installSandboxesMock } from './sandboxes'
import { hasDatabaseMembers, isClusteredDatabase } from '@/lib/database-cluster'
import { capabilityScope } from './capability-scope'
import * as VC from './valkey-cells'
import { CHAT_URL_EXAMPLE, isAlertEvent, isChatKind, signedChatKind, telegramPrivateChat, validBotSecret, validChatUrl } from '@/lib/notify'
import { installNodeCleanupMock } from './node-cleanup'
import { installPitrMock } from './pitr'
import { installSystemStorageMock } from './system-storage'
import { installMeshMock } from './mesh'
import { installRegionsMock } from './regions'
import { installAccountsMock } from './accounts'
import { installCliAuthMock } from './cli-auth'
import { installSecurityMock, markFreshAuth } from './security'
import { createTwoFactorMock } from './two-factor'
import { installWorkerMock } from './worker'
import { installReleaseMock } from './release'
import { autoscaleBlock } from '@/lib/autoscale'
import { blogAppFiles } from './worker-app'
// Hand-written fetch + EventSource mock for VITE_MOCK=1. Only imported dynamically by
// src/lib/api.ts, so production builds do not contain it.
import * as F from './fixtures'
import { mockDNSAuto, setMockDNSAuto, MOCK_CNAME_TARGET, MOCK_INGRESS, mockDNS, mockDomainState, recheckMockDomain, tickMockDomain } from './domain-dns'
import { installStorageMock, storageMockView, resetStoragePreview } from './storage'
import { MOCK_DB_CATALOG, mockDbStorage, mockDbVersion } from './database-catalog'
import { d2Enabled, enableD2, installD2Mock } from './d2'
import { certificateRecords } from './certificates'
import { nodeMemoryAt, nodeMemorySeries, nodeUsageAt } from './node-memory'
import { mockNodeResources, mockOrgQuota, seedCapacityScenario } from './resources'
import { NOTIFY_EVENTS } from '@/lib/types'
import type { BackupSchedule, ChannelFormat, ChannelKind, ChatChannelKind, Deployment, DeployStatus, Domain, LogLine, OrgVariable, OrgVariableInput, Service, UpdateStatus, VariableInput } from '@/lib/types'
import { cidrFamily, isOpenCidr, reservedPort } from '@/lib/dbconn'
import { nextRuns, parseSchedule } from '@/lib/cron'
import { utf8Length } from '@/lib/dotenv'
import { validVarKey } from '@/lib/form'
import { isValidPanelBackend, MAX_PANEL_BACKENDS } from '@/lib/panel-backends'

const BASE = '/api/v1'
const ME = 'usr_lin'

// ?mock=fresh → first-run setup; ?mock=loggedout → login page. Persisted per tab.
const mode = (() => {
  if (typeof window === 'undefined') return 'in'
  const p = new URLSearchParams(location.search).get('mock')
  if (p) sessionStorage.setItem('berth_mock', p)
  return sessionStorage.getItem('berth_mock') ?? 'in'
})()
// Extra switches, also persisted per tab:
//   ?gh=connected (default) | none (app configured, nothing installed) | off (no GitHub App)
//   ?logs=down → the log stream answers 503 like a panel without a log source
//   ?enroll=off → join tokens answer 503 (single-node panel)
function flag(name: string, fallback: string): string {
  if (typeof window === 'undefined') return fallback
  const p = new URLSearchParams(location.search).get(name)
  if (p) sessionStorage.setItem(`berth_mock_${name}`, p)
  return sessionStorage.getItem(`berth_mock_${name}`) ?? fallback
}
// Simulate an older API leaking resource scopes into an otherwise empty project.
if (flag('resourcescope', 'off') === 'leaked') {
  const production = F.environments.find(e => e.project_id === 'prj_internal' && e.kind === 'production')!
  F.environments.push(
    { ...production, id: 'env_resources_prj_internal', name: 'env_resources_prj_internal', kind: 'preview', capability_scope: true },
    { ...production, id: 'env_resources_prj_internal_legacy', name: 'env_resources_prj_internal_legacy', kind: 'preview' },
  )
}
// ?envnames=long exercises short codes and legacy labels without changing normal fixtures.
if (flag('envnames', 'default') === 'long') {
  const preview = F.environments.find(e => e.id === 'env_shop_pr42')!
  Object.assign(preview, { name: 'manual-preview-' + 'long-environment-name-'.repeat(8), dns_code: 'pvwabc', pr_number: undefined, branch: 'feature/' + 'long-branch-name-'.repeat(8) })
  const legacy = F.environments.find(e => e.id === 'env_shop_pr45')!
  Object.assign(legacy, { name: 'legacy-preview-' + 'long-environment-name-'.repeat(8), pr_number: undefined })
  F.projects.find(p => p.id === 'prj_shop')!.name = 'rolling-whoami-' + 'long-project-name-'.repeat(8)
  F.services.find(s => s.id === 'svc_web')!.name = 'rolling-whoami-' + 'long-service-name-'.repeat(8)
}
if(flag('preview','default')==='archived'){const e=F.environments.find(e=>e.id==='env_shop_pr38');if(e)e.status='archived'}
// ?release=failed → the web service's newest production deployment failed while the old one serves
if (flag('release', 'ok') === 'failed') {
  const live = F.deployments.find((d) => d.service_id === 'svc_web' && d.environment_id === 'env_shop_prod' && d.status === 'live')!
  const at = new Date(Date.now() - 12 * 60_000).toISOString()
  F.deployments.push({ ...live, id: 'dep_release_failed', status: 'failed', error: 'Health check did not pass before the start timeout.', created_at: at, finished_at: at })
}
const ghMode = flag('gh', 'connected')
const logsDown = flag('logs', 'up') === 'down'
// Retained domains must not make an internal service eligible for HTTP monitoring.
if (flag('httpaccess', 'public') === 'private') F.services.find((s) => s.id === 'svc_web')!.public = false
const enrollOff = flag('enroll', 'on') === 'off'
// ?quota=full → deploys answer 429 like an org over its memory limit
const quotaFull = flag('quota', 'ok') === 'full'
const capacityScenario = flag('capacity', 'default')
seedCapacityScenario(capacityScenario)
// ?admin=0 → the signed-in user is not a platform admin
const platformAdmin = flag('admin', '1') !== '0'
// ?role=member|viewer → the signed-in user has that role in org_harbor (default owner)
const roleOverride = flag('role', 'owner')
// ?term=limit → every terminal answers session_limit; ?term=noshell → no_shell
const termMode = flag('term', 'ok')
// ?termmembers=1 → org_harbor lets members use the terminal
if (flag('termmembers', '0') === '1') F.orgs[0]!.terminal_for_members = true
// ?reveal=limited → variable reveals answer 429 rate_limited; ?reveal=fail → 500
const revealMode = flag('reveal', 'ok')
// ?faildeps=35 → web's live deployment sits behind that many newer failed ones
if (Number(flag('faildeps', '0')) > 0) F.addFailedRun(Number(flag('faildeps', '0')))

let needsSetup = mode === 'fresh'
let loggedIn = mode !== 'fresh' && mode !== 'loggedout'
if (loggedIn && typeof document !== 'undefined') document.cookie = 'berth_csrf=mock-csrf; path=/'

function json(status: number, body: unknown) {
  return new Response(body === undefined ? null : JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  })
}
const err = (status: number, code: string, message: string, field?: string) =>
  json(status, { error: { code, message, field } })
const list = <T,>(items: T[]) => json(200, { items, next: '' })

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
const routes: [string, RegExp, Handler][] = []
const on = (method: string, pattern: string, h: Handler) =>
  routes.push([method, new RegExp('^' + pattern.replace(/:(\w+)/g, '([^/]+)') + '$'), h])

installAnalyticsMock({ on, json, err, flag })
installOTelMock({ on, json, err, flag, role: () => roleOverride })
installTelemetryMock({
  on,
  json,
  err,
  admin: () => platformAdmin,
  role: () => roleOverride,
  getOtelWarmDays: getMockOtelWarmDays,
  setOtelWarmDays: setMockOtelWarmDays,
})
installNodeCleanupMock({ on, json, err, admin: () => platformAdmin })
installSystemStorageMock({ on, json, err, admin: () => platformAdmin, flag })
installMeshMock({ on, json, err, admin: () => platformAdmin, flag, nodes: F.nodes })
const twoFactor = createTwoFactorMock(flag)
installAccountsMock(on, platformAdmin, twoFactor)
installCliAuthMock(on, platformAdmin, ME)
installSecurityMock({
  on, flag, admin: () => platformAdmin, user: () => F.users[0]!, tf: twoFactor,
  signIn: () => {
    loggedIn = true
    document.cookie = 'berth_csrf=mock-csrf; path=/'
    sessionStorage.setItem('berth_mock', 'in')
  },
})
installGeoMock(on, flag)
installTransferMock(on)
installDbImportMock(on, json, err)
installEdgeCacheMock(on, () => platformAdmin)
const gitConns = installGitConnectionsMock({ on, json, err, flag, admin: () => platformAdmin, role: () => roleOverride })
installCloudComputeMock({ on, json, err, admin: () => platformAdmin, role: () => roleOverride })
installEdgeOverviewMock(on, () => platformAdmin)
installWAFMock(on, flag, { err, role: () => roleOverride, admin: () => platformAdmin })
installMoeMock(on)
installLogHistoryMock({
  on, json, err, flag,
  instances: () => F.instances,
  deployments: () => F.deployments,
  projectIds: () => F.projects.map((p) => p.id),
})
installAlertsMock({ on, json, err, role: () => roleOverride, flag })
installSandboxesMock({ on, json, err, admin: () => platformAdmin, role: () => roleOverride })
const release = installReleaseMock({
  on, json, err, flag, me: ME, role: () => roleOverride,
  start: (d) => {
    const s = F.services.find((x) => x.id === d.service_id)!
    void simulate(d, s, s.source.type === 'git' && !d.rollback_of)
  },
  cancel: (d, message) => setStatus(d, 'cancelled', message),
})
const regions = installRegionsMock({
  on, json, err,
  role: () => roleOverride,
  services: () => F.services,
  nodes: () => F.nodes,
  instances: () => F.instances,
  environments: () => F.environments,
  externalNode: (service) => (F.externalAccess[service]?.enabled ? F.externalAccess[service]?.node_id : undefined),
  valkey: (project) => (F.projects.some((p) => p.id === project) ? F.capsOf(project).valkey : undefined),
  capView: (project) => capView(project),
})

let idSeq = 1000
const rid = (p: string) => `${p}_${(idSeq++).toString(36)}${Math.random().toString(36).slice(2, 10)}`

// ---------- auth ----------
on('GET', '/setup', () => json(200, { needs_setup: needsSetup }))
on('POST', '/setup', (_m, b) => {
  if (!needsSetup) return err(409, 'conflict', 'already set up')
  if (!b.password || b.password.length < 8) return err(422, 'invalid', 'password too short', 'password')
  needsSetup = false
  loggedIn = true
  document.cookie = 'berth_csrf=mock-csrf; path=/'
  sessionStorage.setItem('berth_mock', 'in')
  F.users[0]!.name = b.name
  F.users[0]!.email = b.email
  F.orgs[0]!.name = b.org_name
  return json(200, { user: F.users[0] })
})
on('POST', '/auth/login', (_m, b) => {
  if (b.password !== 'berth1234' && b.password !== 'password') return err(401, 'unauthorized', 'bad credentials')
  // With two-factor on the password is only the first step: a challenge, no session yet.
  const second = twoFactor.challenge()
  if (second) return second
  loggedIn = true
  markFreshAuth()
  document.cookie = 'berth_csrf=mock-csrf; path=/'
  sessionStorage.setItem('berth_mock', 'in')
  return json(200, { user: F.users[0] })
})
on('POST', '/auth/logout', () => {
  loggedIn = false
  sessionStorage.setItem('berth_mock', 'loggedout')
  return json(204, undefined)
})
on('GET', '/me', () =>
  json(200, {
    user: F.users[0],
    orgs: F.memberships
      .filter((m) => m.user_id === ME)
      .map((m) => ({
        org: F.orgs.find((o) => o.id === m.org_id),
        role: m.org_id === 'org_harbor' && ['owner', 'member', 'viewer'].includes(roleOverride) ? roleOverride : m.role,
      })),
    platform_admin: platformAdmin,
    otel_plugin_enabled: otelPluginEnabled(),
    base_domain: 'berth.example.com',
    public_ip: '203.0.113.10',
  }),
)
on('POST', '/orgs', (_m, b) => {
  const reserved = new Set(['admin', 'admins', 'super', 'system', 'support', 'public', 'private', 'default', 'owner', 'owners', 'staff', 'billing', 'status', 'static', 'assets', 'berth', 'login', 'logout', 'signup', 'account', 'accounts', 'settings', 'security', 'internal', 'official'])
  let slug = (b.slug ?? '').trim().toLowerCase()
  if (slug && (!/^[a-z0-9]{5,8}$/.test(slug) || reserved.has(slug))) return err(422, 'invalid', 'Invalid or reserved organization slug')
  if (slug && F.orgs.some(o => o.slug === slug)) return err(409, 'conflict', 'Organization slug is already in use')
  if (!slug) {
    do { slug = Array.from(crypto.getRandomValues(new Uint8Array(6)), n => 'abcdefghijklmnopqrstuvwxyz234567'[n % 32]).join('') } while (reserved.has(slug) || F.orgs.some(o => o.slug === slug))
  }
  const org = { ...F.orgs[1]!, id: rid('org'), name: b.name, slug, created_at: new Date().toISOString() }
  F.orgs.push(org)
  F.memberships.push({ org_id: org.id, user_id: ME, role: 'owner', created_at: org.created_at })
  return json(201, org)
})

// ---------- org ----------
on('GET', '/orgs/:org', (m) => {
  const o = F.orgs.find((x) => x.id === m[1])
  return o ? json(200, o) : err(404, 'not_found', 'org not found')
})
on('GET', '/orgs/:org/quota', (m) => {
  const o = F.orgs.find((x) => x.id === m[1])
  return o ? json(200, mockOrgQuota(o, capacityScenario, platformAdmin)) : err(404, 'not_found', 'org not found')
})
on('PATCH', '/orgs/:org', (m, b) => {
  const o = F.orgs.find((x) => x.id === m[1])
  if (!o) return err(404, 'not_found', 'org not found')
  if ('slug' in b) return err(422, 'invalid', 'Organization slug cannot be changed after creation')
  Object.assign(o, b)
  return json(200, o)
})
on('GET', '/orgs/:org/members', (m) => list(F.membersOf(m[1]!)))
on('POST', '/orgs/:org/members', (m, b) => {
  const u = F.users.find((x) => x.email === b.email)
  if (!u) return err(404, 'not_found', `no user with email ${b.email}`, 'email')
  if (F.memberships.some((x) => x.org_id === m[1] && x.user_id === u.id)) return err(409, 'conflict', 'already a member', 'email')
  F.memberships.push({ org_id: m[1]!, user_id: u.id, role: b.role, created_at: new Date().toISOString() })
  return json(201, { user: u, role: b.role })
})
on('PATCH', '/orgs/:org/members/:user', (m, b) => {
  const ms = F.memberships.find((x) => x.org_id === m[1] && x.user_id === m[2])
  if (!ms) return err(404, 'not_found', 'member not found')
  const owners = F.memberships.filter((x) => x.org_id === m[1] && x.role === 'owner')
  if (ms.role === 'owner' && b.role !== 'owner' && owners.length === 1) return err(409, 'conflict', 'last owner cannot be demoted')
  ms.role = b.role
  return json(200, { user: F.users.find((u) => u.id === m[2]), role: ms.role })
})
on('DELETE', '/orgs/:org/members/:user', (m) => {
  const i = F.memberships.findIndex((x) => x.org_id === m[1] && x.user_id === m[2])
  if (i < 0) return err(404, 'not_found', 'member not found')
  F.memberships.splice(i, 1)
  return json(204, undefined)
})
on('GET', '/orgs/:org/audit', (m, _b, url) => {
  const before = url.searchParams.get('before')
  let items = F.audit.filter((a) => a.org_id === m[1])
  if (before) items = items.filter((a) => a.at < before)
  const page = items.slice(0, 8)
  return json(200, { items: page, next: items.length > 8 ? page[page.length - 1]!.at : '' })
})

// ---------- projects ----------
// Like the API: protection and toolbar always present, server defaults filled in.
const projectView = (p: (typeof F.projects)[number]) => ({
  ...p,
  preview_copy_keys: p.preview_copy_keys ?? [],
  protection: { previews: true, production: false, forward_user: false, ...p.protection },
  toolbar: { previews: true, production: false, ...p.toolbar },
})
on('GET', '/orgs/:org/projects', (m) => list(F.projects.filter((p) => p.org_id === m[1]).map(projectView)))
on('POST', '/orgs/:org/projects', (m, b) => {
  if (!b.name?.trim()) return err(422, 'invalid', 'name is required', 'name')
  const p = {
    id: rid('prj'),
    org_id: m[1]!,
    slug: b.name.toLowerCase().replace(/[^a-z0-9]+/g, '-') || 'project',
    name: b.name,
    created_at: new Date().toISOString(),
    previews_enabled: false,
    preview_idle_hours: 24,
  }
  F.projects.push(p)
  const e = {
    id: rid('env'),
    org_id: m[1]!,
    project_id: p.id,
    kind: 'production' as const,
    name: 'production',
    status: 'active' as const,
    created_at: p.created_at,
  }
  F.environments.push(e)
  return json(201, { project: p, production_environment: e })
})
on('GET', '/orgs/:org/projects/:p', (m) => {
  const p = F.projects.find((x) => x.org_id === m[1] && x.id === m[2])
  return p ? json(200, projectView(p)) : err(404, 'not_found', 'project not found')
})
on('PATCH', '/orgs/:org/projects/:p', (m, b) => {
  const p = F.projects.find((x) => x.org_id === m[1] && x.id === m[2])
  if (!p) return err(404, 'not_found', 'project not found')
  if (b.preview_copy_keys !== undefined) {
    const keys = b.preview_copy_keys as string[]
    if (keys.length > 200) return err(422, 'invalid', 'at most 200 keys', 'preview_copy_keys')
    const bad = keys.find((k) => !validVarKey(k))
    if (bad) return err(422, 'invalid', `invalid variable key "${bad}"`, 'preview_copy_keys')
    b.preview_copy_keys = [...new Set(keys)].sort()
  }
  const { protection, toolbar, ...rest } = b
  Object.assign(p, rest)
  // Partial objects patch field by field.
  const cur = projectView(p)
  if (protection) p.protection = { ...cur.protection, ...protection }
  if (toolbar) p.toolbar = { ...cur.toolbar, ...toolbar }
  return json(200, projectView(p))
})
on('DELETE', '/orgs/:org/projects/:p', (m) => {
  const i = F.projects.findIndex((x) => x.org_id === m[1] && x.id === m[2])
  if (i < 0) return err(404, 'not_found', 'project not found')
  F.projects.splice(i, 1)
  const gone = F.services.filter((x) => x.project_id === m[2])
  for (const g of gone) F.services.splice(F.services.indexOf(g), 1)
  return json(200, teardownReport(gone))
})
function teardownReport(svcs: { id: string; org_id: string; volumes?: { name: string }[] }[]) {
  return {
    services: svcs.map((x) => x.id),
    containers_stopped: svcs.length,
    containers_queued: 0,
    deployments_cancelled: 0,
    volumes_removed: svcs.flatMap((x) => (x.volumes ?? []).map((v) => `berth-${x.org_id}-${x.id}-env-${v.name}`)),
    volumes_queued: 0,
    domains: [],
    external_ports: [],
    unlinked_variables: [],
  }
}
// Like the real API, deleted previews are listed too (status "deleted"); the UI hides them.
on('GET', '/orgs/:org/projects/:p/environments', (m) =>
  list(F.environments.filter((e) => e.org_id === m[1] && e.project_id === m[2])),
)
on('POST', '/orgs/:org/environments/:env/approve', (m, b) => {
  const e = F.environments.find((x) => x.id === m[2])
  if (!e) return err(404, 'not_found', 'environment not found')
  if (e.status !== 'pending_approval') return err(409, 'conflict', 'environment is not waiting for approval')
  if (b?.head_sha && b.head_sha !== e.head_sha) return err(409, 'conflict', 'a newer commit is waiting for approval')
  e.status = 'active'
  e.last_active = new Date().toISOString()
  e.url = `https://web-pr-${e.pr_number}.harbor.preview.berth.example.com`
  for (const s of F.services.filter((x) => x.project_id === e.project_id)) createDeployment(s, e.id, 'pr')
  return json(200, e)
})
// ---------- share links ----------
on('GET', '/orgs/:org/environments/:env/share-links', (m) => {
  const e = F.environments.find((x) => x.org_id === m[1] && x.id === m[2])
  if (!e) return err(404, 'not_found', 'environment not found')
  return list(F.shareLinks.filter((l) => l.environment_id === e.id).sort((a, b) => b.created_at.localeCompare(a.created_at)))
})
on('POST', '/orgs/:org/environments/:env/share-links', (m, b) => {
  const e = F.environments.find((x) => x.org_id === m[1] && x.id === m[2])
  if (!e) return err(404, 'not_found', 'environment not found')
  const ttl = b?.ttl_hours ?? 24
  if (!Number.isInteger(ttl) || ttl < 1 || ttl > 168) return err(422, 'invalid', 'ttl_hours must be between 1 and 168', 'ttl_hours')
  const p = F.projects.find((x) => x.id === e.project_id)!
  const pv = projectView(p)
  if (!(e.kind === 'production' ? pv.protection.production : pv.protection.previews))
    return err(409, 'conflict', 'the environment is not protected')
  const host = e.url ? new URL(e.url).host : F.domains.find((d) => d.environment_id === e.id && d.generated)?.hostname
  if (!host) return err(409, 'conflict', 'the environment has no hostname yet')
  const me = F.users.find((u) => u.id === ME)!
  const now = Date.now()
  const l = {
    id: rid('shl'),
    org_id: m[1]!,
    environment_id: e.id,
    host,
    created_by: me.id,
    created_by_email: me.email,
    created_at: new Date(now).toISOString(),
    expires_at: new Date(now + ttl * 3_600_000).toISOString(),
    revoked_at: null,
  }
  F.shareLinks.push(l)
  return json(201, { share_link: l, url: `https://${host}/?_berth_share=mock.${l.id}.signature` })
})
on('DELETE', '/orgs/:org/share-links/:id', (m) => {
  const l = F.shareLinks.find((x) => x.org_id === m[1] && x.id === m[2])
  if (!l) return err(404, 'not_found', 'share link not found')
  l.revoked_at ??= new Date().toISOString()
  return json(204, undefined)
})
const resumePreview: Handler = (m) => {
  const e = F.environments.find((x) => x.id === m[2])
  if (!e) return err(404, 'not_found', 'environment not found')
  if (e.status === 'active') return json(200, e)
  if (!['sleeping','archived'].includes(e.status)) return err(409, 'conflict', 'only a sleeping preview can be woken')
  e.status = 'active'
  e.last_active = new Date().toISOString()
  return json(200, e)
}
on('POST', '/orgs/:org/environments/:env/wake', resumePreview)
on('POST', '/orgs/:org/environments/:env/resume', resumePreview)

// ---------- GitHub ----------
// States (persisted per tab, see flag()):
//   ?gh=connected (default): app created from the UI, org_harbor has two installations
//   ?gh=none: app created, nothing connected   ?gh=off: no app yet
//   ?ghapp=flags: the app comes from startup flags (read only)   ?ghurl=moved: panel URL changed
//   ?ghinst=stale: one installation is suspended and one gone on GitHub
// GitHub itself is simulated by simulateGitHub(): the page "goes to GitHub" and comes back the
// way the panel's redirect would send it.
const ghFromFlags = flag('ghapp', 'ui') === 'flags'
const ghMoved = flag('ghurl', 'same') === 'moved'
// What GitHub has registered (moves with the address updates below).
const ghReg = { webhook_url: '', setup_url: '', callback_url: '' }
const ghStale = flag('ghinst', 'ok') === 'stale'
flag('ghsim', 'ok') // read by simulateGitHub from sessionStorage
let ghConfigured = ghMode !== 'off'
// The panel URL the mock reports is the page's own origin, as on a panel opened at its address.
const PANEL = typeof location === 'undefined' ? 'https://berth.example.com' : location.origin
const ghURLs = (base: string) => ({
  homepage: base,
  webhook_url: `${base}/api/v1/github/webhook`,
  setup_url: `${base}/api/v1/github/setup`,
  callback_url: `${base}/api/v1/github/oauth/callback`,
})
const ghPerms = { contents: 'read', metadata: 'read', pull_requests: 'write', statuses: 'write' }
function ghStatus() {
  const base = ghMoved ? 'https://panel.harbor.dev' : PANEL
  const s: Record<string, unknown> = {
    configured: ghConfigured,
    source: ghFromFlags ? 'flags' : ghConfigured ? 'ui' : 'none',
    public: false,
    oauth: ghConfigured && !ghFromFlags,
    permissions: ghPerms,
    events: ['pull_request', 'push'],
    urls: ghURLs(base),
    needs_url_update: false,
    panel_url: base,
    public_https: true,
    default_name: 'berth-berth-example-com',
    web_url: 'https://github.com',
  }
  if (ghConfigured) {
    Object.assign(s, { app_id: 104233, slug: 'berth-harbor', html_url: 'https://github.com/apps/berth-harbor' })
    if (!ghFromFlags)
      Object.assign(s, {
        name: 'berth-harbor',
        owner: 'harbor',
        owner_type: 'Organization',
        settings_url: 'https://github.com/organizations/harbor/settings/apps/berth-harbor',
        created_at: '2026-10-20T09:12:00Z',
        registered: { ...ghURLs(PANEL), ...Object.fromEntries(Object.entries(ghReg).filter(([, v]) => v)) },
      })
    const reg = s.registered as Record<string, string> | undefined
    const urls = s.urls as Record<string, string>
    if (reg) s.needs_url_update = reg.webhook_url !== urls.webhook_url || reg.setup_url !== urls.setup_url || reg.callback_url !== urls.callback_url
  }
  return s
}
type MockInst = { installation_id: number; account_login: string; account_type: string; repository_selection: string; status: string; manage_url: string; connected_at: string }
const ghInstalls: MockInst[] =
  ghMode === 'connected'
    ? [
        { installation_id: 51, account_login: 'harbor', account_type: 'Organization', repository_selection: 'selected', status: ghStale ? 'suspended' : 'active', manage_url: 'https://github.com/organizations/harbor/settings/installations/51', connected_at: '2026-10-20T09:20:00Z' },
        { installation_id: 52, account_login: 'linxz', account_type: 'User', repository_selection: 'all', status: 'active', manage_url: 'https://github.com/settings/installations/52', connected_at: '2026-10-21T02:40:00Z' },
        ...(ghStale ? [{ installation_id: 53, account_login: 'old-team', account_type: '', repository_selection: '', status: 'missing', manage_url: '', connected_at: '2026-09-01T08:00:00Z' }] : []),
      ]
    : []
const ghUnavailable = () => err(503, 'unavailable', 'the GitHub App is not available')
const ghAdmin = () => (platformAdmin ? null : err(403, 'forbidden', 'platform admin only'))
on('GET', '/github/app', () =>
  json(200, {
    configured: ghConfigured,
    slug: ghConfigured ? 'berth-harbor' : '',
    html_url: ghConfigured ? 'https://github.com/apps/berth-harbor' : '',
    source: ghFromFlags ? 'flags' : ghConfigured ? 'ui' : 'none',
    oauth: ghConfigured,
    platform_admin: platformAdmin,
    can_create: platformAdmin && !ghConfigured && !ghFromFlags,
  }),
)
on('GET', '/platform/github-app', () => ghAdmin() ?? json(200, ghStatus()))
on('POST', '/platform/github-app/manifest', (_m, b) => {
  const denied = ghAdmin()
  if (denied) return denied
  if (ghConfigured || ghFromFlags) return err(409, 'conflict', 'a GitHub App is already configured; disconnect it first')
  if (!/^[A-Za-z0-9][A-Za-z0-9 ._-]{0,33}$/.test(b?.name ?? '')) return err(422, 'invalid', '1–34 characters: letters, digits, spaces, ".", "_" or "-"', 'name')
  if (b.owner === 'organization' && !/^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$/.test(b.organization ?? ''))
    return err(422, 'invalid', 'a GitHub organization name', 'organization')
  const action = b.owner === 'organization' ? `https://github.com/organizations/${b.organization}/settings/apps/new` : 'https://github.com/settings/apps/new'
  return json(200, {
    action_url: `${action}?state=mock`,
    manifest: { name: b.name, url: PANEL, public: !!b.public },
    state: 'mock',
    form_url: `/api/v1/github/manifest/form?state=mock&org=${encodeURIComponent(b.org ?? 'org_harbor')}${b.return_to ? `&return=${encodeURIComponent(b.return_to)}` : ''}`,
  })
})
on('POST', '/platform/github-app/urls', (_m, b) => {
  const denied = ghAdmin()
  if (denied) return denied
  if (!ghConfigured) return ghUnavailable()
  const urls = ghStatus().urls as ReturnType<typeof ghURLs>
  ghReg.webhook_url = urls.webhook_url
  if (b?.confirm_manual) Object.assign(ghReg, { setup_url: urls.setup_url, callback_url: urls.callback_url })
  return json(200, ghStatus())
})
on('DELETE', '/platform/github-app', () => {
  const denied = ghAdmin()
  if (denied) return denied
  if (ghFromFlags) return err(409, 'conflict', 'the GitHub App is configured by startup flags; change it there')
  sessionStorage.setItem('berth_mock_gh', 'off')
  ghConfigured = false
  return json(204, undefined)
})
on('GET', '/orgs/:org/github/installations', (m) => (ghConfigured ? list(m[1] === 'org_harbor' ? ghInstalls : []) : ghUnavailable()))
on('DELETE', '/orgs/:org/github/installations/:id', (m) => {
  if (!ghConfigured) return ghUnavailable()
  if (roleOverride !== 'owner') return err(403, 'forbidden', 'owner role required')
  const i = ghInstalls.findIndex((x) => m[1] === 'org_harbor' && x.installation_id === Number(m[2]))
  if (i < 0) return err(404, 'not_found', 'installation not found')
  ghInstalls.splice(i, 1)
  if (ghInstalls.length === 0) sessionStorage.setItem('berth_mock_gh', 'none')
  return json(204, undefined)
})
on('GET', '/orgs/:org/github/repos', (m) => {
  if (!ghConfigured) return ghUnavailable()
  const live = new Set(ghInstalls.filter((i) => i.status === 'active').map((i) => i.installation_id))
  return list(m[1] === 'org_harbor' ? F.githubRepos.filter((r) => live.has(r.installation_id)) : [])
})
on('POST', '/orgs/:org/github/connect', (m, b) => {
  if (!ghConfigured) return ghUnavailable()
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'member role required')
  const ret = typeof b?.return_to === 'string' && b.return_to.startsWith(`/o/${m[1]}/`) ? b.return_to : `/o/${m[1]}/settings/git`
  return json(200, { url: `https://github.com/apps/berth-harbor/installations/new?state=mock&return=${encodeURIComponent(ret)}` })
})

/**
 * Plays GitHub for the mock: given where the page would go, returns where GitHub (and then the
 * panel's redirect) would send the browser back, after updating the persisted mock state.
 * ?ghsim=deny makes the next connect come back as "the GitHub user cannot access it".
 */
export function simulateGitHub(url: string): string | null {
  const u = new URL(url, location.origin)
  if (u.pathname === '/api/v1/github/manifest/form') {
    sessionStorage.setItem('berth_mock_gh', 'none')
    sessionStorage.setItem('berth_mock_ghapp', 'ui')
    // Like the panel: back to the page the flow started on (same org), else Git settings.
    const org = u.searchParams.get('org') ?? 'org_harbor'
    const ret = u.searchParams.get('return')
    return `${ret && ret.startsWith(`/o/${org}/`) ? ret : `/o/${org}/settings/git`}?github_app=created`
  }
  if (u.pathname.endsWith('/installations/new')) {
    const ret = u.searchParams.get('return') ?? '/o/org_harbor/settings/git'
    if (sessionStorage.getItem('berth_mock_ghsim') === 'deny') return `${ret}?github=error&reason=not_accessible`
    sessionStorage.setItem('berth_mock_gh', 'connected')
    return `${ret}?github=connected`
  }
  return null
}

// ---------- services ----------
function latest(svc: string, env: string) {
  return F.deployments
    .filter((d) => d.service_id === svc && d.environment_id === env)
    .sort((a, b) => b.created_at.localeCompare(a.created_at))
}
function summary(s: Service) {
  return F.environments
    .filter((x) => x.project_id === s.project_id && x.status !== 'deleted')
    .map((e) => {
      const ds = latest(s.id, e.id)
      const live = ds.find((d) => d.status === 'live')
      // A scale deployment never stands for the service's status while a live one exists.
      const last = ds[0]?.trigger === 'scale' && live ? live : ds[0]
      const dom =
        F.domains.find((d) => d.service_id === s.id && d.environment_id === e.id && !d.generated) ??
        F.domains.find((d) => d.service_id === s.id && d.environment_id === e.id)
      return {
        environment_id: e.id,
        name: e.name,
        kind: e.kind,
        status: last?.status,
        awaiting_approval: last?.status === 'queued' && !!last.awaiting_approval ? true : undefined,
        deployment_id: last?.id,
        live_deployment_id: live?.id,
        updated_at: last ? (last.finished_at ?? last.created_at) : undefined,
        last_failure: last?.status === 'failed'
          ? { deployment_id: last.id, at: last.finished_at ?? last.created_at, reason: last.error || undefined }
          : undefined,
        url: dom ? `https://${dom.hostname}` : undefined,
        instances: live && !s.paused && !(s.sleeping && e.kind === 'production') ? s.replicas : 0,
        // The ingress cannot reach the containers over the mesh: they look healthy, visitors get 503.
        ingress_outages: s.id === 'svc_web' && e.id === 'env_shop_prod'
          ? [{ node_id: 'node_tokyo1', node_name: 'tokyo-1', region: 'hk', host: 'web-production.harbor.berth.example.com', since: new Date(Date.now() - 38 * 60_000).toISOString(), responses: 24, backends: 2, reason: 'timeout' }]
          : undefined,
      }
    })
}
on('GET', '/orgs/:org/artifacts', (m, _b, url) => {
  const project = url.searchParams.get('project_id')
  const items = F.services.filter((s) => s.org_id === m[1] && s.kind === 'static' && (!project || s.project_id === project))
    .map((s) => ({
      ...s, environments: summary(s).filter((e) => e.kind === 'production'),
      evumi: artifactEvumi(s.id),
      traffic: { requests: 0, visitors: 0, bytes: 0, status_2xx: 0, status_4xx: 0, status_5xx: 0, sparkline: [0,0,0,0,0,0,0] },
    }))
  return json(200, { items, evumi_available: true })
})
on('GET', '/orgs/:org/projects/:p/services', (m) =>
  list(F.services.filter((s) => s.org_id === m[1] && s.project_id === m[2]).map((s) => ({ ...s, environments: summary(s) }))),
)
on('POST', '/orgs/:org/projects/:p/services', (m, b) => {
  if (b.source?.type === 'database') {
    const kind = b.source.database_kind as DbKind
    if (!DB[kind]) return err(422, 'invalid', 'database_kind must be postgres, mysql, redis, mongodb or libsql', 'source.database_kind')
    const name = b.name || kind
    if (F.services.some((s) => s.project_id === m[2] && s.slug === name)) return err(409, 'conflict', 'a service with this name already exists in the project', 'name')
    const ver = mockDbVersion(kind, b.source.database_version)
    if (!ver) return err(422, 'invalid', `${kind} version ${b.source.database_version} is not available`, 'source.database_version')
    const size = b.volume_size_gb ?? 0
    if (size !== 0 && (!Number.isInteger(size) || size < 1 || size > 16384)) return err(422, 'invalid', 'volume size must be between 1 and 16384 GB', 'volume_size_gb')
    const custom = !!b.source.database_custom_image
    if (custom && (!b.source.image || !/^[a-z0-9][a-z0-9._\-/:@]*$/i.test(b.source.image)))
      return err(422, 'invalid', 'image must be a valid image reference', 'source.image')
    if (custom && b.source.registry_credential_id) {
      if (roleOverride !== 'owner') return err(403, 'forbidden', 'only owners can change image pull credentials', 'source.registry_credential_id')
      const cred = F.registryCredentials.find((c) => c.id === b.source.registry_credential_id && c.org_id === m[1])
      if (!cred) return err(404, 'not_found', 'registry credential not found')
      if (b.source.image.split('/')[0].toLowerCase() !== cred.server.toLowerCase()) return err(422, 'invalid', 'the image registry does not match the pull credential', 'source.registry_credential_id')
    }
    const backupHour = b.backup_schedule ? (b.backup_schedule.enabled === false ? -1 : b.backup_schedule.hour ?? 0) : b.backup_hour ?? -1
    if (backupHour >= 0 && !F.backupTarget) return err(422, 'invalid', 'configure a backup target first', b.backup_schedule ? 'backup_schedule.enabled' : 'backup_hour')
    const db = dbService(m[1]!, m[2]!, name, kind)
    db.source = { ...db.source, database_version: ver.id, image: custom ? b.source.image : ver.image,
      ...(custom ? { database_custom_image: true, registry_credential_id: b.source.registry_credential_id || undefined } : {}) }
    db.volumes = [{ name: 'data', mount_path: ver.mount_path, ...(size ? { size_gb: size } : {}) }]
    F.services.push(db)
    for (const k of DB[kind].creds) addVar(prodOf(db.project_id).id, k, db.id)
    for (const t of b.link_to ?? []) linkDb(db, t)
    F.backupHours[db.id] = backupHour
    if (b.backup_schedule) F.backupSchedules[db.id] = { ...b.backup_schedule, timezone: b.backup_schedule.timezone || 'UTC' }
    return json(201, dbView(db))
  }
  if (!b.name || !/^[a-z][a-z0-9-]*$/.test(b.name)) return err(422, 'invalid', 'name must be lowercase letters, digits, dashes', 'name')
  if (F.services.some((s) => s.project_id === m[2] && s.slug === b.name)) return err(409, 'conflict', `service "${b.name}" already exists`, 'name')
  if (b.source?.git_connection_id || b.source?.git_repo_id) {
    if (b.source.github_repo_id) return err(422, 'invalid', 'send either github_repo_id or git_connection_id, not both', 'source.git_repo_id')
    const r = gitConns.resolve(m[1]!, b.source.git_connection_id, b.source.git_repo_id)
    if ('error' in r) return r.error === 'connection' ? err(422, 'invalid', 'the Git connection does not exist in this org', 'source.git_connection_id') : err(422, 'invalid', 'this repository is not reachable through the connection', 'source.git_repo_id')
    b.source = { ...b.source, repo_url: r.repo.clone_url, branch: b.source.branch || r.repo.default_branch }
  }
  if (b.source?.github_repo_id) {
    const r = ghInstalls.length > 0 ? F.githubRepos.find((x) => x.id === b.source.github_repo_id) : undefined
    if (!r) return err(422, 'invalid', "this repository is not available to the org's GitHub App installations", 'source.github_repo_id')
    b.source = { ...b.source, repo_url: r.clone_url, branch: b.source.branch || r.default_branch }
  }
  const s: Service = {
    id: rid('svc'),
    org_id: m[1]!,
    project_id: m[2]!,
    slug: b.name,
    name: b.name,
    source: b.source,
    kind: b.kind ?? 'http',
    port: b.kind === 'background' ? 0 : (b.port ?? 3000),
    public: b.kind === 'background' ? false : (b.public ?? true),
    replicas: b.replicas || 1,
    strategy: b.stateful ? 'recreate' : (b.strategy ?? 'bluegreen'),
    canary_percent: b.canary_percent,
    health: { path: '', interval_seconds: 2, timeout_seconds: 2, healthy_threshold: 2, start_timeout_seconds: 120, ...b.health },
    resources: { cpu_milli: b.resources?.cpu_milli || 1000, memory_mb: b.resources?.memory_mb || 512 },
    drain_seconds: 30,
    stop_grace_seconds: 10,
    command: b.command,
    stateful: !!b.stateful,
    volumes: b.volumes,
    deployment_regions: b.deployment_regions ?? [],
    created_at: new Date().toISOString(),
  }
  F.services.push(s)
  const prod = F.environments.find((e) => e.project_id === s.project_id && e.kind === 'production')
  const org = F.orgs.find((o) => o.id === m[1])
  if (prod && s.public && s.port)
    F.domains.push({
      id: rid('dom'),
      org_id: s.org_id,
      service_id: s.id,
      environment_id: prod.id,
      hostname: `${s.slug}-production.${org?.slug}.berth.example.com`,
      generated: true,
      cert_status: 'pending',
      state: 'issuing_certificate',
      created_at: s.created_at,
    })
  return json(201, s)
})
on('GET', '/orgs/:org/services/:s', (m) => {
  const s = F.services.find((x) => x.org_id === m[1] && x.id === m[2])
  return s ? json(200, s) : err(404, 'not_found', 'service not found')
})
on('PATCH', '/orgs/:org/services/:s', (m, b) => {
  const s = F.services.find((x) => x.org_id === m[1] && x.id === m[2])
  if (!s) return err(404, 'not_found', 'service not found')
  // Like the API: a database's data directory is never mounted twice.
  if (b.volume_overlap && s.source.type === 'database')
    return err(422, 'invalid', 'volume_overlap is not allowed for database services', 'volume_overlap')
  // Like the API: Workers run without volumes; one created before may only drop its old /data volume.
  if (s.source.type === 'worker') {
    const drop = s.stateful && b.stateful === false && Array.isArray(b.volumes) && b.volumes.length === 0
    if ((b.stateful !== undefined && b.stateful !== s.stateful) || b.volumes !== undefined) {
      if (!drop) return err(422, 'invalid', 'Workers run without volumes', 'volumes')
    }
    if ((drop ? false : s.stateful) && ((b.replicas ?? 1) !== 1 || (b.strategy ?? 'recreate') !== 'recreate'))
      return err(422, 'invalid', "remove this Worker's unused /data volume to run several replicas", 'replicas')
  }
  // Like the API: D2 runs 1–5 instances and never goes back to one once it has replicas.
  if (s.d2 && b.replicas !== undefined) {
    if (b.replicas < 1 || b.replicas > 5) return err(422, 'invalid', 'a database runs 1 to 5 members', 'replicas')
    if (s.replicas > 1 && b.replicas === 1) return err(422, 'invalid', 'a D2 database with replicas cannot go back to one member; keep at least 2', 'replicas')
  }
  // Like the API: region lists are validated, and one that strands data is refused (409).
  const regionList = regions.patch(s, b)
  if (regionList instanceof Response) return regionList
  if (regionList) b.deployment_regions = regionList
  // Like the API: automatic scaling is validated as a whole; null turns it off.
  if (b.autoscale) {
    const a = b.autoscale
    const bad = (message: string, field = 'autoscale') => err(422, 'invalid', message, field)
    if (autoscaleBlock(s)) return bad('automatic scaling is not available for databases or services with volumes')
    if (!Number.isInteger(a.min) || !Number.isInteger(a.max) || a.min < 1 || a.max < a.min || a.max > 20) return bad('replicas must satisfy 1 <= min <= max <= 20', 'autoscale.max')
    if (!a.cpu_percent && !a.memory_percent && !a.qps_per_replica) return bad('set at least one target', 'autoscale')
    if (a.cpu_percent && (a.cpu_percent < 10 || a.cpu_percent > 95)) return bad('cpu_percent must be 10 to 95', 'autoscale.cpu_percent')
    if (a.memory_percent && (a.memory_percent < 10 || a.memory_percent > 95)) return bad('memory_percent must be 10 to 95', 'autoscale.memory_percent')
    if (a.cpu_percent && !s.resources.cpu_milli) return bad('cpu_percent needs a CPU limit on the service', 'autoscale.cpu_percent')
    if (a.memory_percent && !s.resources.memory_mb) return bad('memory_percent needs a memory limit on the service', 'autoscale.memory_percent')
    if (a.qps_per_replica && (a.qps_per_replica < 1 || a.qps_per_replica > 100000)) return bad('qps_per_replica must be 1 to 100000', 'autoscale.qps_per_replica')
    if (a.qps_per_replica && !(s.public && F.domains.some((d) => d.service_id === s.id))) return bad('qps_per_replica needs a public HTTP domain', 'autoscale.qps_per_replica')
  }
  // Like the API: Scale-to-Zero applies only to stateless public HTTP services without volumes.
  if (b.scale_to_zero) {
    const z = b.scale_to_zero
    if (z.enabled) {
      if (s.source.type === 'database' || s.source.type === 'worker' || s.d2 || (s.kind && s.kind !== 'http')) {
        return err(422, 'invalid', 'scale-to-zero is only available for stateless HTTP services', 'scale_to_zero')
      }
      if (s.stateful || s.volumes?.length) {
        return err(422, 'invalid', 'scale-to-zero cannot be enabled on stateful services or services with volumes', 'scale_to_zero')
      }
      if (!s.public) {
        return err(422, 'invalid', 'scale-to-zero requires a public HTTP service', 'scale_to_zero')
      }
      if (z.idle_minutes !== undefined && (!Number.isInteger(z.idle_minutes) || z.idle_minutes < 1 || z.idle_minutes > 1440)) {
        return err(422, 'invalid', 'idle_minutes must be 1 to 1440', 'scale_to_zero.idle_minutes')
      }
      if (z.wake_timeout_seconds !== undefined && (!Number.isInteger(z.wake_timeout_seconds) || z.wake_timeout_seconds < 5 || z.wake_timeout_seconds > 300)) {
        return err(422, 'invalid', 'wake_timeout_seconds must be 5 to 300', 'scale_to_zero.wake_timeout_seconds')
      }
    }
  }
  const wasOverlap = !!s.volume_overlap
  if (b.duckdb?.writer === 'lease-v1' && b.duckdb.storage !== 'r2') return err(422, 'invalid', 'lease-v1 keeps DuckDB in object storage', 'duckdb.storage')
  const { confirm_migrated: _, ...patch } = b
  const mergedOtel = b.otel === null ? null : b.otel !== undefined ? { ...(s.otel ?? {}), ...b.otel } : s.otel
  const prevSleeping = s.sleeping
  const prevSleepingAt = s.sleeping_at
  const prevLastActiveAt = s.last_active_at
  Object.assign(s, patch, { health: { ...s.health, ...b.health }, resources: { ...s.resources, ...b.resources }, ...(mergedOtel !== undefined ? { otel: mergedOtel } : {}) })
  if (patch.sleeping === undefined) {
    s.sleeping = prevSleeping
    s.sleeping_at = prevSleepingAt
    s.last_active_at = prevLastActiveAt
  }
  if (s.otel === null) delete s.otel
  if (s.scale_to_zero === null) delete s.scale_to_zero
  else if (s.scale_to_zero) {
    s.scale_to_zero = {
      enabled: !!s.scale_to_zero.enabled,
      idle_minutes: s.scale_to_zero.idle_minutes || 15,
      wake_timeout_seconds: s.scale_to_zero.wake_timeout_seconds || 60,
    }
  }
  if (s.autoscale === null) delete s.autoscale
  else if (s.autoscale) s.replicas = Math.min(s.autoscale.max, Math.max(s.autoscale.min, s.replicas))
  if (!s.volumes?.length) s.volume_overlap = false
  if (s.volume_overlap) {
    s.stateful = false
    if (!wasOverlap && b.strategy === undefined && s.strategy === 'recreate') s.strategy = 'bluegreen'
  } else if (wasOverlap && s.volumes?.length && b.stateful === undefined) {
    s.stateful = true
    if (b.replicas === undefined) s.replicas = 1
  }
  // Like the API: DuckDB has one writer and a volume at its mount path.
  if (s.duckdb) {
    const d = s.duckdb
    d.mount_path ||= '/data/duckdb'
    if (d.storage !== 'r2') delete d.r2
    else if (d.r2) d.r2.region ||= 'auto'
    // lease-v1 keeps DuckDB in object storage: no volume, replicas on several nodes.
    if (d.writer === 'lease-v1') Object.assign(s, { stateful: false, volume_overlap: false })
    else {
      if (!s.volumes?.some((v) => v.mount_path === d.mount_path)) s.volumes = [...(s.volumes ?? []), { name: 'duckdb', mount_path: d.mount_path }]
      if (d.writer === 'handoff-v1') Object.assign(s, { stateful: false, replicas: 1, volume_overlap: true })
      else Object.assign(s, { stateful: true, replicas: 1, strategy: 'recreate', volume_overlap: false })
    }
  }
  if (isClusteredDatabase(s) || (s.d2 && s.replicas > 1)) s.strategy = 'rolling'
  else if (s.stateful) s.strategy = 'recreate'
  return json(200, s)
})
on('DELETE', '/orgs/:org/services/:s', (m) => {
  const i = F.services.findIndex((x) => x.org_id === m[1] && x.id === m[2])
  if (i < 0) return err(404, 'not_found', 'service not found')
  const gone = F.services.splice(i, 1)
  // Like the real API: what the delete stopped and removed (ARCHITECTURE §17).
  return json(200, teardownReport(gone))
})
// Pause and resume (docs/API.md "Pause and resume"): the live deployment row stays, the
// instances stop, and a resume starts that deployment's image again.
on('POST', '/orgs/:org/services/:s/pause', (m) => {
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'member role required')
  const s = F.services.find((x) => x.org_id === m[1] && x.id === m[2])
  if (!s) return err(404, 'not_found', 'service not found')
  if (s.d2) return err(409, 'conflict', 'the platform runs this service for a project capability; turn the capability off instead')
  let cancelled = 0
  for (const d of F.deployments)
    if (d.service_id === s.id && !['live', 'failed', 'superseded', 'cancelled', 'rolled_back'].includes(d.status)) {
      setStatus(d, 'cancelled', 'Cancelled: the service was paused')
      cancelled++
    }
  let stopped = 0
  for (const i of F.instances)
    if (i.service_id === s.id && ['starting', 'healthy', 'draining'].includes(i.state)) {
      i.state = 'stopped'
      stopped++
    }
  if (!s.paused) {
    s.paused = true
    s.paused_at = new Date().toISOString()
  }
  return json(200, { service: s, containers_stopped: stopped, containers_queued: 0, deployments_cancelled: cancelled })
})
on('POST', '/orgs/:org/services/:s/resume', (m) => {
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'member role required')
  const s = F.services.find((x) => x.org_id === m[1] && x.id === m[2])
  if (!s) return err(404, 'not_found', 'service not found')
  if (!s.paused) return err(409, 'conflict', 'the service is not paused')
  s.paused = false
  delete s.paused_at
  const deployments = F.environments
    .filter((e) => e.project_id === s.project_id && e.status === 'active')
    .flatMap((e) => {
      const live = latest(s.id, e.id).find((d) => d.status === 'live')
      return live ? [createDeployment(s, e.id, 'resume', live)] : []
    })
  return json(200, { service: s, deployments, not_started: [] })
})
on('POST', '/orgs/:org/services/:s/sleep', (m) => {
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'member role required')
  const s = F.services.find((x) => x.org_id === m[1] && x.id === m[2])
  if (!s) return err(404, 'not_found', 'service not found')
  if (!s.scale_to_zero?.enabled) return err(409, 'conflict', 'scale-to-zero is not enabled on this service')
  if (s.paused) return err(409, 'conflict', 'the service is paused')
  const prod = F.environments.find((e) => e.project_id === s.project_id && e.kind === 'production')
  let stopped = 0
  if (prod) {
    for (const i of F.instances)
      if (i.service_id === s.id && i.environment_id === prod.id && ['starting', 'healthy', 'draining'].includes(i.state)) {
        i.state = 'stopped'
        stopped++
      }
  }
  s.sleeping = true
  s.sleeping_at = new Date().toISOString()
  return json(200, { service: s, containers_stopped: stopped, containers_queued: 0, deployments_cancelled: 0 })
})
on('POST', '/orgs/:org/services/:s/wake', (m) => {
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'member role required')
  const s = F.services.find((x) => x.org_id === m[1] && x.id === m[2])
  if (!s) return err(404, 'not_found', 'service not found')
  if (!s.sleeping) return err(409, 'conflict', 'the service is not sleeping')
  s.sleeping = false
  delete s.sleeping_at
  s.last_active_at = new Date().toISOString()
  const prod = F.environments.find((e) => e.project_id === s.project_id && e.kind === 'production')
  const live = prod ? latest(s.id, prod.id).find((d) => d.status === 'live') : undefined
  const deployment = prod && live ? createDeployment(s, prod.id, 'wake', live) : undefined
  if (prod) {
    for (const i of F.instances)
      if (i.service_id === s.id && i.environment_id === prod.id && i.state === 'stopped') {
        i.state = 'healthy'
      }
  }
  return json(200, { service: s, ...(deployment ? { deployment } : {}) })
})
on('GET', '/orgs/:org/services/:s/check', (m) => {
  const s = F.services.find((x) => x.id === m[2])
  if (!s) return err(404, 'not_found', 'service not found')
  const hints: { level: 'warn' | 'info'; code: string; message: string }[] = []
  if (s.public && !s.port) hints.push({ level: 'warn', code: 'public_without_port', message: 'public without port' })
  // Like the API: databases speak their own protocol, so no HTTP health path hint for them.
  if (s.port && !s.health.path && s.source.type !== 'database' && s.kind !== 'grpc') hints.push({ level: 'warn', code: 'no_health_path', message: 'no HTTP health check path' })
  if (isClusteredDatabase(s)) {
    if (s.replicas === 1) hints.push({ level: 'info', code: 'database_single_member', message: 'Add a replica for rolling updates.' })
    return list(hints)
  }
  if (s.stateful) hints.push({ level: 'warn', code: 'stateful_recreate', message: 'stateful: recreate' })
  else if (s.strategy === 'recreate') hints.push({ level: 'warn', code: 'recreate_downtime', message: 'recreate downtime' })
  if (s.replicas === 1 && s.strategy === 'recreate' && !s.stateful)
    hints.push({ level: 'info', code: 'single_replica_recreate', message: 'single replica recreate' })
  else if (s.replicas === 1 && s.port) hints.push({ level: 'info', code: 'single_replica', message: 'single replica' })
  if (s.volumes?.length && s.volume_overlap) hints.push({ level: 'info', code: 'volume_overlap', message: 'volume overlap' })
  else if (s.volumes?.length && !s.stateful) hints.push({ level: 'warn', code: 'volumes_not_stateful', message: 'volumes not stateful' })
  return list(hints)
})

// ---------- config ----------
function cfgSort(v: unknown): unknown {
  if (Array.isArray(v)) return v.map(cfgSort)
  if (v && typeof v === 'object') {
    const out: Record<string, unknown> = {}
    for (const k of Object.keys(v as object).sort()) out[k] = cfgSort((v as Record<string, unknown>)[k])
    return out
  }
  return v
}
const cfgCanonical = (v: unknown) => JSON.stringify(cfgSort(v))
function cfgDigest(s: string): string {
  // Not SHA-256: the mock only needs a stable 32-hex string per content.
  let out = ''
  for (let seed = 0; seed < 4; seed++) {
    let h = 0x811c9dc5 ^ seed
    for (let i = 0; i < s.length; i++) h = Math.imul(h ^ s.charCodeAt(i), 0x01000193)
    out += (h >>> 0).toString(16).padStart(8, '0')
  }
  return out
}
const cfgSecretRE = /^(sk_live_|rk_live_|AKIA[0-9A-Z]{16}|ghp_|gho_|ghs_|github_pat_|xox[bp]-|-----BEGIN)/
function cfgWarnings(doc: unknown): { path: string; code: string }[] {
  const out: { path: string; code: string }[] = []
  const walk = (v: unknown, path: string, key: string) => {
    if (out.length >= 20) return
    if (typeof v === 'string') {
      if (cfgSecretRE.test(v)) out.push({ path, code: 'secret_pattern' })
      else if (/secret|token|password|passwd|key/i.test(key) && v.length >= 16 && !/\s/.test(v)) out.push({ path, code: 'secret_key_name' })
    } else if (Array.isArray(v)) v.forEach((x, i) => walk(x, `${path}[${i}]`, key))
    else if (v && typeof v === 'object') for (const [k, x] of Object.entries(v)) walk(x, path ? `${path}.${k}` : k, k)
  }
  walk(doc, '', '')
  return out
}
const cfgEmail = (id: string) => F.users.find((u) => u.id === id)?.email ?? ''
function cfgEnv(m: RegExpMatchArray) {
  const e = F.environments.find((x) => x.id === m[3] && x.project_id === m[2] && x.status !== 'deleted')
  return e
}
function cfgView(env: string) {
  const rows = F.configVersions[env] ?? []
  const cur = rows.at(-1)
  const doc = cur?.document ?? {}
  const c = cfgCanonical(doc)
  return {
    environment_id: env,
    version: cur?.version ?? 0,
    digest: cfgDigest(c),
    document: cfgSort(doc),
    size: new TextEncoder().encode(c).length,
    updated_at: cur?.created_at ?? '0001-01-01T00:00:00Z',
    updated_by: cur?.created_by ?? '',
    updated_by_email: cur ? cfgEmail(cur.created_by) : '',
    warnings: cfgWarnings(doc),
  }
}
const cfgItem = (r: F.ConfigRow) => {
  const c = cfgCanonical(r.document)
  return {
    version: r.version,
    digest: cfgDigest(c),
    size: new TextEncoder().encode(c).length,
    action: r.action,
    source_version: r.source_version,
    created_at: r.created_at,
    created_by: r.created_by,
    created_by_email: cfgEmail(r.created_by),
  }
}
function cfgWrite(env: string, doc: unknown, base: unknown, action: F.ConfigRow['action'], source = 0): Response {
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'members only')
  const rows = (F.configVersions[env] ??= [])
  const cur = rows.at(-1)?.version ?? 0
  if (typeof base !== 'number' || base !== cur) return err(409, 'conflict', `the config is at version ${cur}, not ${String(base)}`, 'base_version')
  if (!doc || typeof doc !== 'object' || Array.isArray(doc)) return err(422, 'invalid', 'document must be a JSON object', 'document')
  for (const k of Object.keys(doc)) if (!/^[A-Za-z0-9_.-]{1,256}$/.test(k)) return err(422, 'invalid', 'invalid key', `document.${k.slice(0, 64)}`)
  const size = new TextEncoder().encode(cfgCanonical(doc)).length
  if (size > 524_288) return err(422, 'invalid', `document is ${size} bytes; the limit is 524288`, 'document')
  if (flag('cfgquota', 'ok') === 'full') return err(422, 'quota_exceeded', 'the org config total would exceed 5242880 bytes', 'document')
  if (rows.length && cfgCanonical(rows.at(-1)!.document) === cfgCanonical(doc) && action === 'update') return json(200, cfgView(env))
  rows.push({ version: cur + 1, document: doc as Record<string, unknown>, action, source_version: source, created_at: new Date().toISOString(), created_by: ME })
  if (rows.length > 50) rows.splice(0, rows.length - 50)
  return json(200, cfgView(env))
}
const CFG = '/orgs/:org/projects/:project/environments/:env/config'
on('GET', CFG, (m) => (cfgEnv(m) ? json(200, cfgView(m[3]!)) : err(404, 'not_found', 'environment not found')))
on('PUT', CFG, (m, b) => (cfgEnv(m) ? cfgWrite(m[3]!, b?.document, b?.base_version, 'update') : err(404, 'not_found', 'environment not found')))
on('GET', CFG + '/versions', (m, _b, url) => {
  if (!cfgEnv(m)) return err(404, 'not_found', 'environment not found')
  const limit = Number(url.searchParams.get('limit') ?? 20)
  const before = Number(url.searchParams.get('before') ?? 0)
  const rows = [...(F.configVersions[m[3]!] ?? [])].reverse().filter((r) => !before || r.version < before)
  const page = rows.slice(0, limit)
  return json(200, { items: page.map(cfgItem), next: page.length === limit && rows.length > limit ? String(page.at(-1)!.version) : '' })
})
on('GET', CFG + '/versions/:n', (m) => {
  if (!cfgEnv(m)) return err(404, 'not_found', 'environment not found')
  const r = (F.configVersions[m[3]!] ?? []).find((x) => x.version === Number(m[4]))
  return r ? json(200, { ...cfgItem(r), document: cfgSort(r.document) }) : err(404, 'not_found', 'version not found')
})
on('POST', CFG + '/rollback', (m, b) => {
  if (!cfgEnv(m)) return err(404, 'not_found', 'environment not found')
  const r = (F.configVersions[m[3]!] ?? []).find((x) => x.version === b?.version)
  if (!r) return err(404, 'not_found', 'version not found')
  return cfgWrite(m[3]!, r.document, b?.base_version, 'rollback', r.version)
})
function cfgTokens(project: string) {
  return F.environments
    .filter((e) => e.project_id === project && e.status !== 'deleted' && F.configTokens[e.id])
    .map((e) => ({
      environment_id: e.id,
      environment_name: e.name,
      created_at: F.configTokens[e.id]!.created_at,
      previous_valid_until: F.configTokens[e.id]!.previous_valid_until ?? '0001-01-01T00:00:00Z',
    }))
}
on('GET', '/orgs/:org/projects/:project/config/tokens', (m) => list(cfgTokens(m[2]!)))
on('POST', '/orgs/:org/projects/:project/config/rotate-token', (m, b) => {
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'members only')
  const envs = F.environments.filter((e) => e.project_id === m[2] && e.status !== 'deleted' && (!b?.environment_id || e.id === b.environment_id))
  if (b?.environment_id && envs.length === 0) return err(404, 'not_found', 'environment not found')
  const now = Date.now()
  for (const e of envs) F.configTokens[e.id] = { created_at: new Date(now).toISOString(), previous_valid_until: F.configTokens[e.id] ? new Date(now + 10 * 60_000).toISOString() : undefined }
  const ids = new Set(envs.map((e) => e.id))
  return json(200, { items: cfgTokens(m[2]!).filter((x) => ids.has(x.environment_id)), next: '' })
})

// ---------- project API tokens (Cloudflare Queues REST compatibility) ----------
const apiTokenView = ({ project_id: _p, ...t }: (typeof F.apiTokens)[number]) => t
on('GET', '/orgs/:org/projects/:project/api-tokens', (m) =>
  list(F.apiTokens.filter((t) => t.project_id === m[2]).sort((a, b) => b.created_at.localeCompare(a.created_at)).map(apiTokenView)),
)
on('POST', '/orgs/:org/projects/:project/api-tokens', (m, b) => {
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'members only')
  const name = typeof b?.name === 'string' ? b.name.trim() : ''
  if (!name || name.length > 64) return err(422, 'invalid', 'name must be 1 to 64 characters', 'name')
  const e = F.environments.find((x) => x.id === b?.environment_id && x.project_id === m[2] && x.status !== 'deleted')
  if (!e) return err(422, 'invalid', 'no such environment in this project', 'environment_id')
  const perms: string[] = Array.isArray(b?.permissions) ? b.permissions : []
  if (perms.length === 0 || perms.some((p) => p !== 'queues:send' && p !== 'queues:consume'))
    return err(422, 'invalid', 'permissions must be queues:send and/or queues:consume', 'permissions')
  const days = b?.expires_in_days ?? null
  if (days !== null && (!Number.isInteger(days) || days < 1 || days > 3650)) return err(422, 'invalid', 'expires_in_days must be 1 to 3650', 'expires_in_days')
  if (F.apiTokens.filter((t) => t.project_id === m[2]).length >= 50) return err(429, 'quota_exceeded', 'at most 50 API tokens per project')
  const me = F.users.find((u) => u.id === ME)!
  const secret = `bat_${Array.from({ length: 40 }, () => 'abcdefghijklmnopqrstuvwxyz234567'[Math.floor(Math.random() * 32)]).join('')}`
  const now = Date.now()
  const tk = {
    id: rid('tok'),
    project_id: m[2]!,
    name,
    environment_id: e.id,
    environment_name: e.name,
    permissions: [...new Set(perms)] as ('queues:send' | 'queues:consume')[],
    prefix: secret.slice(0, 12),
    created_by: me.id,
    created_by_email: me.email,
    created_at: new Date(now).toISOString(),
    expires_at: days === null ? null : new Date(now + days * 86_400_000).toISOString(),
    last_used_at: null,
  }
  F.apiTokens.push(tk)
  return json(201, { token: apiTokenView(tk), secret })
})
on('DELETE', '/orgs/:org/projects/:project/api-tokens/:id', (m) => {
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'members only')
  const i = F.apiTokens.findIndex((t) => t.project_id === m[2] && t.id === m[3])
  if (i < 0) return err(404, 'not_found', 'API token not found')
  F.apiTokens.splice(i, 1)
  return json(204, undefined)
})

installStorageMock({ on, json, err, role: () => roleOverride, flag })
installD2Mock({ on, json, err, role: () => roleOverride, flag })
const worker = installWorkerMock({ on, json, err, role: () => roleOverride, flag })

// ---------- capabilities (cron, KV, queues, alarms) and KV ----------
// ?valkey=provisioning → prj_shop's instance stays "provisioning"; ?valkey=failed → it failed.
const valkeyMode = flag('valkey', 'ok')
const VALKEY_CAPS = ['kv', 'queues', 'alarms'] as const
const CAP_NAMES = ['cron', 'kv', 'queues', 'alarms'] as const
type CapName = (typeof CAP_NAMES)[number]
if (valkeyMode === 'provisioning') Object.assign(F.capabilities.prj_shop!.valkey, { status: 'provisioning', used_bytes: 0 })
if (valkeyMode === 'failed')
  Object.assign(F.capabilities.prj_shop!.valkey, {
    status: 'failed',
    used_bytes: 0,
    error: 'no node has 64 MB of free memory for the Valkey container',
  })
function capView(project: string) {
  const c = F.capsOf(project)
  // A change settles a few seconds after it was asked for (the mock's provisioner).
  if (c.settleAt && Date.now() >= c.settleAt && valkeyMode === 'ok') {
    c.settleAt = undefined
    if (c.valkey.status === 'provisioning') Object.assign(c.valkey, { status: 'ready', used_bytes: 912_384, node_id: 'node_tokyo1', updated_at: new Date().toISOString() })
    if (c.valkey.status === 'deleting') Object.assign(c.valkey, { status: 'none', used_bytes: 0, node_id: '', updated_at: new Date().toISOString() })
  }
  return {
    storage: { enabled: storageMockView(project, 'env_shop_prod', flag('storage', 'ready')).enabled },
    d2: { enabled: d2Enabled(project) },
    cron: { enabled: c.cron },
    kv: { enabled: c.kv },
    queues: { enabled: c.queues },
    alarms: { enabled: c.alarms },
    analytics: { enabled: analyticsEnabled(project) },
    otel: { enabled: otelCapabilityEnabled(project) },
    valkey: {
      ...c.valkey,
      deployment_regions: regions.valkeyRegions(project),
      mode: VC.isRegionalProject(project) ? 'regional' : 'single',
      home_region: VC.homeRegionOf(project),
      cells: VC.cellViews(project),
    },
  }
}
const capProject = (m: RegExpMatchArray) => F.projects.find((x) => x.org_id === m[1] && x.id === m[2])
on('GET', '/orgs/:org/projects/:project/capabilities', (m) => {
  if (!capProject(m)) return err(404, 'not_found', 'project not found')
  // Each read is a poll: a cell being created moves toward ready (or fails, with ?cells=failed).
  VC.advance(m[2]!, flag('cells', 'ok') === 'failed')
  return json(200, capView(m[2]!))
})
// ?evumi=1 stands svc_web in for an analytics service: DuckDB on a volume under the file handoff.
if (flag('evumi', '0') === '1') {
  const web = F.services.find((x) => x.id === 'svc_web')
  if (web) web.duckdb = { mount_path: '/data/analytics', storage: 'local', writer: 'handoff-v1' }
}
on('PUT', '/orgs/:org/projects/:project/capabilities/:name', (m, b) => {
  const p = capProject(m)
  if (!p) return err(404, 'not_found', 'project not found')
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'members only')
  if (m[3] === 'analytics') {
    if (typeof b?.enabled !== 'boolean') return err(422, 'invalid', 'enabled is required', 'enabled')
    if (setAnalytics(p.id, b.enabled)) return err(409, 'analytics_in_use', 'stop tracking every service before turning analytics off')
    return json(200, capView(p.id))
  }
  if (m[3] === 'otel') {
    if (typeof b?.enabled !== 'boolean') return err(422, 'invalid', 'enabled is required', 'enabled')
    if (b.enabled && !otelPluginEnabled()) {
      return err(409, 'plugin_disabled', 'enable the OpenTelemetry platform plugin first')
    }
    setOtelCapability(p.id, b.enabled)
    return json(200, capView(p.id))
  }
  const name = m[3] as CapName
  if (!CAP_NAMES.includes(name)) return err(404, 'not_found', 'unknown capability')
  if (typeof b?.enabled !== 'boolean') return err(422, 'invalid', 'enabled is required', 'enabled')
  const c = F.capsOf(p.id)
  const usesValkey = (VALKEY_CAPS as readonly string[]).includes(name)
  const anyValkey = () => VALKEY_CAPS.some((n) => c[n])
  if (b.enabled === c[name]) return json(200, capView(p.id))
  if (usesValkey && b.enabled && (c.valkey.status === 'provisioning' || c.valkey.status === 'deleting') && valkeyMode === 'ok' && !anyValkey())
    return err(409, 'conflict', 'the Valkey instance is being deleted; try again in a moment')
  if (usesValkey && !b.enabled && VALKEY_CAPS.every((n) => n === name || !c[n]) && b.confirm !== p.name)
    return err(422, 'confirm_required', 'disabling the last Valkey capability deletes its data; confirm with the project name', 'confirm')
  const before = anyValkey()
  c[name] = b.enabled
  if (usesValkey && !before && anyValkey()) {
    Object.assign(c.valkey, { status: 'provisioning', error: '', used_bytes: 0, updated_at: new Date().toISOString() })
    c.settleAt = Date.now() + 5_000
  }
  if (usesValkey && before && !anyValkey()) {
    Object.assign(c.valkey, { status: 'deleting', updated_at: new Date().toISOString() })
    c.settleAt = Date.now() + 4_000
    for (const e of F.environments.filter((x) => x.project_id === p.id)) delete F.kvData[e.id]
    delete F.kvData[`env_resources_${p.id}`]
    VC.dropCells(p.id, VC.otherCells(p.id).map((x) => x.region))
    c.valkey.mode = 'single'
    c.regions = undefined
  }
  return json(200, capView(p.id))
})

on('PUT', '/orgs/:org/projects/:project/capabilities/valkey/mode', (m, b) => {
  const p = capProject(m)
  if (!p) return err(404, 'not_found', 'project not found')
  if (roleOverride === 'viewer' || roleOverride === 'member') return err(403, 'forbidden', 'owners only')
  const c = F.capsOf(p.id)
  if (b?.mode !== 'single' && b?.mode !== 'regional') return err(422, 'invalid', 'mode must be single or regional', 'mode')
  if (c.valkey.status === 'none' || c.valkey.status === 'deleting') return err(409, 'conflict', 'the project has no KV store')
  const home = VC.homeRegionOf(p.id)
  const existing = VC.otherCells(p.id)
  // ?cells=reject-confirm: the server refuses every typed name, to see the inline `confirm_required`.
  const rejecting = flag('cells', 'ok') === 'reject-confirm'
  const needConfirm = (drop: number) => drop > 0 && (rejecting || b.confirm !== p.name)
  if (b.mode === 'single') {
    if (needConfirm(existing.length)) return err(422, 'confirm_required', 'going back to a single store deletes the other regions’ data; confirm with the project name', 'confirm')
    VC.dropCells(p.id, existing.map((x) => x.region))
    c.valkey.mode = 'single'
    c.regions = undefined
    return json(200, capView(p.id))
  }
  const list = b.regions
  if (!Array.isArray(list) || list.length < 2 || list.length > 4 || list.some((r: unknown) => typeof r !== 'string' || !/^[a-z][a-z0-9-]{0,31}$/.test(r)) || new Set(list).size !== list.length)
    return err(422, 'invalid', 'regions must be 2 to 4 distinct region labels', 'regions')
  const per = b.members_per_cell ?? 1
  if (!VC.validMembers(per)) return err(422, 'invalid', 'members_per_cell must be 1, 3 or 5', 'members_per_cell')
  if (!list.includes(home)) return err(409, 'conflict', `the home store runs in ${home || 'a node without a region'}; list that region (data does not move)`)
  if (c.valkey.status !== 'ready') return err(409, 'conflict', 'the home store must be ready first')
  const dropped = existing.filter((x) => !list.includes(x.region))
  if (needConfirm(dropped.length)) return err(422, 'confirm_required', 'dropping a region deletes its data; confirm with the project name', 'confirm')
  const added = list.filter((r: string) => r !== home && !existing.some((x) => x.region === r))
  const bad = added.find((r: string) => !VC.regionAvailable(r))
  if (bad) return err(409, 'conflict', `no online worker in ${bad}`)
  VC.dropCells(p.id, dropped.map((x) => x.region))
  const now = new Date().toISOString()
  for (const x of VC.otherCells(p.id)) if (x.status === 'failed') Object.assign(x, { status: 'provisioning', error: '', polls: 0, updated_at: now })
  for (const r of added) VC.otherCells(p.id).push({ region: r, status: 'provisioning', error: '', members: per, used_bytes: 0, node_id: '', polls: 0, updated_at: now })
  c.valkey.mode = 'regional'
  c.regions = list
  return json(200, capView(p.id))
})

on('PUT', '/orgs/:org/projects/:project/capabilities/valkey/members', (m, b) => {
  const p = capProject(m)
  if (!p) return err(404, 'not_found', 'project not found')
  if (roleOverride === 'viewer' || roleOverride === 'member') return err(403, 'forbidden', 'owners only')
  const n = b?.members
  if (![1, 3, 5].includes(n)) return err(422, 'invalid', 'members must be 1, 3 or 5', 'members')
  const v = F.capsOf(p.id).valkey
  const cell = typeof b?.region === 'string' && b.region && b.region !== VC.homeRegionOf(p.id) ? VC.otherCells(p.id).find((x) => x.region === b.region) : undefined
  if (typeof b?.region === 'string' && b.region && b.region !== VC.homeRegionOf(p.id) && !cell) return err(404, 'not_found', `no KV store in ${b.region}`)
  if (cell) {
    if (cell.status !== 'ready') return err(409, 'conflict', `the KV store in ${cell.region} is not ready`)
    if (n === 1 && cell.members > 1) return err(409, 'conflict', 'a replicated Valkey cannot go back to one member')
    cell.members = n
    return json(200, capView(p.id))
  }
  if (v.status === 'none' || v.status === 'deleting') return err(409, 'conflict', 'the project has no Valkey instance')
  if (n === 1 && v.members > 1) return err(409, 'conflict', 'a replicated Valkey cannot go back to one member')
  const nodes = ['node_tokyo1', 'node_tokyo2', 'node_sg1', 'node_tokyo1', 'node_tokyo2']
  v.members = n
  v.member_status = n === 1 ? [] : nodes.slice(0, n).map((node_id, ordinal) => ({ ordinal, role: ordinal ? 'replica' : 'primary', node_id, running: true }))
  return json(200, capView(p.id))
})

on('POST', '/orgs/:org/projects/:project/capabilities/:name/reset-preview', (m, b, url) => {
  const p = capProject(m)
  if (!p) return err(404, 'not_found', 'project not found')
  if (roleOverride && roleOverride !== 'owner') return err(403, 'forbidden', 'owners only')
  if (b?.confirm !== p.name || b?.scope !== 'preview' || url.searchParams.has('environment')) return err(422, 'invalid', 'confirm preview and project name')
  const env = capabilityScope(p.id, 'preview')!.id
  switch (m[3]) {
    case 'kv': F.kvData[env] = new Map(); break
    case 'queues': for (const q of F.queueEnv(env).values()) Object.assign(q, { ready: 0, in_flight: 0, delayed: 0, delivered_1h: 0, failed_1h: 0, deliveries: [], dlq: [], messages: new Map(), series: [] }); break
    case 'alarms': Object.assign(F.alarmEnv(env), { pending: [], dead: [], deliveries: [], delivered_1h: 0, failed_1h: 0 }); break
    case 'storage': resetStoragePreview(p.id); break
    default: return err(503, 'unavailable', 'Reset is not simulated for this capability')
  }
  return json(204, undefined)
})

const KV = '/orgs/:org/projects/:project/environments/:env/kv'
const b64ToUtf8 = (s: string) => new TextDecoder('utf-8', { fatal: true }).decode(Uint8Array.from(atob(s), (ch) => ch.charCodeAt(0)))
const b64Size = (s: string) => Math.floor((s.replace(/=+$/, '').length * 3) / 4)
function kvStore(m: RegExpMatchArray, url: URL): Map<string, F.KvEntry> | Response {
  const p = capProject(m)
  const e = capabilityScope(m[2]!, m[3])
  if (!p || !e) return err(404, 'not_found', 'environment not found')
  if (!F.capsOf(p.id).kv) return err(404, 'capability_disabled', 'kv is not enabled for this project')
  // ?region= picks one cell of a regional store: '' or the home region is the home cell.
  const cell = VC.resolveCell(p.id, url.searchParams.get('region'))
  if (!cell) return err(404, 'not_found', 'no KV store in that region')
  if (cell.region && e.kind === 'preview') return err(422, 'invalid', 'previews use the home region only', 'region')
  if (cell.status !== 'ready') return err(503, 'unavailable', 'the Valkey instance is not ready')
  const s = (F.kvData[cell.region ? `${e.id}@${cell.region}` : e.id] ??= new Map())
  // Expired keys disappear, like Valkey's.
  for (const [k, v] of s) if (v.expiresAt && v.expiresAt <= Date.now()) s.delete(k)
  return s
}
const kvTtl = (v: F.KvEntry) => (v.expiresAt ? Math.max(1, Math.round((v.expiresAt - Date.now()) / 1000)) : -1)
const kvSize = (v: F.KvEntry) => v.size ?? (v.binary ? b64Size(v.value) : new TextEncoder().encode(v.value).length)
on('GET', KV, (m, _b, url) => {
  const s = kvStore(m, url)
  if (s instanceof Response) return s
  const prefix = url.searchParams.get('prefix') ?? ''
  const limit = Math.min(200, Math.max(1, Number(url.searchParams.get('limit') ?? 50)))
  const from = Number(url.searchParams.get('cursor') || 0)
  const keys = [...s.keys()].filter((k) => k.startsWith(prefix)).sort()
  const page = keys.slice(from, from + limit)
  return json(200, {
    items: page.map((k) => ({ key: k, type: s.get(k)!.type, size: kvSize(s.get(k)!), ttl_seconds: kvTtl(s.get(k)!) })),
    next: from + limit < keys.length ? String(from + limit) : '',
  })
})
on('GET', KV + '/:key', (m, _b, url) => {
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'members only')
  const s = kvStore(m, url)
  if (s instanceof Response) return s
  const key = decodeURIComponent(m[4]!)
  const v = s.get(key)
  if (!v) return err(404, 'not_found', 'key not found')
  return json(200, { key, value: v.value, encoding: v.binary ? 'base64' : 'utf8', ttl_seconds: kvTtl(v) })
})
on('PUT', KV + '/:key', (m, b, url) => {
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'members only')
  const s = kvStore(m, url)
  if (s instanceof Response) return s
  const key = decodeURIComponent(m[4]!)
  if (!key || key.length > 512) return err(422, 'invalid', 'key must be 1–512 bytes', 'key')
  if (typeof b?.value !== 'string') return err(422, 'invalid', 'value is required', 'value')
  if (b.encoding !== 'utf8' && b.encoding !== 'base64') return err(422, 'invalid', 'encoding must be utf8 or base64', 'encoding')
  const ttl = Number(b.ttl_seconds ?? 0)
  if (!Number.isInteger(ttl) || ttl < 0) return err(422, 'invalid', 'ttl_seconds must be 0 or more', 'ttl_seconds')
  const prev = s.get(key)
  if (prev && prev.type !== 'string') return err(409, 'conflict', `key holds a ${prev.type}`)
  let value = b.value as string
  let binary = b.encoding === 'base64'
  if (binary) {
    try {
      atob(value)
    } catch {
      return err(422, 'invalid', 'value is not valid base64', 'value')
    }
    // Text that came in as base64 is stored (and read back) as text.
    try {
      value = b64ToUtf8(value)
      binary = false
    } catch {
      // stays binary
    }
  }
  s.set(key, { type: 'string', value, binary, expiresAt: ttl > 0 ? Date.now() + ttl * 1000 : undefined })
  const v = s.get(key)!
  return json(200, { key, value: v.value, encoding: v.binary ? 'base64' : 'utf8', ttl_seconds: kvTtl(v) })
})
on('DELETE', KV + '/:key', (m, _b, url) => {
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'members only')
  const s = kvStore(m, url)
  if (s instanceof Response) return s
  s.delete(decodeURIComponent(m[4]!))
  return json(204, undefined)
})

// ---------- queues and alarms ----------
const QENV = '/orgs/:org/projects/:project/environments/:env'
const QUEUES = QENV + '/queues'
const ALARMS = QENV + '/alarms'
const Q_NAME = /^[a-z0-9][a-z0-9_-]{0,62}$/
const Q_RANGES = {
  max_batch_size: [1, 100],
  max_batch_timeout: [0, 60],
  concurrency: [1, 100],
  max_attempts: [1, 20],
  timeout_seconds: [1, 900],
  retention_seconds: [3600, 604800],
} as const

/**
 * The environment, after the capability, role and Valkey checks a route asks for. `url` lets a
 * queue route take `?region=` (a cell of a regional project; alarms live in the home cell).
 */
function qctx(m: RegExpMatchArray, cap: 'queues' | 'alarms', opts: { write?: boolean; data?: boolean; url?: URL } = {}): { envId: string; project: string; region: string; cellStatus: string } | Response {
  const p = capProject(m)
  const e = capabilityScope(m[2]!, m[3])
  if (!p || !e) return err(404, 'not_found', 'environment not found')
  const c = F.capsOf(p.id)
  if (!c[cap]) return err(404, 'capability_disabled', `${cap} is not enabled for this project`)
  if (opts.write && roleOverride === 'viewer') return err(403, 'forbidden', 'members only')
  const cell = VC.resolveCell(p.id, cap === 'queues' ? (opts.url?.searchParams.get('region') ?? null) : null)
  if (!cell) return err(404, 'not_found', 'no KV store in that region')
  if (cell.region && e.kind === 'preview') return err(422, 'invalid', 'previews use the home region only', 'region')
  if (opts.data && cell.status !== 'ready') return err(503, 'unavailable', 'the Valkey instance is not ready')
  return { envId: e.id, project: p.id, region: cell.region, cellStatus: cell.status }
}
const valkeyReady = (project: string) => F.capsOf(project).valkey.status === 'ready'
const consumerName = (id: string) => F.services.find((s) => s.id === id)?.name ?? ''

/** Push queues: whether a healthy consumer instance runs on a node that uses the cell (the worker runs in its service's regions). */
const hasConsumer = (q: F.MockQueueState, region: string): boolean | null => {
  if (q.mode !== 'push') return null
  const where = F.services.find((x) => x.id === q.consumer_service_id)?.deployment_regions ?? []
  return where.length === 0 || where.includes(region)
}

const queueStats = (s: F.MockQueueState) => ({ ready: s.ready, in_flight: s.in_flight, delayed: s.delayed, dead: s.dlq.length, delivered_1h: s.delivered_1h, failed_1h: s.failed_1h })

/**
 * `def` is the queue's definition (the home queue's); `state` the numbers of the cell asked for,
 * `ready` whether that cell can answer (else `stats` is null). A regional project's view adds
 * `region`, `cells` (every cell with its own stats) and `warnings`.
 */
function queueView(def: F.MockQueueState, project: string, envId: string, region = '', state: F.MockQueueState = def, ready = true) {
  const view = {
    name: def.name,
    mode: def.mode,
    consumer_service_id: def.consumer_service_id,
    consumer_service_name: consumerName(def.consumer_service_id),
    path: def.path,
    max_batch_size: def.max_batch_size,
    max_batch_timeout: def.max_batch_timeout,
    concurrency: def.concurrency,
    max_attempts: def.max_attempts,
    timeout_seconds: def.timeout_seconds,
    retention_seconds: def.retention_seconds,
    route_to_consumers: def.route_to_consumers ?? false,
    created_at: def.created_at,
    updated_at: def.updated_at,
    stats: ready ? queueStats(state) : null,
  }
  if (!VC.isRegionalProject(project)) return view
  const cells = VC.cellViews(project).map((c) => ({
    region: c.region,
    home: c.home,
    status: c.status,
    stats: c.status === 'ready' ? queueStats(c.home ? def : F.queueCellState(envId, c.region, def)) : null,
    has_consumer: hasConsumer(def, c.region),
  }))
  const warnings = cells.filter((c) => c.status === 'ready' && c.has_consumer === false).map((c) => `No instance of ${consumerName(def.consumer_service_id)} runs on a node that uses the ${c.region} store; messages sent there wait.`)
  return { ...view, region: region || VC.homeRegionOf(project), cells, warnings }
}

/** Checks the settable fields; the first bad one as a 422. */
function checkQueueFields(b: Record<string, unknown>, project: string): Response | undefined {
  if (b.mode !== undefined && b.mode !== 'push' && b.mode !== 'pull') return err(422, 'invalid', 'mode must be push or pull', 'mode')
  if (b.route_to_consumers !== undefined && typeof b.route_to_consumers !== 'boolean') return err(422, 'invalid', 'route_to_consumers must be true or false', 'route_to_consumers')
  for (const [k, [lo, hi]] of Object.entries(Q_RANGES)) {
    const v = b[k]
    if (v === undefined) continue
    if (typeof v !== 'number' || !Number.isInteger(v) || v < lo || v > hi) return err(422, 'invalid', `${k} must be ${lo}–${hi}`, k)
  }
  if (b.consumer_service_id !== undefined && b.consumer_service_id !== '') {
    const s = F.services.find((x) => x.id === b.consumer_service_id && x.project_id === project)
    if (!s || s.source.type === 'database') return err(422, 'invalid', 'consumer_service_id must be a service of the project (not a database)', 'consumer_service_id')
  }
  if (b.path !== undefined && b.path !== '' && (typeof b.path !== 'string' || !b.path.startsWith('/') || b.path.length > 512))
    return err(422, 'invalid', 'path must start with / and be at most 512 bytes', 'path')
  return undefined
}

/** `def` is the queue's definition (the home queue); `q` the state of the cell `?region=` names (the same object for home). */
function findQueue(m: RegExpMatchArray, url: URL, opts: { write?: boolean; data?: boolean } = {}) {
  const c = qctx(m, 'queues', { ...opts, url })
  if (c instanceof Response) return c
  const def = F.queueEnv(c.envId).get(decodeURIComponent(m[4]!))
  if (!def) return err(404, 'not_found', 'queue not found')
  const q = c.region ? F.queueCellState(c.envId, c.region, def) : def
  return { ...c, def, q, ready: c.cellStatus === 'ready' }
}

function pageOf<T>(items: T[], url: URL) {
  const limit = Math.min(200, Math.max(1, Number(url.searchParams.get('limit') ?? 50)))
  const from = Number(url.searchParams.get('cursor') || 0)
  return { items: items.slice(from, from + limit), next: from + limit < items.length ? String(from + limit) : '' }
}

const msgView = ({ size: _s, ...x }: F.MockDead | F.MockMessage & { size?: number }) => x
const deadView = (x: F.MockDead) => ({
  id: x.id,
  ...(x.key ? { key: x.key } : {}),
  attempts: x.attempts,
  reason: x.reason,
  last_status: x.last_status,
  last_error: x.last_error,
  published_at: x.published_at,
  dead_at: x.dead_at,
  size: x.size,
})

/** {ids} or {all: true}; the ids picked from `list` (unknown ones ignored). */
function pick(list: F.MockDead[], b: any): F.MockDead[] | Response {
  if (b?.all === true) return [...list]
  if (!Array.isArray(b?.ids) || b.ids.length === 0) return err(422, 'invalid', 'ids or all is required', 'ids')
  const want = new Set(b.ids as string[])
  return list.filter((x) => want.has(x.id))
}

on('GET', QUEUES, (m, _b, url) => {
  const c = qctx(m, 'queues', { url })
  if (c instanceof Response) return c
  const items = [...F.queueEnv(c.envId).values()]
    .sort((a, b) => a.name.localeCompare(b.name))
    .map((q) => queueView(q, c.project, c.envId, c.region, c.region ? F.queueCellState(c.envId, c.region, q) : q, c.cellStatus === 'ready'))
  return json(200, { items, next: '' })
})
on('POST', QUEUES, (m, b) => {
  const c = qctx(m, 'queues', { write: true })
  if (c instanceof Response) return c
  const qs = F.queueEnv(c.envId)
  if (typeof b?.name !== 'string' || !Q_NAME.test(b.name)) return err(422, 'invalid', 'name must match ^[a-z0-9][a-z0-9_-]{0,62}$', 'name')
  if (qs.has(b.name)) return err(409, 'conflict', `a queue named ${b.name} already exists in this environment`, 'name')
  if (qs.size >= 20) return err(429, 'quota_exceeded', 'limit of 20 queues per environment')
  const bad = checkQueueFields(b, c.project)
  if (bad) return bad
  const mode = b.mode ?? 'push'
  if (mode === 'push' && !b.consumer_service_id) return err(422, 'invalid', 'a push queue needs consumer_service_id', 'consumer_service_id')
  if (mode === 'push' && !b.path) return err(422, 'invalid', 'a push queue needs a path', 'path')
  const at = new Date().toISOString()
  const q = F.qstateNew({
    name: b.name,
    mode,
    consumer_service_id: mode === 'push' ? b.consumer_service_id : '',
    path: mode === 'push' ? b.path : '',
    ...Object.fromEntries(Object.keys(Q_RANGES).filter((k) => b[k] !== undefined).map((k) => [k, b[k]])),
    route_to_consumers: b.route_to_consumers === true,
    created_at: at,
    updated_at: at,
  })
  qs.set(q.name, q)
  return json(201, queueView(q, c.project, c.envId))
})
on('GET', QUEUES + '/:name', (m, _b, url) => {
  const r = findQueue(m, url)
  if (r instanceof Response) return r
  return json(200, { ...queueView(r.def, r.project, r.envId, r.region, r.q, r.ready), series: r.ready ? r.q.series : null })
})
on('PATCH', QUEUES + '/:name', (m, b, url) => {
  const r = findQueue(m, url, { write: true })
  if (r instanceof Response) return r
  if (b?.name !== undefined && b.name !== r.q.name) return err(422, 'invalid', 'name cannot change', 'name')
  const bad = checkQueueFields(b ?? {}, r.project)
  if (bad) return bad
  const next = { ...r.def, ...b }
  if (next.mode === 'pull') Object.assign(next, { consumer_service_id: '', path: '' })
  else if (!next.consumer_service_id) return err(422, 'invalid', 'a push queue needs consumer_service_id', 'consumer_service_id')
  else if (!next.path) return err(422, 'invalid', 'a push queue needs a path', 'path')
  Object.assign(r.def, next, { updated_at: new Date().toISOString() })
  return json(200, queueView(r.def, r.project, r.envId))
})
on('DELETE', QUEUES + '/:name', (m, _b, url) => {
  const r = findQueue(m, url, { write: true })
  if (r instanceof Response) return r
  F.queueEnv(r.envId).delete(r.q.name)
  return json(204, undefined)
})
on('POST', QUEUES + '/:name/messages', (m, b, url) => {
  const r = findQueue(m, url, { write: true, data: true })
  if (r instanceof Response) return r
  const ct = b?.content_type ?? 'json'
  if (!['json', 'text', 'bytes'].includes(ct)) return err(422, 'invalid', 'content_type must be json, text or bytes', 'content_type')
  if (b?.body === undefined) return err(422, 'invalid', 'body is required', 'body')
  if (ct !== 'json' && typeof b.body !== 'string') return err(422, 'invalid', `a ${ct} body is a string`, 'body')
  const delay = Number(b.delay_seconds ?? 0)
  if (!Number.isInteger(delay) || delay < 0 || delay > 604800) return err(422, 'invalid', 'delay_seconds must be 0–604800', 'delay_seconds')
  const id = F.msgId()
  r.q.messages.set(id, { id, attempts: 0, published_at: new Date().toISOString(), state: delay ? 'delayed' : 'ready', body: b.body, content_type: ct })
  if (delay) r.q.delayed++
  else r.q.ready++
  const last = r.q.series.at(-1)
  if (last) last.published++
  return json(201, { id, deduplicated: false, ...(VC.isRegionalProject(r.project) ? { region: r.region || VC.homeRegionOf(r.project) } : {}) })
})
on('GET', QUEUES + '/:name/messages/:id', (m, _b, url) => {
  const r = findQueue(m, url, { write: true, data: true })
  if (r instanceof Response) return r
  const id = decodeURIComponent(m[5]!)
  const x = r.q.messages.get(id) ?? r.q.dlq.find((d) => d.id === id)
  return x ? json(200, msgView(x)) : err(404, 'not_found', 'message not found')
})
on('GET', QUEUES + '/:name/deliveries', (m, _b, url) => {
  const r = findQueue(m, url, { data: true })
  if (r instanceof Response) return r
  return json(200, { items: r.q.deliveries.slice(0, Math.min(200, Number(url.searchParams.get('limit') ?? 50))), next: '' })
})
on('GET', QUEUES + '/:name/dlq', (m, _b, url) => {
  const r = findQueue(m, url, { data: true })
  if (r instanceof Response) return r
  return json(200, pageOf(r.q.dlq.map(deadView), url))
})
on('POST', QUEUES + '/:name/dlq/replay', (m, b, url) => {
  const r = findQueue(m, url, { write: true, data: true })
  if (r instanceof Response) return r
  const got = pick(r.q.dlq, b)
  if (got instanceof Response) return got
  const ids = new Set(got.map((x) => x.id))
  r.q.dlq = r.q.dlq.filter((x) => !ids.has(x.id))
  r.q.ready += got.length
  return json(200, { replayed: got.length })
})
on('POST', QUEUES + '/:name/dlq/purge', (m, b, url) => {
  const r = findQueue(m, url, { write: true, data: true })
  if (r instanceof Response) return r
  const got = pick(r.q.dlq, b)
  if (got instanceof Response) return got
  const ids = new Set(got.map((x) => x.id))
  r.q.dlq = r.q.dlq.filter((x) => !ids.has(x.id))
  return json(200, { purged: got.length })
})

function alarmView(envId: string, project: string, url?: URL) {
  const a = F.alarmEnv(envId)
  const ready = valkeyReady(project)
  const pending = [...a.pending].sort((x, y) => x.scheduled_time.localeCompare(y.scheduled_time)).map(({ data: _d, ...x }) => x)
  const page = ready && url ? pageOf(pending, url) : { items: ready ? pending.slice(0, 50) : [], next: '' }
  return {
    target: a.target ? { ...a.target, consumer_service_name: consumerName(a.target.consumer_service_id) } : null,
    stats: ready ? { ready: 0, in_flight: 0, delayed: a.pending.length, dead: a.dead.length, delivered_1h: a.delivered_1h, failed_1h: a.failed_1h } : null,
    ...page,
  }
}
on('GET', ALARMS, (m, _b, url) => {
  const c = qctx(m, 'alarms')
  if (c instanceof Response) return c
  return json(200, alarmView(c.envId, c.project, url))
})
on('PUT', ALARMS + '/target', (m, b) => {
  const c = qctx(m, 'alarms', { write: true })
  if (c instanceof Response) return c
  if (!b?.consumer_service_id) return err(422, 'invalid', 'consumer_service_id is required', 'consumer_service_id')
  if (!b?.path) return err(422, 'invalid', 'path is required', 'path')
  const bad = checkQueueFields({ consumer_service_id: b.consumer_service_id, path: b.path, timeout_seconds: b.timeout_seconds }, c.project)
  if (bad) return bad
  F.alarmEnv(c.envId).target = { consumer_service_id: b.consumer_service_id, path: b.path, timeout_seconds: b.timeout_seconds ?? 30, updated_at: new Date().toISOString() }
  return json(200, alarmView(c.envId, c.project))
})
on('DELETE', ALARMS + '/target', (m) => {
  const c = qctx(m, 'alarms', { write: true })
  if (c instanceof Response) return c
  F.alarmEnv(c.envId).target = null
  return json(204, undefined)
})
on('GET', ALARMS + '/deliveries', (m, _b, url) => {
  const c = qctx(m, 'alarms', { data: true })
  if (c instanceof Response) return c
  return json(200, { items: F.alarmEnv(c.envId).deliveries.slice(0, Math.min(200, Number(url.searchParams.get('limit') ?? 50))), next: '' })
})
on('GET', ALARMS + '/dead', (m, _b, url) => {
  const c = qctx(m, 'alarms', { data: true })
  if (c instanceof Response) return c
  return json(200, pageOf(F.alarmEnv(c.envId).dead.map(deadView), url))
})
on('GET', ALARMS + '/messages/:id', (m) => {
  const c = qctx(m, 'alarms', { write: true, data: true })
  if (c instanceof Response) return c
  const a = F.alarmEnv(c.envId)
  const id = decodeURIComponent(m[4]!)
  const d = a.dead.find((x) => x.id === id)
  if (d) return json(200, msgView(d))
  const p = a.pending.find((x) => x.id === id)
  if (p) return json(200, { id: p.id, key: p.key, scheduled_time: p.scheduled_time, attempts: 0, state: 'delayed', body: p.data, content_type: 'json' })
  return err(404, 'not_found', 'alarm not found')
})
for (const op of ['replay', 'purge'] as const)
  on('POST', ALARMS + `/dead/${op}`, (m, b) => {
    const c = qctx(m, 'alarms', { write: true, data: true })
    if (c instanceof Response) return c
    const a = F.alarmEnv(c.envId)
    const got = pick(a.dead, b)
    if (got instanceof Response) return got
    const ids = new Set(got.map((x) => x.id))
    a.dead = a.dead.filter((x) => !ids.has(x.id))
    if (op === 'replay') a.delivered_1h += got.length
    return json(200, op === 'replay' ? { replayed: got.length } : { purged: got.length })
  })
on('DELETE', ALARMS + '/:key', (m) => {
  const c = qctx(m, 'alarms', { write: true, data: true })
  if (c instanceof Response) return c
  const a = F.alarmEnv(c.envId)
  const key = decodeURIComponent(m[4]!)
  const i = a.pending.findIndex((x) => x.key === key)
  if (i < 0) return err(404, 'not_found', 'no pending alarm with that key')
  a.pending.splice(i, 1)
  return json(204, undefined)
})

// ---------- cron ----------
// ?cron=on → cron is on for prj_shop (its jobs are listed read-only while it is off).
if (flag('cron', 'off') === 'on') F.capsOf('prj_shop').cron = true
const CRON = '/orgs/:org/projects/:project/cron'
const CRON_NAME = /^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$/
const cronActive = (r: F.CronRunRow) => r.status === 'queued' || r.status === 'running'
function cronSettle(r: F.CronRunRow) {
  const t = Date.now()
  if (r.status === 'queued' && r.startsAt && t >= r.startsAt) Object.assign(r, { status: 'running', started_at: new Date(r.startsAt).toISOString() })
  if (r.status === 'running' && r.endsAt && t >= r.endsAt) {
    const start = Date.parse(r.started_at ?? new Date(r.endsAt).toISOString())
    Object.assign(r, { status: 'succeeded', finished_at: new Date(r.endsAt).toISOString(), duration_ms: r.endsAt - start, ...r.outcome })
    r.endsAt = undefined
  }
  return r
}
function cronScope(m: RegExpMatchArray, envId?: string | null): { p: (typeof F.projects)[number]; env: (typeof F.environments)[number] } | Response {
  const p = capProject(m)
  if (!p) return err(404, 'not_found', 'project not found')
  const env = capabilityScope(p.id, envId)
  if (!env) return err(404, 'not_found', 'environment not found')
  return { p, env }
}
const cronLive = (svc: string, env: string) => F.deployments.some((d) => d.service_id === svc && d.environment_id === env && d.status === 'live')
function cronPaused(j: F.CronJobRow, env: string): string {
  const s = F.services.find((x) => x.id === j.service_id)
  if (!F.capsOf(j.project_id).cron) return 'capability_disabled'
  if (!j.enabled) return 'disabled'
  if (j.target.kind === 'command' && s?.stateful && s.volumes?.length) return 'stateful_volumes'
  if (j.target.kind === 'http' && !s?.port) return 'no_port'
  if (s?.paused) return 'service_paused'
  if (!cronLive(j.service_id, env)) return 'no_deployment'
  return ''
}
const cronRunsOf = (job: string, env: string) =>
  F.cronRuns
    .filter((r) => r.job_id === job && r.environment_id === env)
    .map(cronSettle)
    .sort((a, b) => Date.parse(b.started_at ?? b.scheduled_at ?? '') - Date.parse(a.started_at ?? a.scheduled_at ?? ''))
const cronRunView = ({ project_id: _p, startsAt: _s, endsAt: _e, outcome: _o, ...r }: F.CronRunRow) => r
function cronView(j: F.CronJobRow, env: string) {
  const paused = cronPaused(j, env)
  let next: string | undefined
  if (!paused) {
    try {
      next = nextRuns(parseSchedule(j.schedule), new Date(), 1)[0]?.toISOString()
    } catch {
      // stored schedules always parse
    }
  }
  const last = cronRunsOf(j.id, env)[0]
  return {
    ...j,
    service_name: F.services.find((s) => s.id === j.service_id)?.name ?? '',
    paused_reason: paused,
    next_run_at: next ?? '0001-01-01T00:00:00Z',
    last_run: last ? cronRunView(last) : null,
  }
}
function cronJobsIn(project: string, env: (typeof F.environments)[number]) {
  const svcName = (id: string) => F.services.find((s) => s.id === id)?.name ?? ''
  return F.cronJobs
    .filter((j) => j.project_id === project)
    .filter((j) =>
      j.environment_id ? j.environment_id === env.id : env.kind === 'production' || j.previews,
    )
    .sort((a, b) => svcName(a.service_id).localeCompare(svcName(b.service_id)) || a.name.localeCompare(b.name))
}
function cronValidate(b: any, existing?: F.CronJobRow): Response | Partial<F.CronJobRow> {
  const out: Partial<F.CronJobRow> = {}
  if (!existing || b.name !== undefined) {
    if (typeof b.name !== 'string' || !CRON_NAME.test(b.name.trim())) return err(422, 'invalid', "name must be 1-63 letters, digits, '_', '.' or '-', starting with a letter or digit", 'name')
    out.name = b.name.trim()
  }
  if (!existing || b.schedule !== undefined) {
    try {
      parseSchedule(String(b.schedule ?? ''))
    } catch (e) {
      return err(422, 'invalid', (e as Error).message, 'schedule')
    }
    out.schedule = String(b.schedule).trim().split(/\s+/).join(' ')
  }
  if (!existing || b.target !== undefined) {
    const tg = b.target
    if (tg?.kind === 'command') {
      if (!Array.isArray(tg.command) || !tg.command.length || !String(tg.command[0]).trim()) return err(422, 'invalid', 'must not be empty', 'target.command')
      out.target = { kind: 'command', command: tg.command.map(String) }
    } else if (tg?.kind === 'http') {
      if (typeof tg.path !== 'string' || !tg.path.startsWith('/') || /\s/.test(tg.path)) return err(422, 'invalid', 'must start with a single /', 'target.path')
      const method = String(tg.method || 'POST').toUpperCase()
      if (method !== 'POST' && method !== 'GET') return err(422, 'invalid', 'must be POST or GET', 'target.method')
      out.target = { kind: 'http', method, path: tg.path }
    } else return err(422, 'invalid', 'must be command or http', 'target.kind')
  }
  const kind = (out.target ?? existing?.target)!.kind
  if (b.timeout_seconds !== undefined || !existing || out.target) {
    const max = kind === 'command' ? 86_400 : 900
    const v = b.timeout_seconds ?? (existing && !out.target ? existing.timeout_seconds : kind === 'command' ? 3600 : 30)
    if (!Number.isInteger(v) || v < 1 || v > max) return err(422, 'invalid', kind === 'command' ? 'must be between 1 second and 24 hours' : 'must be between 1 second and 15 minutes for an HTTP job', 'timeout_seconds')
    out.timeout_seconds = v
  }
  if (b.previews !== undefined) out.previews = !!b.previews
  if (b.enabled !== undefined) out.enabled = !!b.enabled
  const svc = F.services.find((s) => s.id === (existing?.service_id ?? b.service_id))
  if (kind === 'command' && svc?.stateful && svc.volumes?.length)
    return err(422, 'invalid', `service ${svc.name} is stateful with volumes, so it cannot run command jobs (two processes would write the same volume); use an HTTP target instead`, 'target.kind')
  return out
}
on('GET', CRON + '/jobs', (m, _b, url) => {
  const sc = cronScope(m, url.searchParams.get('environment'))
  if (sc instanceof Response) return sc
  return list(cronJobsIn(sc.p.id, sc.env).map((j) => cronView(j, sc.env.id)))
})
on('POST', CRON + '/jobs', (m, b) => {
  const sc = cronScope(m, b?.environment_id)
  if (sc instanceof Response) return sc
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'members only')
  if (!F.capsOf(sc.p.id).cron) return err(404, 'capability_disabled', 'cron is not enabled for this project')
  const svc = F.services.find((s) => s.id === b?.service_id && s.project_id === sc.p.id)
  if (!svc) return err(404, 'not_found', 'service not found')
  const v = cronValidate(b ?? {})
  if (v instanceof Response) return v
  if (F.cronJobs.some((j) => j.source === 'ui' && j.service_id === svc.id && j.name === v.name)) return err(409, 'conflict', `the service already has a job named ${v.name}`, 'name')
  const count = F.cronJobs.filter((j) => j.project_id === sc.p.id && (j.source === 'ui' || j.environment_id === sc.env.id)).length
  if (count >= 20) return err(429, 'quota_exceeded', 'a project has at most 20 cron jobs')
  const now = new Date().toISOString()
  const job: F.CronJobRow = {
    id: rid('crj'),
    project_id: sc.p.id,
    service_id: svc.id,
    source: 'ui',
    environment_id: sc.env.id,
    enabled: true,
    created_at: now,
    updated_at: now,
    ...(v as Pick<F.CronJobRow, 'name' | 'schedule' | 'target' | 'timeout_seconds'>),
    previews: sc.env.kind === 'preview',
  }
  F.cronJobs.push(job)
  return json(201, cronView(job, sc.env.id))
})
const cronJobOf = (m: RegExpMatchArray) => F.cronJobs.find((j) => j.id === m[3] && j.project_id === m[2])
on('PATCH', CRON + '/jobs/:job', (m, b) => {
  const sc = cronScope(m)
  if (sc instanceof Response) return sc
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'members only')
  if (!F.capsOf(sc.p.id).cron) return err(404, 'capability_disabled', 'cron is not enabled for this project')
  const j = cronJobOf(m)
  if (!j) return err(404, 'not_found', 'job not found')
  if (j.source !== 'ui') return err(409, 'read_only', `this job is defined in ${j.source}; change the file and redeploy`)
  const v = cronValidate(b ?? {}, j)
  if (v instanceof Response) return v
  if (v.name && v.name !== j.name && F.cronJobs.some((x) => x.source === 'ui' && x.service_id === j.service_id && x.name === v.name))
    return err(409, 'conflict', `the service already has a job named ${v.name}`, 'name')
  Object.assign(j, v, { updated_at: new Date().toISOString() })
  return json(200, cronView(j, sc.env.id))
})
on('DELETE', CRON + '/jobs/:job', (m) => {
  const sc = cronScope(m)
  if (sc instanceof Response) return sc
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'members only')
  if (!F.capsOf(sc.p.id).cron) return err(404, 'capability_disabled', 'cron is not enabled for this project')
  const j = cronJobOf(m)
  if (!j) return err(404, 'not_found', 'job not found')
  if (j.source !== 'ui') return err(409, 'read_only', `this job is defined in ${j.source}; change the file and redeploy`)
  F.cronJobs.splice(F.cronJobs.indexOf(j), 1)
  for (let i = F.cronRuns.length - 1; i >= 0; i--) if (F.cronRuns[i]!.job_id === j.id) F.cronRuns.splice(i, 1)
  return json(204, undefined)
})
on('POST', CRON + '/jobs/:job/run', (m, b) => {
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'members only')
  const j = cronJobOf(m)
  if (!j) return err(404, 'not_found', 'job not found')
  const sc = cronScope(m, b?.environment_id || (j.source === 'ui' ? null : j.environment_id))
  if (sc instanceof Response) return sc
  if (!F.capsOf(sc.p.id).cron) return err(404, 'capability_disabled', 'cron is not enabled for this project')
  if (!cronJobsIn(sc.p.id, sc.env).includes(j)) return err(409, 'conflict', 'this job does not run in that environment')
  if (cronRunsOf(j.id, sc.env.id).some(cronActive)) return err(409, 'conflict', 'a run of this job is already queued or running')
  const paused = cronPaused(j, sc.env.id)
  if (paused && paused !== 'disabled') return err(409, 'conflict', `the job cannot run here: ${paused.replace(/_/g, ' ')}`)
  const t = Date.now()
  const r: F.CronRunRow = {
    id: rid('crr'),
    project_id: sc.p.id,
    job_id: j.id,
    job_name: j.name,
    service_id: j.service_id,
    environment_id: sc.env.id,
    trigger: 'manual',
    status: 'queued',
    scheduled_at: new Date(t).toISOString(),
    triggered_by: ME,
    node_id: 'node_tokyo1',
    error: '',
    startsAt: t + 1_200,
    endsAt: t + 6_000,
    outcome: j.target.kind === 'command' ? { exit_code: 0 } : { http_status: 200 },
  }
  F.cronRuns.push(r)
  return json(202, cronRunView(r))
})
on('GET', CRON + '/jobs/:job/runs', (m, _b, url) => {
  const j = cronJobOf(m)
  if (!j) return err(404, 'not_found', 'job not found')
  const sc = cronScope(m, url.searchParams.get('environment'))
  if (sc instanceof Response) return sc
  const limit = Math.min(50, Math.max(1, Number(url.searchParams.get('limit') ?? 20)))
  return list(cronRunsOf(j.id, sc.env.id).slice(0, limit).map(cronRunView))
})
const cronRunOf = (m: RegExpMatchArray) => {
  const r = F.cronRuns.find((x) => x.id === m[3] && x.project_id === m[2])
  return r && cronSettle(r)
}
on('GET', CRON + '/runs/:run', (m) => {
  const r = cronRunOf(m)
  return r ? json(200, cronRunView(r)) : err(404, 'not_found', 'run not found')
})
on('GET', CRON + '/runs/:run/log', (m) => {
  const r = cronRunOf(m)
  if (!r) return err(404, 'not_found', 'run not found')
  let text = F.cronLogFor(r)
  // A manual run prints a line a second while it runs.
  if (r.startsAt && r.status !== 'queued') {
    const secs = Math.floor(((r.status === 'running' ? Date.now() : Date.parse(r.finished_at ?? '')) - r.startsAt) / 1000)
    const head = `==> Started by a member on node tokyo-1\n`
    text = head + Array.from({ length: Math.max(0, Math.min(secs, 8)) }, (_, i) => `step ${i + 1}: processed ${(i + 1) * 128} records\n`).join('') + (r.status === 'running' ? '' : r.status === 'cancelled' ? '==> Cancelled\n' : '==> Exited with code 0\n')
  } else if (r.status === 'queued') text = ''
  return new Response(text, { status: 200, headers: { 'Content-Type': 'text/plain; charset=utf-8' } })
})
on('POST', CRON + '/runs/:run/cancel', (m) => {
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'members only')
  const r = cronRunOf(m)
  if (!r) return err(404, 'not_found', 'run not found')
  if (!cronActive(r)) return err(409, 'conflict', 'the run already finished')
  if (r.status === 'queued') Object.assign(r, { status: 'cancelled', error: 'cancelled before it started', startsAt: undefined, endsAt: undefined })
  else {
    r.endsAt = Date.now() + 800
    r.outcome = { status: 'cancelled', error: 'cancelled by a member', exit_code: null, http_status: null }
  }
  return json(200, cronRunView(r))
})
on('GET', CRON + '/schedule', (m, _b, url) => {
  if (!capProject(m)) return err(404, 'not_found', 'project not found')
  const expr = url.searchParams.get('expr') ?? ''
  const count = Math.min(10, Math.max(1, Number(url.searchParams.get('count') ?? 5)))
  try {
    return json(200, { expr, next: nextRuns(parseSchedule(expr), new Date(), count).map((d) => d.toISOString()) })
  } catch (e) {
    return err(422, 'invalid', (e as Error).message, 'expr')
  }
})

// Tests: another member saves env_shop_pr42 behind the editor's back (409 on the next save).
if (typeof window !== 'undefined')
  (window as unknown as { __berthCfgBump: () => void }).__berthCfgBump = () => {
    const rows = (F.configVersions.env_shop_pr42 ??= [])
    rows.push({ version: (rows.at(-1)?.version ?? 0) + 1, document: { site: { name: 'Bumped' } }, action: 'update', source_version: 0, created_at: new Date().toISOString(), created_by: 'usr_chen' })
  }

// ---------- variables ----------
// Synthetic values for UI tests only; GET remains metadata-only.
on('POST', '/orgs/:org/environments/:env/variables/:variable/reveal', (m) => {
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'members only')
  if (revealMode === 'limited') return new Response(JSON.stringify({ error: { code: 'rate_limited', message: 'too many reveals; try again in a few minutes' } }), { status: 429, headers: { 'Content-Type': 'application/json', 'Retry-After': '120' } })
  if (revealMode === 'fail') return err(500, 'internal', 'reveal failed')
  const v = F.variables.find((v) => v.environment_id === m[2] && v.id === m[3])
  if (!v) return err(404, 'not_found', 'variable not found')
  return json(200, { id: v.id, value: `revealed-fixture-${v.key}` })
})
on('GET', '/orgs/:org/environments/:env/variables', (m) =>
  list(F.variables.filter((v) => v.environment_id === m[2]).map(({ environment_id: _e, ...v }) => v)),
)
on('PUT', '/orgs/:org/environments/:env/variables', (m, b: { items: VariableInput[] }) => {
  for (const it of b.items) {
    if (!validVarKey(it.key)) return err(422, 'invalid', `bad key ${it.key}`, 'key')
    if (!it.value) return err(422, 'invalid', `value required for ${it.key}`, 'value')
  }
  for (const it of b.items) {
    const ex = F.variables.find((v) => v.environment_id === m[2] && v.key === it.key && (v.service_id ?? '') === (it.service_id ?? ''))
    const row = {
      key: it.key,
      last4: it.value.slice(-4),
      service_id: it.service_id || undefined,
      build_time: !!it.build_time,
      updated_at: new Date().toISOString(),
      updated_by: ME,
    }
    if (ex) Object.assign(ex, row)
    else F.variables.push({ ...row, id: rid('var'), environment_id: m[2]! })
  }
  return json(200, { items: [] })
})
// Config files: metadata only, like variables; the mock keeps nothing but the size.
const mockFiles: Array<{ id: string; environment_id: string; service_id: string; path: string; mode: number; uid: number; gid: number; size: number; updated_at: string; updated_by: string }> = []
on('GET', '/orgs/:org/environments/:env/services/:svc/files', (m) => list(mockFiles.filter((f) => f.environment_id === m[2] && f.service_id === m[3])))
on('PUT', '/orgs/:org/environments/:env/services/:svc/files', (m, b: { path: string; content: string; mode?: number; uid?: number; gid?: number }) => {
  if (!b.path?.startsWith('/') || /^\/(proc|sys|dev)(\/|$)/.test(b.path)) return err(422, 'invalid', 'bad path', 'path')
  const ex = mockFiles.find((f) => f.environment_id === m[2] && f.service_id === m[3] && f.path === b.path)
  const row = { path: b.path, mode: b.mode ?? 0o444, uid: b.uid ?? 0, gid: b.gid ?? 0, size: utf8Length(b.content ?? ''), updated_at: new Date().toISOString(), updated_by: ME }
  if (ex) { Object.assign(ex, row); return json(200, ex) }
  const f = { ...row, id: rid('sfl'), environment_id: m[2]!, service_id: m[3]! }
  mockFiles.push(f)
  return json(200, f)
})
on('DELETE', '/orgs/:org/environments/:env/services/:svc/files/:file', (m) => {
  const i = mockFiles.findIndex((x) => x.id === m[4] && x.environment_id === m[2] && x.service_id === m[3])
  if (i < 0) return err(404, 'not_found', 'file not found')
  mockFiles.splice(i, 1)
  return json(204, undefined)
})
on('DELETE', '/orgs/:org/variables/:v', (m) => {
  const i = F.variables.findIndex((x) => x.id === m[2])
  if (i < 0) return err(404, 'not_found', 'variable not found')
  F.variables.splice(i, 1)
  return json(204, undefined)
})
on('POST', '/orgs/:org/environments/:env/variables/copy', (m, b) => {
  const missing: string[] = []
  let copied = 0
  for (const k of b.keys as string[]) {
    const src = F.variables.find((v) => v.environment_id === b.from_environment && v.key === k)
    if (!src) {
      missing.push(k)
      continue
    }
    copied++
    const ex = F.variables.find((v) => v.environment_id === m[2] && v.key === k && v.service_id === src.service_id)
    if (ex) Object.assign(ex, { last4: src.last4, updated_at: new Date().toISOString() })
    else F.variables.push({ ...src, id: rid('var'), environment_id: m[2]!, updated_at: new Date().toISOString() })
  }
  return json(200, { items: [], next: '', copied, missing })
})

// ---------- org variables ----------
// Metadata only; reveal answers a synthetic value, like environment variables.
type MockOrgVar = OrgVariable & { org: string }
const orgVars: MockOrgVar[] = [
  { org: 'org_harbor', id: 'ovr_sentry', key: 'SENTRY_DSN', last4: 'f00d', build_time: true, production: true, previews: true, project_ids: [], service_ids: [], updated_at: '2026-10-01T08:00:00Z', updated_by: ME },
  { org: 'org_harbor', id: 'ovr_stripe', key: 'STRIPE_SECRET_KEY', last4: '9z9z', build_time: false, production: true, previews: false, project_ids: ['prj_shop'], service_ids: [], updated_at: '2026-10-02T08:00:00Z', updated_by: ME },
]
const orgVarView = ({ org: _o, ...v }: MockOrgVar): OrgVariable => v
const orgVarApplies = (v: OrgVariable, svc: { id: string; project_id: string; source: { type: string } }, env: { project_id: string; kind: string }) =>
  svc.source.type !== 'database' && svc.project_id === env.project_id && (env.kind === 'production' ? v.production : v.previews) &&
  ((v.project_ids.length === 0 && v.service_ids.length === 0) || v.project_ids.includes(svc.project_id) || v.service_ids.includes(svc.id))
const orgVarOverride = (key: string, svc: string, env: string): 'service' | 'environment' | undefined => {
  const rows = F.variables.filter((x) => x.environment_id === env && x.key === key)
  return rows.some((x) => x.service_id === svc) ? 'service' : rows.some((x) => !x.service_id) ? 'environment' : undefined
}
const orgVarTargets = (v: OrgVariable) =>
  F.services.flatMap((svc) => F.environments.filter((e) => orgVarApplies(v, svc, e)).map((e) => ({
    service_id: svc.id, service_name: svc.name, project_id: svc.project_id, project_name: F.projects.find((p) => p.id === svc.project_id)?.name ?? svc.project_id,
    environment_id: e.id, environment_name: e.name, environment_kind: e.kind,
    live: F.deployments.some((d) => d.service_id === svc.id && d.environment_id === e.id && d.status === 'live'),
    overridden_by: orgVarOverride(v.key, svc.id, e.id),
  })))
const orgVarOf = (org: string, id: string) => orgVars.find((v) => v.org === org && v.id === id)
on('GET', '/orgs/:org/org-variables', (m) => list(orgVars.filter((v) => v.org === m[1]).sort((a, b) => a.key.localeCompare(b.key)).map(orgVarView)))
const writeOrgVar = (v: MockOrgVar, b: OrgVariableInput) => {
  if (b.value !== undefined) v.last4 = b.value.length >= 20 ? b.value.slice(-4) : b.value.length >= 12 ? b.value.slice(-2) : ''
  for (const k of ['build_time', 'production', 'previews'] as const) if (b[k] !== undefined) v[k] = b[k]!
  if (b.project_ids) v.project_ids = b.project_ids
  if (b.service_ids) v.service_ids = b.service_ids
  if (!v.production && !v.previews) return err(422, 'invalid', 'an org variable must apply to production, previews or both', 'production')
  v.updated_at = new Date().toISOString()
  return null
}
on('POST', '/orgs/:org/org-variables', (m, b: OrgVariableInput) => {
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'members only')
  if (!b.key || !validVarKey(b.key)) return err(422, 'invalid', 'bad key', 'key')
  if (b.value === undefined) return err(422, 'invalid', 'value is required', 'value')
  let v = orgVars.find((x) => x.org === m[1] && x.key === b.key)
  const created = !v
  v ??= { org: m[1]!, id: rid('ovr'), key: b.key, last4: '', build_time: false, production: true, previews: false, project_ids: [], service_ids: [], updated_at: '', updated_by: ME }
  const bad = writeOrgVar(v, b)
  if (bad) return bad
  if (created) orgVars.push(v)
  return json(201, { variable: orgVarView(v), affected: orgVarTargets(v) })
})
on('PATCH', '/orgs/:org/org-variables/:v', (m, b: OrgVariableInput) => {
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'members only')
  const v = orgVarOf(m[1]!, m[2]!)
  if (!v) return err(404, 'not_found', 'org variable not found')
  const bad = writeOrgVar(v, b)
  return bad ?? json(200, { variable: orgVarView(v), affected: orgVarTargets(v) })
})
on('DELETE', '/orgs/:org/org-variables/:v', (m) => {
  const v = orgVarOf(m[1]!, m[2]!)
  if (!v) return err(404, 'not_found', 'org variable not found')
  orgVars.splice(orgVars.indexOf(v), 1)
  return json(200, { affected: orgVarTargets(v) })
})
on('GET', '/orgs/:org/org-variables/:v/affected', (m) => {
  const v = orgVarOf(m[1]!, m[2]!)
  return v ? list(orgVarTargets(v)) : err(404, 'not_found', 'org variable not found')
})
on('POST', '/orgs/:org/org-variables/:v/reveal', (m) => {
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'members only')
  const v = orgVarOf(m[1]!, m[2]!)
  return v ? json(200, { id: v.id, value: `revealed-fixture-${v.key}` }) : err(404, 'not_found', 'org variable not found')
})
on('GET', '/orgs/:org/services/:s/inherited-variables', (m, _b, url) => {
  const svc = F.services.find((x) => x.id === m[2])
  if (!svc) return err(404, 'not_found', 'service not found')
  const envId = url.searchParams.get('environment')
  const env = F.environments.find((e) => envId ? e.id === envId : e.project_id === svc.project_id && e.kind === 'production')
  if (!env) return err(404, 'not_found', 'environment not found')
  return list(orgVars.filter((v) => v.org === m[1] && orgVarApplies(v, svc, env)).map((v) => ({ ...orgVarView(v), overridden_by: orgVarOverride(v.key, svc.id, env.id) })))
})

// ---------- domains ----------
const domainDNSTargets = [{ type: 'CNAME', name: '', value: MOCK_CNAME_TARGET }, ...MOCK_INGRESS.map((a) => ({ ...a, name: '' }))]
on('GET', '/orgs/:org/services/:s/domain-dns-targets', () => list(domainDNSTargets))
on('POST', '/orgs/:org/services/:s/domains/:d/dns-check', (m) => {
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'member role required')
  const domain = F.domains.find((d) => d.id === m[3] && d.service_id === m[2] && d.org_id === m[1])
  if (!domain) return err(404, 'not_found', 'domain not found')
  if (domain.generated) return err(422, 'invalid', 'generated hostnames are not checked')
  return json(200, mockDNSAuto(recheckMockDomain(domain), flag('dnsauto', '')))
})
// ?dnsauto=created|existing|pending|off|no_provider|ambiguous|conflict|failed|no_permission|zone|none
// forces that state for every custom domain; `fixed` keeps the defaults but Retry then succeeds.
on('POST', '/orgs/:org/services/:s/domains/:d/dns-auto', (m, b) => {
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'member role required')
  const domain = F.domains.find((d) => d.id === m[3] && d.service_id === m[2] && d.org_id === m[1])
  if (!domain || domain.generated) return err(404, 'not_found', 'domain not found')
  return json(200, setMockDNSAuto(tickMockDomain(domain), !!b.enabled, flag('dnsauto', '')))
})
on('GET', '/orgs/:org/services/:s/domains', (m, _b, url) => {
  const env = url.searchParams.get('environment')
  return list(F.domains.filter((d) => d.service_id === m[2] && (!env || d.environment_id === env)).map((d) => mockDNSAuto(tickMockDomain(d), flag('dnsauto', ''))))
})
on('POST', '/orgs/:org/services/:s/domains', (m, b) => {
  if (!/^([a-z0-9-]+\.)+[a-z]{2,}$/i.test(b.hostname ?? '')) return err(422, 'invalid', 'invalid hostname', 'hostname')
  if (F.domains.some((d) => d.hostname === b.hostname)) return err(409, 'conflict', 'hostname already in use', 'hostname')
  const d: Domain = {
    id: rid('dom'),
    org_id: m[1]!,
    service_id: m[2]!,
    environment_id: b.environment_id,
    hostname: b.hostname.toLowerCase(),
    generated: false,
    cert_status: 'waiting_dns',
    created_at: new Date().toISOString(),
  }
  d.dns = mockDNS(d.hostname, 'verifying')
  d.state = mockDomainState(d)
  F.domains.push(d)
  return json(201, mockDNSAuto(d, flag('dnsauto', '')))
})
on('DELETE', '/orgs/:org/domains/:d', (m) => {
  const i = F.domains.findIndex((x) => x.id === m[2])
  if (i < 0) return err(404, 'not_found', 'domain not found')
  F.domains.splice(i, 1)
  return json(204, undefined)
})

// ---------- deployments ----------
on('POST', '/orgs/:org/services/:s/deployments', (m, b) => {
  const s = F.services.find((x) => x.id === m[2])
  if (!s) return err(404, 'not_found', 'service not found')
  if (s.paused) return err(409, 'service_paused', 'the service is paused; resume it first')
  if (quotaFull)
    return err(429, 'quota_exceeded', `cannot deploy ${s.name}: the org's configured memory limits total 34816 MB (replicas x memory limit, not memory in use). Reduce replicas or memory limits; the team limit is 32768 MB`)
  const g = release.gate(s.project_id, b.environment_id, 'deploy', b)
  if (g.response) return g.response
  const d = createDeployment(s, b.environment_id, 'manual', undefined, g)
  return json(201, d)
})
on('POST', '/orgs/:org/deployments/:d/rollback', (m, b) => {
  const src = F.deployments.find((x) => x.id === m[2])
  if (!src?.image) return err(409, 'conflict', 'deployment has no image to roll back to')
  const s = F.services.find((x) => x.id === src.service_id)!
  const g = release.gate(s.project_id, src.environment_id, 'rollback', b)
  if (g.response) return g.response
  const d = createDeployment(s, src.environment_id, 'rollback', src, g)
  return json(201, d)
})
on('POST', '/orgs/:org/deployments/:d/cancel', (m) => {
  const d = F.deployments.find((x) => x.id === m[2])
  if (!d) return err(404, 'not_found', 'deployment not found')
  if (['switching', 'live', 'failed', 'superseded', 'cancelled', 'rolled_back'].includes(d.status))
    return err(409, 'conflict', 'too late to cancel: traffic is already switching')
  setStatus(d, 'cancelled', 'Cancelled by 林小舟')
  return json(200, d)
})
on('GET', '/orgs/:org/services/:s/deployments', (m, _b, url) => {
  const env = url.searchParams.get('environment')
  const limit = Number(url.searchParams.get('limit') ?? 20)
  const statuses = url.searchParams.get('status')?.split(',').filter(Boolean) ?? []
  const all = F.deployments
    .filter((d) => d.service_id === m[2] && (!env || d.environment_id === env) && (!statuses.length || statuses.includes(d.status)))
    .sort((a, b) => b.created_at.localeCompare(a.created_at) || b.id.localeCompare(a.id))
  // The cursor is opaque to the client; the mock uses the last id of the previous page.
  const before = url.searchParams.get('before')
  const from = before ? all.findIndex((d) => d.id === before) + 1 : 0
  const items = all.slice(from, from + limit)
  return json(200, { items, next: items.length === limit && from + limit < all.length ? items[items.length - 1]!.id : '' })
})
on('GET', '/orgs/:org/deployments/:d', (m) => {
  if (counters.deploymentDetailsDown) return err(503, 'unavailable', 'deployment details are temporarily unavailable')
  const d = F.deployments.find((x) => x.id === m[2])
  if (!d) return err(404, 'not_found', 'deployment not found')
  return json(200, { deployment: d, events: F.events.get(d.id) ?? [], instances: F.instances.filter((i) => i.deployment_id === d.id) })
})
on('GET', '/orgs/:org/deployments/:d/build-log', (m) => {
  const d = F.deployments.find((x) => x.id === m[2])
  if (!d) return err(404, 'not_found', 'deployment not found')
  const s = F.services.find((x) => x.id === d.service_id)
  let log = F.buildLogs.get(d.id)
  if (log === undefined && !d.logs_pruned && s) log = F.sampleDeployLog(d, s)
  return new Response(log ?? '', { status: 200, headers: { 'Content-Type': 'text/plain' } })
})

on('GET', '/orgs/:org/services/:s/members', (m, _b, url) => {
  const s = F.services.find((x) => x.id === m[2])
  if (!s) return err(404, 'not_found', 'service not found')
  if (!hasDatabaseMembers(s)) return err(422, 'invalid', 'not a clustered database')
  const env = url.searchParams.get('environment') || F.environments.find((e) => e.project_id === s.project_id && e.kind === 'production')?.id
  const instances = F.instances.filter((i) => i.service_id === s.id && i.environment_id === env && i.state === 'healthy')
  return json(200, {
    items: instances.map((i, ordinal) => {
      const node = F.nodes.find((n) => n.id === i.node_id)
      const role = ordinal === 0 ? 'primary' : 'replica'
      return { ordinal, role, node_id: i.node_id, node_name: node?.name ?? '', node_online: node?.status === 'online', instance_id: i.id,
        live: node?.status === 'online' ? { role, ready: true, lag: 0 } : null }
    }),
    lag_unit: s.source.database_kind === 'postgres' ? 'bytes' : ['redis', 'libsql'].includes(s.source.database_kind ?? '') ? '' : 'seconds',
  })
})

// Forced promotion of a PostgreSQL/MySQL replica (the primary's node is offline).
function promotionMembers(s: { source: { database_kind?: string } }, env: string | undefined, svcID: string) {
  const instances = F.instances.filter((i) => i.service_id === svcID && i.environment_id === env && i.state === 'healthy')
  const bytes = s.source.database_kind === 'postgres'
  return instances.map((i, ordinal) => {
    const node = F.nodes.find((n) => n.id === i.node_id)
    return { ordinal, role: ordinal === 0 ? 'primary' : 'replica', node_id: i.node_id, node_name: node?.name ?? '', reachable: ordinal > 0, streaming: false,
      position: ordinal === 0 ? undefined : bytes ? `0/${(0x3000000 - ordinal * 0x100).toString(16).toUpperCase()}` : `u:1-${100 - ordinal}`,
      behind: ordinal > 1 ? (ordinal - 1) * 256 : 0, promotable: ordinal > 0 }
  })
}
on('GET', '/orgs/:org/services/:s/database/promotion', (m, _b, url) => {
  const s = F.services.find((x) => x.id === m[2])
  if (!s) return err(404, 'not_found', 'service not found')
  if (!hasDatabaseMembers(s) || !['postgres', 'mysql'].includes(s.source.database_kind ?? '')) return err(422, 'invalid', 'not a PostgreSQL or MySQL cluster')
  const env = url.searchParams.get('environment') || F.environments.find((e) => e.project_id === s.project_id && e.kind === 'production')?.id
  const unit = s.source.database_kind === 'postgres' ? 'bytes' : 'transactions'
  const members = promotionMembers(s, env, s.id).map((x) => ({ ...x, confirm: x.promotable ? `promote ${s.slug} member ${x.ordinal}${x.behind > 0 ? ` and lose ${x.behind} ${unit}` : ''}` : undefined }))
  return json(200, { kind: s.source.database_kind, unit, primary: 0, primary_node: members[0]?.node_id ?? '', primary_node_name: members[0]?.node_name ?? '', grace_seconds: 120,
    eligible: members.some((x) => x.promotable), blockers: [], members })
})
on('POST', '/orgs/:org/services/:s/database/promote', (m, b) => {
  const s = F.services.find((x) => x.id === m[2])
  if (!s) return err(404, 'not_found', 'service not found')
  const body = (b ?? {}) as { member?: number }
  if (typeof body.member !== 'number') return err(422, 'invalid', 'member is the ordinal of the replica to promote')
  return json(200, { member: body.member, from: 0, loss: 0, unit: 'bytes', reseed: [0], warnings: [] })
})

// ---------- instances (terminal picker) ----------
on('GET', '/orgs/:org/services/:s/instances', (m, _b, url) => {
  const s = F.services.find((x) => x.id === m[2])
  if (!s) return err(404, 'not_found', 'service not found')
  const env =
    url.searchParams.get('environment') ||
    F.environments.find((e) => e.project_id === s.project_id && e.kind === 'production')?.id
  const live = ['starting', 'healthy', 'draining']
  return list(
    F.instances
      .filter((i) => i.service_id === s.id && i.environment_id === env && live.includes(i.state))
      .sort((a, b) => b.created_at.localeCompare(a.created_at))
      .map((i) => {
        const n = F.nodes.find((x) => x.id === i.node_id)
        return {
          id: i.id,
          deployment_id: i.deployment_id,
          node_id: i.node_id,
          node_name: n?.name ?? '',
          node_online: n?.status === 'online',
          state: i.state,
          routed: i.state === 'healthy',
          created_at: i.created_at,
          ...(isClusteredDatabase(s) ? { member: 0, role: 'primary' } : {}),
        }
      }),
  )
})

// Engine-reported diagnostics of an instance (docs/API.md "Instance diagnostics").
on('GET', '/orgs/:org/instances/:i/diagnostics', (m) => {
  const ins = F.instances.find((i) => i.id === m[2] && i.org_id === m[1])
  if (!ins) return err(404, 'not_found', 'instance not found')
  const node = F.nodes.find((n) => n.id === ins.node_id)
  if (!node || node.status !== 'online') return err(503, 'node_offline', 'the instance\'s node is offline')
  const svc = F.services.find((x) => x.id === ins.service_id)
  return json(200, {
    collected_at: new Date().toISOString(),
    state: 'running',
    started_at: ins.created_at,
    restart_count: 1,
    exit_code: 137,
    finished_at: ins.created_at,
    exit_message: `Instance ${ins.id} was killed (exit code 137, usually out of memory; its container memory limit is 512 MB).`,
    oom_killed: false,
    image: svc?.source?.image ?? 'ghcr.io/example/app:1.0',
    image_id: 'sha256:5f1c0d3a9b7e4c2d8a6f1e0b3c5d7a9e1b2c4d6f8a0b1c3d5e7f9a1b3c5d7e9f',
    repo_digests: ['ghcr.io/example/app@sha256:9a8b7c6d5e4f30211a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f7081'],
    entrypoint: ['/app/server'],
    command: ['--config', '/app/config.yml', '--token', '***'],
    runtime: 'runsc',
    mounts: [
      { target: '/app/data', kind: 'volume', name: 'berth-vol-app-data', read_only: false, size_bytes: 48_234_496 },
      { target: '/var/cache', kind: 'anonymous_volume', read_only: false },
      { target: '/tmp', kind: 'tmpfs', read_only: false },
    ],
    ports: [{ container_port: 3456, protocol: 'tcp', host_port: 32768 }],
    memory_usage_bytes: 301_989_888,
    memory_limit_bytes: 536_870_912,
    cpu_milli: 40,
  })
})

// ---------- metrics ----------
on('GET', '/orgs/:org/services/:s/metrics', (m, _b, url) => {
  const s = F.services.find((x) => x.id === m[2])
  if (!s) return err(404, 'not_found', 'service not found')
  const env = url.searchParams.get('environment')
  const ins = F.instances.filter((i) => i.service_id === s.id && (!env || i.environment_id === env))
  const now = Date.now()
  const maxSpan = 1095 * 86_400_000
  const parsedSince = Date.parse(url.searchParams.get('since') ?? '') || now - 3600_000
  const since = Math.max(now - maxSpan, parsedSince)
  const span = Math.max(60_000, now - since)
  if (span > 7 * 86_400_000 + 5 * 60_000) {
    const warm = span > 90 * 86_400_000 + 5 * 60_000
    const resSec = warm ? 86400 : 3600
    const n = Math.min(warm ? 365 : 180, Math.max(2, Math.floor(span / (resSec * 1000))))
    const step = span / n
    const replicaCount = Math.max(1, ins.length)
    const series = Array.from({ length: n }, (_, j) => {
      const t = since + j * step
      const wave = Math.sin(j / 8) * 0.45 + 0.55
      const cpuAvg = Math.round((140 + wave * 240) * (s.resources.cpu_milli / 1000) * replicaCount)
      const memAvg = Math.round(s.resources.memory_mb * (0.42 + 0.08 * Math.sin(j / 12)) * replicaCount)
      return {
        at: new Date(t).toISOString(),
        cpu_milli_avg: cpuAvg,
        cpu_milli_max: Math.round(cpuAvg * 1.45),
        memory_mb_avg: memAvg,
        memory_mb_max: Math.min(s.resources.memory_mb * replicaCount, Math.round(memAvg * 1.2)),
        net_rx_bytes: Math.round((45_000 + wave * 110_000) * (resSec / 60)),
        net_tx_bytes: Math.round((95_000 + wave * 230_000) * (resSec / 60)),
        replicas_avg: replicaCount,
        replicas_max: replicaCount,
        sample_count: Math.round(resSec / 60),
      }
    })
    return json(200, {
      resolution_seconds: resSec,
      tier: warm ? 'warm' : 'hot',
      replicas: series.map((pt) => ({ at: pt.at, replicas: pt.replicas_max })),
      scale_events: [],
      items: [
        {
          instance_id: 'service',
          points: series.map((pt) => ({
            at: pt.at,
            cpu_milli: pt.cpu_milli_avg,
            memory_mb: pt.memory_mb_avg,
            net_rx_bytes: pt.net_rx_bytes,
            net_tx_bytes: pt.net_tx_bytes,
          })),
        },
      ],
      series,
    })
  }
  const n = 60
  const step = span / n
  return list(
    ins.map((i, k) => ({
      instance_id: i.id,
      points: Array.from({ length: n }, (_, j) => {
        const t = since + j * step
        const wave = Math.sin(j / 6 + k) * 0.5 + 0.5
        const spike = j > 38 && j < 44 ? 1.8 : 1
        return {
          at: new Date(t).toISOString(),
          cpu_milli: Math.round((120 + wave * 260 + Math.random() * 60) * spike * (s.resources.cpu_milli / 1000)),
          memory_mb: Math.round(s.resources.memory_mb * (0.38 + 0.08 * Math.sin(j / 15 + k) + j * 0.002)),
          net_rx_bytes: Math.round((40_000 + wave * 120_000 + Math.random() * 20_000) * spike),
          net_tx_bytes: Math.round((90_000 + wave * 260_000 + Math.random() * 40_000) * spike),
        }
      }),
    })),
  )
})

on('GET', '/orgs/:org/services/:s/http-metrics', (m, _b, url) => {
  if (!F.services.some((s) => s.id === m[2])) return err(404, 'not_found', 'service not found')
  if (flag('httpmetrics', '') === 'error') return err(503, 'unavailable', 'metrics unavailable')
  const empty = flag('httpmetrics', '') === 'empty' || url.searchParams.get('environment') !== 'env_shop_prod'
  const stale = flag('httpmetrics', '') === 'stale'
  const now = Date.now()
  const since = Math.max(now - 1095 * 86_400_000, Date.parse(url.searchParams.get('since') ?? '') || now - 3600_000)
  const span = Math.max(60_000, now - since)
  const resolution =
    span > 90 * 86_400_000 + 5 * 60_000
      ? 86400
      : span > 7 * 86_400_000 + 5 * 60_000
        ? 3600
        : span > 86_400_000
          ? 900
          : span > 21_600_000
            ? 300
            : 60
  const tier = span > 90 * 86_400_000 + 5 * 60_000 ? 'warm' : 'hot'
  const end = Math.floor((now - (stale ? 600_000 : 60_000)) / (resolution * 1000)) * resolution * 1000
  const n = Math.max(0, Math.min(1095, Math.floor((end - since) / (resolution * 1000))))
  return json(200, {
    resolution_seconds: resolution,
    tier,
    stale: stale || empty,
    last_sample: empty ? null : new Date(end).toISOString(),
    points: empty
      ? []
      : Array.from({ length: n }, (_, i) => {
          const success = Math.round(1800 + 900 * Math.sin(i / 6))
          const scale = resolution / 60
          const statuses = {
            '200': Math.round(success * scale),
            '302': Math.round(40 * scale),
            '404': Math.round(18 * scale),
            '429': Math.round(6 * scale),
            '500': i % 7 === 0 ? Math.round(12 * scale) : 0,
          }
          const requests = Object.values(statuses).reduce((a, b) => a + b, 0)
          const qps = requests / resolution
          return {
            at: new Date(end - (n - i) * resolution * 1000).toISOString(),
            statuses,
            requests,
            qps,
            ...(resolution >= 3600 ? { peak_qps: Number((qps * 1.45).toFixed(2)) } : {}),
          }
        }).filter((_, i) => flag('httpmetrics', '') !== 'gap' || (i !== n - 6 && i !== n - 5)),
  })
})

const mockEdgeRedirects = new Map<string, Array<{
  id: string; org_id: string; service_id: string; source_path: string; target_url: string; status_code: number; created_by?: string; created_at: string; updated_at: string
}>>([
  ['svc_web', [
    {
      id: 'red_mock_feed',
      org_id: 'org_harbor',
      service_id: 'svc_web',
      source_path: '/blog/feed.xml.bak',
      target_url: '/feed.xml',
      status_code: 301,
      created_by: 'usr_lin',
      created_at: new Date(Date.now() - 86400_000).toISOString(),
      updated_at: new Date(Date.now() - 86400_000).toISOString(),
    },
  ]],
])
let mockRedirectSeq = 1

on('GET', '/orgs/:org/services/:s/edge-traffic', (m, _b, url) => {
  const svc = F.services.find((s) => s.id === m[2])
  if (!svc) return err(404, 'not_found', 'service not found')
  if (flag('edgetraffic', '') === 'error') return err(503, 'unavailable', 'edge traffic unavailable')
  const rawFrom = (url.searchParams.get('from') || '').trim()
  const rawTo = (url.searchParams.get('to') || '').trim()
  let rng: 'today' | '24h' | '7d' | '30d' | '90d' | '180d' | '1y' | '3y' | 'custom' = (url.searchParams.get('range') || 'today') as
    | 'today'
    | '24h'
    | '7d'
    | '30d'
    | '90d'
    | '180d'
    | '1y'
    | '3y'
  if (!rawFrom && !rawTo && !['today', '24h', '7d', '30d', '90d', '180d', '1y', '3y'].includes(rng)) {
    return err(422, 'invalid', 'invalid range')
  }
  let tzOffsetMin = 0
  const rawTz = url.searchParams.get('tz_offset')
  if (rawTz !== null && rawTz.trim() !== '') {
    const parsed = Number(rawTz)
    if (!Number.isInteger(parsed) || parsed < -720 || parsed > 840) {
      return err(422, 'invalid', 'tz_offset must be an integer between -720 and 840 minutes')
    }
    tzOffsetMin = parsed
  }
  const redirects = mockEdgeRedirects.get(svc.id) ?? []
  const now = new Date()
  const curHourMs = Math.floor(now.getTime() / 3600_000) * 3600_000
  const longRangeDays: Partial<Record<typeof rng, number>> = { '30d': 30, '90d': 90, '180d': 180, '1y': 365, '3y': 1095 }
  let bucketSeconds = rng === '1y' || rng === '3y' ? 604800 : rng in longRangeDays ? 86400 : rng === '7d' ? 21600 : 3600
  let fromMs: number
  let toMs: number
  if (rawFrom || rawTo) {
    if (!rawFrom) return err(422, 'invalid', 'from and to must be valid RFC3339 timestamps spanning at most 1095 days', 'from')
    const parsedFrom = Date.parse(rawFrom)
    const parsedTo = rawTo ? Date.parse(rawTo) : curHourMs + 3600_000
    if (Number.isNaN(parsedFrom) || Number.isNaN(parsedTo)) {
      return err(422, 'invalid', 'from and to must be valid RFC3339 timestamps spanning at most 1095 days', 'from')
    }
    const fHour = Math.floor(parsedFrom / 3600_000) * 3600_000
    const tHour = rawTo ? Math.ceil(parsedTo / 3600_000) * 3600_000 : curHourMs + 3600_000
    const spanMs = tHour - fHour
    if (spanMs <= 0 || spanMs > 1096 * 86_400_000) {
      return err(422, 'invalid', 'from and to must be valid RFC3339 timestamps spanning at most 1095 days', 'from')
    }
    rng = 'custom'
    if (spanMs <= 48 * 3600_000) {
      fromMs = fHour
      toMs = tHour
      bucketSeconds = 3600
    } else if (spanMs <= 14 * 86_400_000) {
      fromMs = fHour
      toMs = tHour
      bucketSeconds = 21600
    } else if (spanMs <= 31 * 86_400_000) {
      fromMs = fHour
      toMs = tHour
      bucketSeconds = 86400
    } else {
      fromMs = Math.floor(fHour / 86_400_000) * 86_400_000
      toMs = Math.ceil(tHour / 86_400_000) * 86_400_000
      bucketSeconds = spanMs <= 180 * 86_400_000 ? 86400 : 604800
    }
  } else if (rng === 'today') {
    const localMs = now.getTime() + tzOffsetMin * 60_000
    const localMidnightUtcMs = Math.floor(localMs / 86_400_000) * 86_400_000 - tzOffsetMin * 60_000
    toMs = curHourMs + 3600_000
    fromMs = Math.floor(localMidnightUtcMs / 3600_000) * 3600_000
    if (toMs - fromMs > 24 * 3600_000) fromMs = toMs - 24 * 3600_000
    if (fromMs >= toMs) fromMs = curHourMs
  } else if (rng in longRangeDays) {
    const days = longRangeDays[rng]!
    const localMs = now.getTime() + tzOffsetMin * 60_000
    const localNextMidnightUtcMs = (Math.floor(localMs / 86_400_000) + 1) * 86_400_000 - tzOffsetMin * 60_000
    toMs = Math.ceil(localNextMidnightUtcMs / 3600_000) * 3600_000
    fromMs = toMs - days * 86_400_000
  } else if (rng === '7d') {
    toMs = curHourMs + 3600_000
    fromMs = toMs - 7 * 86_400_000
  } else {
    toMs = curHourMs + 3600_000
    fromMs = toMs - 24 * 3600_000
  }
  const from = new Date(fromMs)
  const to = new Date(toMs)
  const count = Math.max(1, Math.round((toMs - fromMs) / (bucketSeconds * 1000)))
  const empty = flag('edgetraffic', '') === 'empty' || (url.searchParams.get('environment') && url.searchParams.get('environment') !== 'env_shop_prod')
  if (empty) {
    return json(200, {
      range: rng,
      bucket_seconds: bucketSeconds,
      from: from.toISOString(),
      to: to.toISOString(),
      ingress_nodes: 0,
      summary: { requests: 0, pages: 0, visitors: 0, bytes: 0, errors: 0, error_rate: 0, status_2xx: 0, status_3xx: 0, status_4xx: 0, status_5xx: 0, api_requests: 0, bot_requests: 0, monitor_requests: 0, prefetch_requests: 0, asset_requests: 0, asset_bytes: 0, probe_requests: 0 },
      series: Array.from({ length: count }, (_, i) => ({
        at: new Date(from.getTime() + i * bucketSeconds * 1000).toISOString(),
        requests: 0, pages: 0, errors: 0, bytes: 0, status_2xx: 0, status_3xx: 0, status_4xx: 0, status_5xx: 0,
      })),
      top_pages: [],
      top_pages_other: 0,
      broken_links: [],
      broken_links_other: 0,
      top_referrers: [],
      top_referrers_other: 0,
      status_codes: [],
      status_codes_other: 0,
      top_assets: [],
      top_assets_other_requests: 0,
      top_assets_other_bytes: 0,
      top_probes: [],
      top_probes_other: 0,
      redirects,
    })
  }
  const scale =
    rng === 'custom'
      ? Math.max(1, Math.round(((toMs - fromMs) / 86_400_000) * 0.8))
      : rng === 'today'
      ? 1
      : rng === '24h'
        ? 1.45
        : rng === '7d'
          ? 6.8
          : rng === '30d'
            ? 24.5
            : rng === '90d'
              ? 72
              : rng === '180d'
                ? 142
                : rng === '1y'
                  ? 285
                  : 820
  const series = Array.from({ length: count }, (_, i) => {
    const wave = 0.65 + 0.35 * Math.sin(i * 0.72) + 0.18 * Math.cos(i * 1.4)
    const requests = Math.round((560 * wave * scale) / (count / 16))
    const pages = Math.round(requests * 0.394)
    const s3xx = Math.round(requests * 0.046)
    const s4xx = Math.max(0, Math.round(requests * 0.0036))
    const s5xx = i === Math.floor(count * 0.4) || i === Math.floor(count * 0.75) ? Math.max(1, Math.round(2 * (scale > 2 ? 2 : 1))) : 0
    const s2xx = Math.max(0, requests - s3xx - s4xx - s5xx)
    const bytes = requests * 15_600
    return {
      at: new Date(from.getTime() + i * bucketSeconds * 1000).toISOString(),
      requests, pages, errors: s5xx, bytes,
      status_2xx: s2xx, status_3xx: s3xx, status_4xx: s4xx, status_5xx: s5xx,
    }
  })
  const totReq = series.reduce((a, b) => a + b.requests, 0)
  const totPages = series.reduce((a, b) => a + b.pages, 0)
  const tot2xx = series.reduce((a, b) => a + b.status_2xx, 0)
  const tot3xx = series.reduce((a, b) => a + b.status_3xx, 0)
  const tot4xx = series.reduce((a, b) => a + b.status_4xx, 0)
  const tot5xx = series.reduce((a, b) => a + b.status_5xx, 0)
  const totBytes = series.reduce((a, b) => a + b.bytes, 0)
  const assetRequests = Math.round(totReq * 0.31)
  const assetBytes = Math.round(totBytes * 0.76)
  const probeRequests = Math.round(184 * scale)
  const redBySrc = new Map(redirects.map((r) => [r.source_path, r]))
  const brokenTotal = Math.max(3, tot4xx)
  const b1 = Math.max(1, Math.round(brokenTotal * 0.5))
  const b2 = Math.max(1, Math.round(brokenTotal * 0.31))
  const b3 = Math.max(1, brokenTotal - b1 - b2)
  const brokenSeed = [
    { path: '/old-pricing', count: b1 },
    { path: '/docs/v1/install', count: b2 },
    { path: '/blog/feed.xml.bak', count: b3 },
  ]
  const apiRequests = Math.round(totReq * 0.18)
  const botRequests = Math.round(totReq * 0.06)
  const monitorRequests = Math.round(totReq * 0.02)
  const prefetchRequests = Math.round(totReq * 0.015)
  const topPages = [
    { key: '/', count: Math.round(totPages * 0.37) },
    { key: '/pricing', count: Math.round(totPages * 0.19) },
    { key: '/docs/getting-started', count: Math.round(totPages * 0.13) },
    { key: '/blog/:id', count: Math.round(totPages * 0.09) },
    { key: '/changelog', count: Math.round(totPages * 0.06) },
  ]
  const topPagesOther = Math.max(0, totPages - topPages.reduce((a, b) => a + b.count, 0))
  const topReferrers = [
    { key: '(direct)', count: Math.round(totPages * 0.49) },
    { key: 'github.com', count: Math.round(totPages * 0.24) },
    { key: 'news.ycombinator.com', count: Math.round(totPages * 0.13) },
    { key: 'google.com', count: Math.round(totPages * 0.08) },
  ]
  const topReferrersOther = Math.max(0, totPages - topReferrers.reduce((a, b) => a + b.count, 0))
  const statusCodes = [
    { key: '200', count: Math.round(tot2xx * 0.96) },
    { key: '304', count: Math.round(tot3xx * 0.86) },
    { key: '404', count: tot4xx },
    ...(tot5xx > 0 ? [{ key: '502', count: tot5xx }] : []),
  ]
  const statusCodesOther = Math.max(0, totReq - statusCodes.reduce((a, b) => a + b.count, 0))
  return json(200, {
    range: rng,
    bucket_seconds: bucketSeconds,
    from: from.toISOString(),
    to: to.toISOString(),
    ingress_nodes: 2,
    summary: {
      requests: totReq,
      pages: totPages,
      visitors: Math.round(totPages * 0.272),
      bytes: totBytes,
      errors: tot5xx,
      error_rate: totReq > 0 ? Number(((tot5xx / totReq) * 100).toFixed(2)) : 0,
      status_2xx: tot2xx,
      status_3xx: tot3xx,
      status_4xx: tot4xx,
      status_5xx: tot5xx,
      api_requests: apiRequests,
      bot_requests: botRequests,
      monitor_requests: monitorRequests,
      prefetch_requests: prefetchRequests,
      asset_requests: assetRequests,
      asset_bytes: assetBytes,
      probe_requests: probeRequests,
    },
    series,
    top_pages: topPages,
    top_pages_other: topPagesOther,
    broken_links: brokenSeed.map((b) => ({
      path: b.path,
      count: b.count,
      ...(redBySrc.has(b.path) ? { redirect: redBySrc.get(b.path) } : {}),
    })),
    broken_links_other: 0,
    top_referrers: topReferrers,
    top_referrers_other: topReferrersOther,
    status_codes: statusCodes,
    status_codes_other: statusCodesOther,
    top_assets: [
      { path: '/assets/index-D9f2a1.js', requests: Math.round(assetRequests * 0.38), bytes: Math.round(assetBytes * 0.42) },
      { path: '/assets/app-C3e1b4.css', requests: Math.round(assetRequests * 0.28), bytes: Math.round(assetBytes * 0.14) },
      { path: '/assets/hero.webp', requests: Math.round(assetRequests * 0.18), bytes: Math.round(assetBytes * 0.31) },
      { path: '/assets/onest-latin.woff2', requests: Math.round(assetRequests * 0.16), bytes: Math.round(assetBytes * 0.13) },
    ],
    top_assets_other_requests: 0,
    top_assets_other_bytes: 0,
    top_probes: [
      { key: '/.env', count: Math.round(74 * scale) },
      { key: '/wp-login.php', count: Math.round(51 * scale) },
      { key: '/.git/config', count: Math.round(31 * scale) },
      { key: '/xmlrpc.php', count: Math.round(17 * scale) },
      { key: '/phpmyadmin', count: Math.round(11 * scale) },
    ],
    top_probes_other: 0,
    redirects,
  })
})

on('GET', '/orgs/:org/services/:s/redirects', (m) => {
  const svcId = m[2] ?? ''
  if (!F.services.some((s) => s.id === svcId)) return err(404, 'not_found', 'service not found')
  return json(200, { redirects: mockEdgeRedirects.get(svcId) ?? [] })
})

on('POST', '/orgs/:org/services/:s/redirects', (m, body) => {
  const svcId = m[2] ?? ''
  if (!F.services.some((s) => s.id === svcId)) return err(404, 'not_found', 'service not found')
  const normalizeRedirectPath = (raw: string) => {
    const collapsed = raw.replace(/\/+/g, '/')
    if (collapsed.length > 1) return collapsed.replace(/\/+$/, '') || '/'
    return collapsed || '/'
  }
  const rawSrc = String(body?.source_path ?? '').trim()
  const target = String(body?.target_url ?? '').trim()
  const rawCode = body?.status_code
  const code = rawCode === undefined || rawCode === null || rawCode === 0 ? 301 : Number(rawCode)
  if (!rawSrc || rawSrc.length > 512 || !rawSrc.startsWith('/') || /[?#\s]/.test(rawSrc)) {
    return err(422, 'invalid', 'source_path must be a clean path starting with /')
  }
  const src = normalizeRedirectPath(rawSrc)
  if (src === '/_berth' || src.startsWith('/_berth/')) {
    return err(422, 'invalid', 'source_path cannot shadow internal /_berth/ routes')
  }
  if (
    !target ||
    target.length > 2048 ||
    /\s/.test(target) ||
    (!target.startsWith('/') && !target.startsWith('http://') && !target.startsWith('https://')) ||
    target.startsWith('//') ||
    target.startsWith('/\\')
  ) {
    return err(422, 'invalid', 'target_url must be a valid relative path or http(s) URL')
  }
  if (![301, 302, 307, 308].includes(code)) {
    return err(422, 'invalid', 'status_code must be 301, 302, 307 or 308')
  }
  const list = [...(mockEdgeRedirects.get(svcId) ?? [])]
  const idx = list.findIndex((r) => r.source_path === src)
  if (idx < 0 && list.length >= 200) {
    return err(422, 'invalid', 'a service may have at most 200 edge redirects')
  }
  // Reject redirect cycles and chains longer than 10 hops globally (matches panel CheckEdgeRedirectLoop).
  const bySrc = new Map<string, string>()
  for (const r of list) bySrc.set(normalizeRedirectPath(r.source_path), r.target_url)
  bySrc.set(src, target)
  for (const start of bySrc.keys()) {
    const seen = new Set<string>([start])
    let cur = bySrc.get(start) ?? ''
    let exceeded = true
    for (let hop = 1; hop <= 10; hop++) {
      if (!cur.startsWith('/') || cur.startsWith('//') || cur.startsWith('/\\')) {
        exceeded = false
        break
      }
      const rawPath = cur.split(/[?#]/, 1)[0] ?? cur
      const norm = normalizeRedirectPath(rawPath)
      if (seen.has(norm)) return err(422, 'invalid', `redirect creates a loop involving ${norm}`)
      const next = bySrc.get(norm)
      if (!next) {
        exceeded = false
        break
      }
      seen.add(norm)
      cur = next
    }
    if (exceeded) return err(422, 'invalid', 'redirect chain exceeds maximum 10 hops')
  }
  const now = new Date().toISOString()
  let saved
  if (idx >= 0) {
    saved = { ...list[idx]!, target_url: target, status_code: code, updated_at: now }
    list[idx] = saved
  } else {
    saved = {
      id: `red_mock_${mockRedirectSeq++}`,
      org_id: m[1]!,
      service_id: svcId,
      source_path: src,
      target_url: target,
      status_code: code,
      created_by: 'usr_lin',
      created_at: now,
      updated_at: now,
    }
    list.push(saved)
  }
  list.sort((a, b) => a.source_path.localeCompare(b.source_path))
  mockEdgeRedirects.set(svcId, list)
  return json(200, saved)
})

on('DELETE', '/orgs/:org/services/:s/redirects/:r', (m) => {
  const svcId = m[2] ?? ''
  if (!F.services.some((s) => s.id === svcId)) return err(404, 'not_found', 'service not found')
  const list = mockEdgeRedirects.get(svcId) ?? []
  const next = list.filter((r) => r.id !== m[3])
  if (next.length === list.length) return err(404, 'not_found', 'redirect not found')
  mockEdgeRedirects.set(svcId, next)
  return new Response(null, { status: 204 })
})

// ---------- nodes ----------
// ?nodeops=failed|offline seeds a report; ?nodeops=fail makes a requested move fail.
const nodeOpsMode = flag('nodeops', 'ok')
if (nodeOpsMode === 'failed' || nodeOpsMode === 'offline') {
  const n = F.nodes.find((n) => n.id === 'node_tokyo2')!
  n.offline_state = nodeOpsMode
  n.cordoned = true
  n.offline_error = nodeOpsMode === 'failed' ? 'No eligible target has enough capacity.' : ''
  n.offline_report = { node_id: n.id, state: nodeOpsMode, items: [{ org_id: 'org_harbor', service_id: 'svc_web', service_name: 'web', environment_id: 'env_shop_prod', status: nodeOpsMode === 'failed' ? 'failed' : 'moved', ...(nodeOpsMode === 'failed' ? { reason: 'No eligible target has enough capacity.' } : {}) }] }
}
const offlineReadyAt = new Map<string, number>()
on('POST', '/nodes/:n/offline', (m, body) => {
  if (!platformAdmin) return err(403, 'forbidden', 'platform admin required')
  const n = F.nodes.find((n) => n.id === m[1])
  if (!n) return err(404, 'not_found', 'node not found')
  if (body?.confirm !== n.name) return err(422, 'invalid', 'type the exact node name', 'confirm')
  if (n.offline_state === 'moving' || n.offline_state === 'offline') return err(409, 'conflict', 'node is already moving or offline')
  const seen = new Set<string>()
  const items = F.instances.filter((i) => i.node_id === n.id && ['starting', 'healthy', 'draining'].includes(i.state)).flatMap((i) => {
    const s = F.services.find((s) => s.id === i.service_id)
    const key = `${i.service_id}/${i.environment_id}`
    if (!s || seen.has(key)) return []
    seen.add(key)
    return [{ org_id: s.org_id, service_id: s.id, service_name: s.name, environment_id: i.environment_id, status: 'moving' as const }]
  })
  n.cordoned = true
  n.offline_state = 'moving'
  n.offline_error = ''
  n.offline_report = { node_id: n.id, state: 'moving', items }
  offlineReadyAt.set(n.id, Date.now() + 6000)
  return json(200, n)
})
on('POST', '/nodes/:n/online', (m) => {
  if (!platformAdmin) return err(403, 'forbidden', 'platform admin required')
  const n = F.nodes.find((n) => n.id === m[1])
  if (!n) return err(404, 'not_found', 'node not found')
  if (n.offline_state === 'moving') return err(409, 'conflict', 'services are still moving')
  n.offline_state = ''
  n.offline_error = ''
  n.offline_report = null
  n.cordoned = false
  return json(200, n)
})
let panelBackends: string[] = ['http://100.64.0.2:7000']
on('GET', '/nodes/panel-backends', () => platformAdmin ? json(200, { backends: panelBackends }) : err(403, 'forbidden', 'platform admin required'))
on('PUT', '/nodes/panel-backends', (_m, body) => {
  if (!platformAdmin) return err(403, 'forbidden', 'platform admin required')
  const values: unknown = body?.backends
  if (!Array.isArray(values) || values.length > MAX_PANEL_BACKENDS || values.some((v) => typeof v !== 'string' || !isValidPanelBackend(v)) || new Set(values).size !== values.length) return err(422, 'invalid', 'use unique http(s) origins with an explicit port', 'backends')
  panelBackends = values as string[]
  return json(200, { backends: panelBackends })
})
// Control-connection history: tokyo-2 has an unstable link, the rest is quiet.
function nodeConnectivity(id: string) {
  const at = (min: number) => new Date(Date.now() - min * 60_000).toISOString()
  const drop = (leftMin: number, awaySec: number, reason: string, path: 'mesh' | 'public', clean = false) =>
    ({ left_at: at(leftMin), back_at: at(leftMin - awaySec / 60), away_seconds: awaySec, reason, path, clean })
  const recent = id === 'node_tokyo2'
    ? [drop(35, 56, 'DeadlineExceeded: missed heartbeats', 'mesh'), drop(190, 41, 'Unavailable: transport is closing', 'mesh'), drop(600, 12, 'agent closed the stream', 'mesh', true), drop(840, 75, 'DeadlineExceeded: missed heartbeats', 'public')]
    : []
  return { window_seconds: 86400, drops: recent.filter((d) => !d.clean).length, recent }
}
on('GET', '/nodes', () => {
  if (!platformAdmin) return err(403, 'forbidden', 'platform admin required')
  for (const n of F.nodes) {
    if (n.offline_state !== 'moving' || Date.now() < (offlineReadyAt.get(n.id) ?? Infinity)) continue
    n.offline_state = nodeOpsMode === 'fail' ? 'failed' : 'offline'
    n.offline_error = nodeOpsMode === 'fail' ? 'No eligible target has enough capacity.' : ''
    if (n.offline_report) {
      n.offline_report.state = n.offline_state
      for (const item of n.offline_report.items) { item.status = nodeOpsMode === 'fail' ? 'failed' : 'moved'; if (n.offline_error) item.reason = n.offline_error }
    }
  }
  const now = Math.floor(Date.now() / 60e3) * 60e3
  return list(F.nodes.map((n) => ({ ...n, connectivity: nodeConnectivity(n.id), memory: nodeMemoryAt(n, now, Math.round(now / 60e3)), usage: nodeUsageAt(n, Date.now()) })))
})
const ingressReadyAt = new Map<string, number>()
// ?ingress=ok (default) finishes normally. 'activating-error' sticks in the activating phase
// with a transient ingress_error (the UI shows it as a retrying note, not a failure). 'failed'
// goes straight to the terminal failed phase with an error (the UI shows the danger callout).
const ingressMode = flag('ingress', 'ok')
// Backend verification state: when the backends were last checked, and which services the
// migrate-backend action already recreated on their mesh address (their hostnames turn served).
let backendsCheckedAt = Date.now() - 90e3
const migratedBackends = new Set<string>()
let migrateSeq = 0
type MockBackend = { org_id: string; service_id: string; service: string; environment_id: string; instance_id: string; node: string; node_name: string; addr: string; ok: boolean; reason?: string; detail?: string; hint?: string; migrate?: string }
function mockBackend(svc: string, name: string, env: string, id: string, node: string, nodeName: string, addr: string, over: Partial<MockBackend> = {}): MockBackend {
  const migrated = migratedBackends.has(`${svc}|${env}`)
  if (migrated && over.reason === 'loopback_on_node') {
    return { org_id: 'org_harbor', service_id: svc, service: name, environment_id: env, instance_id: id + '-m', node, node_name: nodeName, addr: addr.replace('127.0.0.1', node === 'node_tokyo1' ? '100.64.0.1' : '100.64.0.2'), ok: true }
  }
  return { org_id: 'org_harbor', service_id: svc, service: name, environment_id: env, instance_id: id, node, node_name: nodeName, addr, ok: true, ...over }
}
function backendState(insts: MockBackend[]) {
  const ok = insts.filter((i) => i.ok).length
  return ok === insts.length && insts.length > 0 ? 'served' : ok > 0 ? 'partial' : 'unserved'
}
function mockIngressView(nodeID: string, checked = false) {
  if (!platformAdmin) return err(403, 'forbidden', 'platform admin required')
  const n = F.nodes.find(n => n.id === nodeID)
  if (!n) return err(404, 'not_found', 'node not found')
  if (n.ingress_phase === 'preparing' && Date.now() > (ingressReadyAt.get(n.id) ?? Infinity)) {
    if (ingressMode === 'activating-error') {
      // Not an ingress member until the agent acknowledges the commit.
      n.ingress = false
      n.ingress_phase = 'activating'
      n.ingress_error = 'agent: commit acknowledgement timed out; retrying'
    } else if (ingressMode === 'failed') {
      n.ingress = false
      n.ingress_phase = 'failed'
      n.ingress_error = 'public Traefik has not confirmed routes; retry'
    } else {
      n.ingress = true
      n.ingress_phase = 'ready'
    }
  }
  if (n.ingress_phase !== 'ready') return json(200, { node: n, supported: n.status === 'online', records: [], blocked: [], summary: { switchable: 0, blocked: 0 } })
  const at = new Date(backendsCheckedAt).toISOString()
  const dns = (host: string, kind: string, state: string) => {
    const addresses = checked ? [state === 'cloudflare_proxy' ? '104.16.1.1' : state === 'other_target' ? '203.0.113.10' : '203.0.113.20'] : []
    return { host, kind, type: 'A', value: '203.0.113.20', state: checked ? state : 'unchecked', addresses, check_command: `dig +short '${host.replace('*.', 'berth-check-123.')}' A`, cloudflare_command: 'curl --fail-with-body -X POST "https://api.cloudflare.com/client/v4/zones/$CF_ZONE_ID/dns_records"' }
  }
  const loopback = (svc: string, name: string, env: string, id: string, node: string, nodeName: string, port: number, migrate: 'rolling' | 'restart') =>
    mockBackend(svc, name, env, id, node, nodeName, `127.0.0.1:${port}`, { ok: false, reason: 'loopback_on_node', detail: `published on a loopback address of node ${nodeName}`, migrate })
  const hosts: Array<ReturnType<typeof dns> & { backend: string; checked_at?: string; instances: MockBackend[]; blocking?: string[] }> = [
    { ...dns('berth.example.com', 'panel', 'points_to_node'), backend: 'served', instances: [] },
    { ...dns('*.harbor.preview.example.com', 'preview', 'points_to_node'), backend: 'served', instances: [] },
    { ...dns('evumi-production.harbor.preview.example.com', 'service', 'other_target'), backend: 'served', checked_at: at, instances: [mockBackend('svc_web', 'web', 'env_shop_prod', 'ins_web_1', 'node_tokyo1', 'tokyo-1', '100.64.0.1:32001')] },
    { ...dns('shop.example.com', 'service', 'cloudflare_proxy'), backend: 'served', checked_at: at, instances: [mockBackend('svc_web', 'web', 'env_shop_prod', 'ins_web_1', 'node_tokyo1', 'tokyo-1', '100.64.0.1:32001')] },
    { ...dns('api.example.com', 'service', 'points_to_node'), backend: 'partial', checked_at: at, instances: [
      mockBackend('svc_api', 'api', 'env_shop_prod', 'ins_api_1', 'node_tokyo1', 'tokyo-1', '100.64.0.1:32010'),
      mockBackend('svc_api', 'api', 'env_shop_prod', 'ins_api_2', 'node_home', 'home-nas', '100.64.0.3:32011', { ok: false, reason: 'unreachable', detail: 'dial tcp 100.64.0.3:32011: i/o timeout' }),
    ] },
    { ...dns('legacy.example.com', 'service', 'other_target'), backend: '', checked_at: at, instances: [
      loopback('svc_api', 'api', 'env_shop_staging', 'ins_api_s1', 'node_tokyo1', 'tokyo-1', 32020, 'rolling'),
      loopback('svc_api', 'api', 'env_shop_staging', 'ins_api_s2', 'node_tokyo1', 'tokyo-1', 32021, 'rolling'),
    ] },
    { ...dns('files.example.com', 'service', 'other_target'), backend: '', checked_at: at, instances: [loopback('svc_blog', 'site', 'env_blog_prod', 'ins_site_1', 'node_tokyo1', 'tokyo-1', 32030, 'restart')] },
    { ...dns('web-pr-7.acme.preview.example.com', 'service', 'missing'), backend: '', checked_at: at, instances: [loopback('svc_web', 'web', 'env_pr7', 'ins_web_pr7', 'node_tokyo1', 'tokyo-1', 32040, 'rolling')] },
    { ...dns('*.acme.preview.example.com', 'preview', 'missing'), backend: '', instances: [] },
  ]
  for (const h of hosts) if (h.backend === '' && !h.host.startsWith('*.')) h.backend = backendState(h.instances)
  const acme = hosts.find((h) => h.host === '*.acme.preview.example.com')!
  const blocking = hosts.filter((h) => h.host.endsWith('.acme.preview.example.com') && !h.host.startsWith('*.') && h.backend !== 'served' && h.backend !== 'partial').map((h) => h.host)
  acme.backend = blocking.length ? 'unserved' : 'served'
  if (blocking.length) acme.blocking = blocking
  const records = hosts.filter((h) => h.backend === 'served' || h.backend === 'partial')
  const blocked = hosts.filter((h) => !records.includes(h))
  const count = (state: string) => hosts.filter((h) => h.state === state).length
  const dnsSummary = {
    state: checked ? 'mismatch' : 'unchecked', total: hosts.length, points_to_node: count('points_to_node'), proxy: count('cloudflare_proxy'),
    other_target: count('other_target'), missing: count('missing'), lookup_failed: count('lookup_failed'), unchecked: count('unchecked'),
  }
  return json(200, { node: n, supported: n.status === 'online', records, blocked, summary: { switchable: records.length, blocked: blocked.length }, dns: dnsSummary })
}
on('GET', '/nodes/:n/ingress', (m) => mockIngressView(m[1]!))
on('POST', '/nodes/:n/ingress/dns-check', (m) => mockIngressView(m[1]!, true))
on('POST', '/nodes/:n/ingress/recheck', (m) => { backendsCheckedAt = Date.now(); return mockIngressView(m[1]!) })
on('POST', '/nodes/:n/ingress', (m) => {
  if (!platformAdmin) return err(403, 'forbidden', 'platform admin required')
  const n = F.nodes.find(n => n.id === m[1])
  if (!n) return err(404, 'not_found', 'node not found')
  if (n.ingress || (n.ingress_phase && n.ingress_phase !== 'failed')) return err(409, 'conflict', 'already preparing')
  n.ingress_phase = 'preparing'; n.ingress_error = ''; ingressReadyAt.set(n.id, Date.now() + 2500)
  return json(202, { state: 'preparing' })
})
// Backend migration: recreates the loopback-published instances of a service with the live
// image. A stateful service stops once, so it needs confirm: true (409 needs_confirm otherwise).
on('POST', '/orgs/:org/services/:s/migrate-backend', (m, b) => {
  const s = F.services.find((x) => x.id === m[2])
  if (!s) return err(404, 'not_found', 'service not found')
  const body = (b ?? {}) as { environment_id?: string; confirm?: boolean }
  const env = body.environment_id || F.environments.find((e) => e.project_id === s.project_id && e.kind === 'production')?.id || ''
  const mode = s.stateful || s.strategy === 'recreate' ? 'restart' : 'rolling'
  if (migratedBackends.has(`${s.id}|${env}`)) return err(409, 'conflict', 'nothing to migrate: every instance of this service already publishes on its node\'s mesh address')
  const target = { org_id: m[1], service_id: s.id, service: s.name, environment_id: env, mode, instances: [], total: mode === 'restart' ? 1 : 2 }
  if (mode === 'restart' && !body.confirm) {
    return json(409, { error: { code: 'conflict', message: `${s.name} stops once during the migration; repeat with confirm: true` }, ...target, needs_confirm: true, message: `${s.name} runs one copy and keeps its data in volumes, so migrating it stops the service once while the copy is recreated. Repeat with confirm: true to go ahead.` })
  }
  migrateSeq++
  const now = new Date().toISOString()
  const dep: Deployment = { id: `dep_migrate_${migrateSeq}`, org_id: m[1]!, project_id: s.project_id, service_id: s.id, environment_id: env, status: 'queued', trigger: 'migrate', image: s.source.type === 'git' ? `berth/${s.id}:live` : s.source.image, created_by: 'usr_lin', created_at: now }
  F.deployments.unshift(dep)
  F.events.set(dep.id, [{ deployment_id: dep.id, at: now, status: 'queued', message: 'Deployment queued' }])
  setTimeout(() => { dep.status = 'starting'; dep.started_at = new Date().toISOString() }, 300)
  setTimeout(() => { dep.status = 'live'; dep.finished_at = new Date().toISOString(); migratedBackends.add(`${s.id}|${env}`) }, 1200)
  return json(201, { ...target, deployment: dep })
})
const edgeLogHistory = new Map<string, {id:number;at:string;level:string;message:string}[]>()
on('GET', '/nodes/:n/edge-logs', (m, _b, url) => {
  if (!platformAdmin) return err(403, 'forbidden', 'platform admin required')
  const n = F.nodes.find(x => x.id === m[1])
  if (!n) return err(404, 'not_found', 'node not found')
  if (!n.ingress) return err(422, 'invalid', 'Edge logs require an ingress node')
  const messages = ['edge: listener started','edge: routes applied','edge: backend error']
  const before = Number(url.searchParams.get('before')) || 0
  const level = url.searchParams.get('level')
  let logs = edgeLogHistory.get(n.id)
  if (!logs) {
    logs = Array.from({length:450}, (_, i) => ({id:i+1,at:new Date(Date.now()-(450-i)*10000).toISOString(),level:i%3===2?'DEBUG':'INFO',message:messages[i%3]!}))
    edgeLogHistory.set(n.id,logs)
  }
  if (!before && n.status !== 'offline') {
    logs.push({id:logs.at(-1)!.id+1,at:new Date().toISOString(),level:'INFO',message:'edge: routes applied'})
    if (logs.length>1000) logs.shift()
  }
  const filtered=logs.filter(e => (!before || e.id<before) && (!level || e.level===level))
  const entries=filtered.slice(-200)
  return json(200, { state: n.status==='offline'?'offline':'ready', entries, next:filtered.length>200?String(entries[0]!.id):'',retention_days:30,max_mb:30 })
})
on('GET', '/nodes/:n/metrics', (m, _b, url) => {
  if (!platformAdmin) return err(403, 'forbidden', 'platform admin required')
  const n = F.nodes.find((x) => x.id === m[1])
  if (!n) return err(404, 'not_found', 'node not found')
  const now = Date.now()
  const parsed = Date.parse(url.searchParams.get('since') ?? '') || now - 3600_000
  const since = Math.max(parsed, now - 1095 * 86_400_000)
  const span = Math.max(60_000, now - since)
  const resolution = span > 90 * 86_400_000 + 5 * 60_000 ? 86400 : span > 7 * 86_400_000 + 5 * 60_000 ? 3600 : 60
  const tier = span > 90 * 86_400_000 + 5 * 60_000 ? 'warm' : 'hot'
  const pts = nodeMemorySeries(n, since).map((pt) =>
    resolution >= 3600
      ? {
          ...pt,
          used_mb_max: Math.min(pt.total_mb || pt.used_mb, Math.round(pt.used_mb * 1.12)),
          workloads_mb_max: Math.min(pt.total_mb || pt.used_mb, Math.round(pt.workloads_mb * 1.15)),
        }
      : pt,
  )
  return json(200, { resolution_seconds: resolution, tier, points: pts })
})
on('GET', '/nodes/resources', () => platformAdmin ? json(200, mockNodeResources()) : err(403, 'forbidden', 'platform admin required'))
on('POST', '/nodes/join-tokens', (_m, b) => {
  if (enrollOff) return err(503, 'unavailable', 'node enrollment is not configured')
  const token = 'bjt_' + Array.from({ length: 32 }, () => 'abcdefghjkmnpqrstuvwxyz23456789'[Math.floor(Math.random() * 31)]).join('')
  return json(201, {
    token,
    command: `curl -fsSL https://panel.harbor.dev/install.sh | sudo BERTH_TOKEN=${token} BERTH_CA=sha256:9c4e…a71f sh -s --${b.ingress ? ' --ingress' : ''}`,
    expires_at: new Date(Date.now() + 24 * 3600_000).toISOString(),
  })
})
on('PATCH', '/nodes/:n', (m, b) => {
  const n = F.nodes.find((x) => x.id === m[1])
  if (!n) return err(404, 'not_found', 'node not found')
  const body = b ?? {}
  const flags = ['worker', 'builder', 'cordoned'] as const
  if (body.region === undefined && body.public_address === undefined && flags.every((k) => body[k] === undefined)) {
    return err(422, 'invalid', 'send at least one of public_address, worker, builder, cordoned')
  }
  for (const k of flags) {
    if (body[k] !== undefined && typeof body[k] !== 'boolean') return err(422, 'invalid', `${k} must be true or false`, k)
  }
  let publicAddress: string | undefined
  if (body.public_address !== undefined) {
    publicAddress = String(body.public_address).trim().toLowerCase().replace(/\.$/, '')
    if (publicAddress && !/^[0-9a-f:.]+$/.test(publicAddress) && !/^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z][a-z0-9-]*$/.test(publicAddress)) {
      return err(422, 'invalid', 'public_address must be an IP address or a DNS name', 'public_address')
    }
  }
  if(body.region!==undefined){if(body.region!==''&&!/^[a-z][a-z0-9-]{0,31}$/.test(body.region))return err(422,'invalid','invalid region','region');n.region=body.region}
  if (publicAddress !== undefined) n.public_address = publicAddress
  for (const k of flags) if (body[k] !== undefined) n[k] = body[k]
  return json(200, n)
})
on('POST', '/nodes/:n/drain', (m) => {
  if (!platformAdmin) return err(403, 'forbidden', 'platform admin required')
  const n = F.nodes.find((x) => x.id === m[1])
  if (!n) return err(404, 'not_found', 'node not found')
  n.cordoned = true
  const moved: object[] = []
  const blocked: object[] = []
  const seen = new Set<string>()
  for (const i of F.instances) {
    if (i.node_id !== n.id || !['starting', 'healthy', 'draining'].includes(i.state)) continue
    const s = F.services.find((x) => x.id === i.service_id)
    const key = `${i.service_id}/${i.environment_id}`
    if (!s || seen.has(key)) continue
    seen.add(key)
    const item = { org_id: s.org_id, service_id: s.id, service_name: s.name, environment_id: i.environment_id }
    const ext = F.externalAccess[s.id]
    if (s.volumes?.length) blocked.push({ ...item, reason: 'volumes' })
    else if (ext?.enabled && ext.node_id === n.id) blocked.push({ ...item, reason: 'external_access' })
    else moved.push(item)
  }
  return json(200, { moved, blocked })
})

// Each agent's panel endpoint list; an agent too old for the feature never receives one.
let panelEndpoints: string[] = []
let panelRetired: string[] = []
const agentEndpoints: Record<string, string[]> = { node_tokyo2: ['panel-old.harbor.dev:7001'] }
const panelEndpointsView = () => ({
  endpoints: panelEndpoints,
  retired: panelRetired,
  nodes: F.nodes
    .filter((n) => n.status === 'online')
    .map((n) => ({ node_id: n.id, supported: n.version >= '0.4.2', endpoints: agentEndpoints[n.id] ?? [],
      mesh_control_supported: n.version >= '0.4.2', mesh_control: n.version >= '0.4.2' ? '100.64.0.1:7001' : '' })),
  mesh_control: { configured: true, address: '100.64.0.1:7001' },
})
on('GET', '/nodes/panel-endpoints', () => platformAdmin ? json(200, panelEndpointsView()) : err(403, 'forbidden', 'platform admin required'))
on('PUT', '/nodes/panel-endpoints', (_m, b) => {
  if (!platformAdmin) return err(403, 'forbidden', 'platform admin required')
  const list: unknown = b?.endpoints
  if (!Array.isArray(list) || list.length > 8) return err(422, 'invalid', 'endpoints must be a list of at most 8 host:port', 'endpoints')
  for (const e of list) {
    const m = typeof e === 'string' && /^(\[[0-9a-fA-F:.]+\]|[^\s:[\]]+):(\d{1,5})$/.exec(e)
    if (!m || Number(m[2]) < 1 || Number(m[2]) > 65535) return err(422, 'invalid', `${e} is not host:port`, 'endpoints')
  }
  const retired: unknown = b?.retired
  if (retired !== undefined) {
    if (!Array.isArray(retired) || retired.length > 8 || retired.some((e) => typeof e !== 'string' || !/^[^\s:[\]]+:\d{1,5}$/.test(e))) return err(422, 'invalid', 'retired must be a list of at most 8 host:port', 'retired')
    panelRetired = [...(retired as string[])]
  }
  panelEndpoints = [...(list as string[])]
  for (const n of F.nodes) if (n.status === 'online' && n.version >= '0.4.2') agentEndpoints[n.id] = [...panelEndpoints]
  return json(200, panelEndpointsView())
})
on('DELETE', '/nodes/:n', (m) => {
  const i = F.nodes.findIndex((x) => x.id === m[1])
  if (i < 0) return err(404, 'not_found', 'node not found')
  F.nodes.splice(i, 1)
  return json(204, undefined)
})

// ---------- updates (platform admin) ----------
// ?upd=available (default) | uptodate | publishing | unsigned | dev | unavailable | error | token_missing |
//      rolledback | running → the state GET /updates starts in. An upgrade started from the UI
//      walks through the steps on a clock (and the panel is "away" while it restarts).
const updMode = flag('upd', 'available')
const U = structuredClone(F.updateStatus)
if (updMode === 'downloading' || updMode === 'download_failed') {
  U.upgrade = {
    state: updMode === 'downloading' ? 'downloading' : 'failed', target: 'v0.5.0',
    error: updMode === 'download_failed' ? 'Download connection stalled after four attempts' : '',
    download: { asset: 'berth_v0.5.0_linux_amd64.tar.gz', received_bytes: 20 * 1024 * 1024, total_bytes: 50 * 1024 * 1024,
      bytes_per_second: 128 * 1024, attempt: 2, updated_at: F.ago(0) },
  }
}
if (updMode === 'uptodate') Object.assign(U, { latest: U.current, available: false, notes: '' })
if (updMode === 'current_notes') Object.assign(U, { current: U.latest, available: false })
if (updMode === 'publishing') Object.assign(U, { available: false, publishing: true })
if (updMode === 'unsigned') Object.assign(U, { signed: false })
if (updMode === 'dev') Object.assign(U, { current: 'dev', dev: true, available: false })
if (updMode === 'error') Object.assign(U, { available: false, error: 'Public release source is unavailable', error_code: 'network' })
if (updMode === 'rolledback')
  U.last_result = {
    from: 'v0.4.2',
    to: 'v0.5.0',
    ok: false,
    rolled_back: true,
    error: 'migrations failed: 0021_example.sql: near "TABL": syntax error',
    at: F.ago(30),
  }
if (updMode === 'running')
  Object.assign(U, {
    current: 'v0.5.0',
    available: false,
    upgrade: { state: 'agents', target: 'v0.5.0', started_at: F.ago(3), agents: { total: 4, done: 1, failed: 0, node: 'home-nas' } },
  })
// Reconstruct this mock upgrade across the real document reload after a panel restart.
// Store only its clock; credentials and settings stay in memory.
const mockUpgradeKey = `berth_mock_upgrade_${updMode}_${U.latest}`
let upgradeStarted = Number(sessionStorage.getItem(mockUpgradeKey)) || 0
if (upgradeStarted) U.upgrade = { state: 'downloading', target: U.latest, started_at: new Date(upgradeStarted).toISOString() }
const STEP_MS = 1500
function updateState(): UpdateStatus | 'away' {
  if (!upgradeStarted) return U
  const t = Date.now() - upgradeStarted
  const target = U.upgrade.target!
  const steps = ['downloading', 'verifying', 'backing_up', 'installing', 'restarting'] as const
  const i = Math.floor(t / STEP_MS)
  if (i < steps.length) {
    U.upgrade = { ...U.upgrade, state: steps[i]! }
    return U
  }
  if (t < (steps.length + 2) * STEP_MS) return 'away'
  U.current = target
  U.available = false
  const online = U.nodes.filter((n) => n.status === 'online' && n.update !== 'manual')
  const done = Math.min(online.length, Math.floor((t - (steps.length + 2) * STEP_MS) / STEP_MS))
  online.forEach((n, k) => {
    if (k < done) Object.assign(n, { version: target, update: 'current' })
    else if (k === done) n.update = 'updating'
    else n.update = 'pending'
  })
  U.upgrade = {
    ...U.upgrade,
    state: done >= online.length ? 'done' : 'agents',
    agents: { total: online.length, done, failed: 0, node: online[done]?.name },
    finished_at: done >= online.length ? new Date().toISOString() : undefined,
  }
  if (done >= online.length) {
    U.last_result = { from: 'v0.4.2', to: target, ok: true, rolled_back: false, at: new Date().toISOString() }
    upgradeStarted = 0
  }
  return U
}
function updGuard(): Response | null {
  if (!platformAdmin) return err(403, 'forbidden', 'platform admin only')
  if (updMode === 'unavailable') return err(503, 'unavailable', 'updates are not configured')
  return null
}
// upd=stale: the panel starts an agent rollout right after the page loaded, so the page still
// shows home-nas pending; a click is refused and the page must catch up.
let staleRollout = false
const updReply = () => {
  if (updMode === 'stale' && !staleRollout) {
    staleRollout = true
    const s = structuredClone(U)
    U.upgrade = { state: 'agents', target: U.current, started_at: new Date().toISOString(), agents: { total: 1, done: 0, failed: 0, node: 'home-nas' } }
    for (const n of U.nodes) if (n.id === 'node_home') n.update = 'updating'
    return json(200, s)
  }
  const s = updateState()
  if (s === 'away') throw new TypeError('Failed to fetch')
  return json(200, s)
}
on('GET', '/updates', () => updGuard() ?? updReply())
on('POST', '/updates/check', () => {
  const g = updGuard()
  if (g) return g
  U.checked_at = new Date().toISOString()
  return updReply()
})
on('PATCH', '/updates/settings', (_m, b) => {
  const g = updGuard()
  if (g) return g
  for (const k of ['window_start', 'window_end'] as const) {
    if (b[k] !== undefined && !/^([01]\d|2[0-3]):[0-5]\d$/.test(b[k])) return err(422, 'invalid', `${k} must be HH:MM`, k)
  }
  for (const k of ['auto_upgrade', 'window_start', 'window_end', 'prerelease'] as const) {
    if (b[k] !== undefined) (U.settings as unknown as Record<string, unknown>)[k] = b[k]
  }
  return updReply()
})
on('POST', '/updates/upgrade', (_m, b) => {
  const g = updGuard()
  if (g) return g
  if (upgradeStarted || ['downloading', 'verifying', 'backing_up', 'installing', 'restarting', 'agents'].includes(U.upgrade.state))
    return err(409, 'conflict', 'an upgrade is already running')
  if (!U.available || b?.version !== U.latest) return err(409, 'conflict', 'version is not the available update')
  if (!U.signed && !b?.allow_unsigned) return err(422, 'invalid', 'the release is not signed', 'allow_unsigned')
  upgradeStarted = Date.now()
  sessionStorage.setItem(mockUpgradeKey, String(upgradeStarted))
  U.upgrade = { state: 'downloading', target: U.latest, started_at: new Date().toISOString() }
  return json(202, updateState())
})
on('POST', '/updates/agents', (_m, b) => {
  const g = updGuard()
  if (g) return g
  if (U.upgrade.state === 'agents') return err(409, 'conflict', 'an upgrade or agent rollout is already running')
  const ids: string[] | undefined = b?.node_ids
  for (const n of U.nodes) {
    if ((n.update === 'pending' || n.update === 'failed') && (!ids || ids.includes(n.id))) n.update = 'updating'
  }
  return json(202, updateState())
})

// ---------- platform: panel domain ----------
// DNS works like the devserver's fake resolver: names starting "missing." have no records,
// "wrong." resolve to 203.0.113.99, everything else to the ingress node tokyo-1 (198.51.100.20).
// Certificates: a saved domain starts pending and the first GET after the save (the page's
// 5 s poll) moves it to issued, or to failed for names starting "fail."; names starting
// "pending." stay pending. ?pd=pending|failed|ready|switched starts from that state instead.
const PD_BOOTSTRAP = 'http://203.0.113.10:7000'
const pd = {
  domain: '',
  active: '',
  https_only: false,
  cert: { status: 'none' } as { status: string; error?: string; not_after?: string; retry_at?: string },
  /** GETs left before a pending certificate settles. */
  settleIn: 0,
  updated_at: '',
  switched_at: '',
}
const issuedCert = () => ({ status: 'issued', not_after: new Date(Date.now() + 89 * 86400_000).toISOString() })
const failedCert = (d: string) => ({
  status: 'failed',
  error: `acme: error: 403 :: urn:ietf:params:acme:error:unauthorized :: Invalid response from http://${d}/.well-known/acme-challenge/x: 404`,
  retry_at: new Date(Date.now() + 5 * 60_000).toISOString(),
})
{
  const preset = flag('pd', 'none')
  const at = new Date(Date.now() - 3 * 3600_000).toISOString()
  if (preset !== 'none') Object.assign(pd, { domain: preset === 'failed' ? 'fail.harbor.dev' : 'panel.harbor.dev', updated_at: at })
  if (preset === 'pending') Object.assign(pd, { domain: 'pending.harbor.dev', cert: { status: 'pending' } })
  if (preset === 'failed') pd.cert = failedCert(pd.domain)
  if (preset === 'ready' || preset === 'switched') pd.cert = issuedCert()
  if (preset === 'switched') Object.assign(pd, { active: pd.domain, https_only: true, switched_at: at })
}
function pdView() {
  return {
    domain: pd.domain,
    active: pd.active,
    https_only: pd.https_only && !!pd.active,
    panel_url: pd.active ? `https://${pd.active}` : PD_BOOTSTRAP,
    bootstrap_url: PD_BOOTSTRAP,
    cert: pd.domain ? pd.cert : { status: 'none' },
    ...(pd.active && pd.active !== pd.domain ? { active_cert: issuedCert() } : {}),
    ...(ghMode !== 'off' && (pd.domain || pd.active)
      ? { github: { setup_url: `https://${pd.domain || pd.active}/api/v1/github/setup`, webhook_url: `https://${pd.domain || pd.active}/api/v1/github/webhook` } }
      : {}),
    grpc_address: '203.0.113.10:7001',
    updated_at: pd.updated_at || '0001-01-01T00:00:00Z',
    switched_at: pd.switched_at || '0001-01-01T00:00:00Z',
  }
}
function pdDns(domain: string) {
  const expected = [
    { ip: '198.51.100.20', node: 'tokyo-1' },
    { ip: '203.0.113.10', node: '' },
  ]
  if (domain.startsWith('missing.'))
    return { domain, status: 'not_found', resolved: [], expected, message: `${domain} has no A or AAAA records yet; add one pointing to 198.51.100.20` }
  if (domain.startsWith('wrong.'))
    return {
      domain,
      status: 'mismatch',
      resolved: ['203.0.113.99'],
      expected,
      message: `${domain} resolves to 203.0.113.99, not to an ingress node (expected 198.51.100.20 or 203.0.113.10)`,
    }
  return { domain, status: 'ok', resolved: ['198.51.100.20'], expected, message: '' }
}
const pdInvalid = (d: string) =>
  !/^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z][a-z0-9-]*$/.test(d) || d.startsWith('localhost') || /^[0-9.]+$/.test(d)
const pdGuard = () => (platformAdmin ? null : err(403, 'forbidden', 'platform admins only'))
on('GET', '/platform/panel-domain', () => {
  const no = pdGuard()
  if (no) return no
  if (pd.domain && pd.cert.status === 'pending' && !pd.domain.startsWith('pending.') && --pd.settleIn <= 0)
    pd.cert = pd.domain.startsWith('fail.') ? failedCert(pd.domain) : issuedCert()
  return json(200, pdView())
})
on('PUT', '/platform/panel-domain', (_m, b) => {
  const no = pdGuard()
  if (no) return no
  const d = String(b?.domain ?? '').trim().toLowerCase().replace(/\.$/, '')
  if (d !== pd.domain) {
    if (pdInvalid(d)) return err(422, 'invalid', 'domain must be one hostname such as berth.example.com (no scheme, port, IP or wildcard)', 'domain')
    if (F.domains.some((x) => x.hostname === d)) return err(409, 'conflict', "this hostname is already a service's domain; remove it there first")
    const dns = pdDns(d)
    if (!b.skip_dns_check && dns.status !== 'ok') return err(422, 'invalid', dns.message, 'domain')
    Object.assign(pd, { domain: d, cert: { status: 'pending' }, settleIn: 1 })
  }
  if (typeof b?.https_only === 'boolean') {
    if (b.https_only && !pd.active) return err(422, 'invalid', 'switch the panel to the domain before redirecting other addresses to it', 'https_only')
    pd.https_only = b.https_only
  }
  pd.updated_at = new Date().toISOString()
  return json(200, pdView())
})
on('DELETE', '/platform/panel-domain', () => {
  const no = pdGuard()
  if (no) return no
  Object.assign(pd, { domain: '', active: '', https_only: false, cert: { status: 'none' }, updated_at: '', switched_at: '' })
  return json(204, undefined)
})
on('POST', '/platform/panel-domain/switch', () => {
  const no = pdGuard()
  if (no) return no
  if (!pd.domain) return err(409, 'conflict', 'no panel domain is set')
  if (pd.domain === pd.active) return err(409, 'conflict', 'the panel already uses this domain')
  if (pd.cert.status !== 'issued') return err(409, 'conflict', 'the domain has no certificate yet; wait until it is issued')
  Object.assign(pd, { active: pd.domain, switched_at: new Date().toISOString() })
  return json(200, pdView())
})
on('POST', '/platform/panel-domain/dns-check', (_m, b) => {
  const no = pdGuard()
  if (no) return no
  const d = String(b?.domain ?? '').trim().toLowerCase().replace(/\.$/, '')
  if (pdInvalid(d)) return err(422, 'invalid', 'domain must be one hostname such as berth.example.com (no scheme, port, IP or wildcard)', 'domain')
  return json(200, pdDns(d))
})

// ---------- P2: templates, compose, databases, backups, notifications ----------
const DB = {
  postgres: { version: '17', image: 'postgres:17.11-alpine', port: 5432, url: 'POSTGRES_URL', mem: 512, mount: '/var/lib/postgresql/data', creds: ['POSTGRES_USER', 'POSTGRES_PASSWORD', 'POSTGRES_DB'] },
  mysql: { version: '8.4', image: 'mysql:8.4.13', port: 3306, url: 'MYSQL_URL', mem: 1024, mount: '/var/lib/mysql', creds: ['MYSQL_ROOT_PASSWORD', 'MYSQL_USER', 'MYSQL_PASSWORD', 'MYSQL_DATABASE'] },
  redis: { version: '7', image: 'redis:7.4.11-alpine', port: 6379, url: 'REDIS_URL', mem: 256, mount: '/data', creds: ['REDIS_PASSWORD'] },
  mongodb: { version: '8', image: 'mongo:8.0.34', port: 27017, url: 'MONGODB_URL', mem: 1024, mount: '/data/db', creds: ['MONGO_INITDB_ROOT_USERNAME', 'MONGO_INITDB_ROOT_PASSWORD'] },
  libsql: { version: '0.24', image: 'ghcr.io/tursodatabase/libsql-server:v0.24.33', port: 8080, url: 'LIBSQL_URL', mem: 256, mount: '/var/lib/sqld', creds: ['LIBSQL_AUTH_TOKEN', 'SQLD_AUTH_JWT_KEY', 'SQLD_NODE'] },
} as const
/** Every variable a linked service gets (internal/panel/databases.LinkKeys). */
const linkKeys = (kind: DbKind): string[] => (kind === 'libsql' ? ['LIBSQL_URL', 'LIBSQL_AUTH_TOKEN'] : [DB[kind].url])
type DbKind = keyof typeof DB

function baseService(org: string, project: string, name: string, over: Partial<Service>): Service {
  return {
    id: rid('svc'),
    org_id: org,
    project_id: project,
    slug: name,
    name,
    source: { type: 'image', image: 'nginx' },
    port: 0,
    public: false,
    replicas: 1,
    strategy: 'bluegreen',
    health: { path: '', interval_seconds: 2, timeout_seconds: 2, healthy_threshold: 2, start_timeout_seconds: 120 },
    resources: { cpu_milli: 1000, memory_mb: 512 },
    drain_seconds: 30,
    stop_grace_seconds: 10,
    stateful: false,
    created_at: new Date().toISOString(),
    ...over,
    deployment_regions: over.deployment_regions ?? [],
  }
}

function dbService(org: string, project: string, name: string, kind: DbKind): Service {
  const k = DB[kind]
  return baseService(org, project, name, {
    source: { type: 'database', database_kind: kind, database_version: k.version, image: k.image },
    port: k.port,
    strategy: 'recreate',
    stateful: true,
    health: { path: kind === 'libsql' ? '/health' : '', interval_seconds: 2, timeout_seconds: 2, healthy_threshold: 2, start_timeout_seconds: 120 },
    resources: { cpu_milli: 1000, memory_mb: k.mem },
    volumes: [{ name: 'data', mount_path: k.mount }],
  })
}

const prodOf = (project: string) => F.environments.find((e) => e.project_id === project && e.kind === 'production')!
function addVar(env: string, key: string, service_id: string) {
  F.variables.push({ id: rid('var'), key, last4: Math.random().toString(36).slice(2, 6), service_id, build_time: false, environment_id: env, updated_at: new Date().toISOString(), updated_by: ME })
}
function linkDb(db: Service, target: string) {
  const list = (F.links[db.id] ??= [])
  if (!list.includes(target)) list.push(target)
  // An org-shared database's consumer gets its variables in its own project's production.
  const env = prodOf(F.services.find((x) => x.id === target)?.project_id ?? db.project_id)
  for (const key of linkKeys(db.source.database_kind as DbKind))
    if (!F.variables.some((v) => v.environment_id === env.id && v.service_id === target && v.key === key)) addVar(env.id, key, target)
}
// Databases shared with the org's other projects (PUT .../org-share).
const orgShared = new Set<string>()
const projectOf = (id: string) => F.services.find((x) => x.id === id)?.project_id
function sharedConsumers(s: Service) {
  return (F.links[s.id] ?? [])
    .map((id) => F.services.find((x) => x.id === id))
    .filter((t): t is Service => !!t && t.project_id !== s.project_id)
    .map((t) => ({ service_id: t.id, service_name: t.name, project_id: t.project_id, project_name: F.projects.find((p) => p.id === t.project_id)?.name ?? '' }))
}
function dbView(s: Service) {
  return { ...s, link_to: (F.links[s.id] ?? []).filter((id) => projectOf(id) === s.project_id), org_shared: orgShared.has(s.id), shared_consumers: sharedConsumers(s), backup_hour: F.backupHours[s.id] ?? -1, backup_schedule: mockScheduleView(scheduleOf(s.id)), url_variable: DB[s.source.database_kind as DbKind]?.url ?? '', link_variables: DB[s.source.database_kind as DbKind] ? linkKeys(s.source.database_kind as DbKind) : [] }
}

on('GET', '/orgs/:org/registry-credentials', (m) => roleOverride === 'owner' ? list(F.registryCredentials.filter((credential) => credential.org_id === m[1])) : err(403, 'forbidden', 'owner required'))
// Create, change and delete, so the settings page can be exercised end to end. The password is
// never kept: only its last four characters, as the real API returns them.
on('POST', '/orgs/:org/registry-credentials', (m, b: { name: string; server: string; username: string; password?: string }) => {
  if (roleOverride !== 'owner') return err(403, 'forbidden', 'owner required')
  const now = new Date().toISOString()
  const c = { id: `rcr_${Math.random().toString(36).slice(2, 10)}`, org_id: m[1]!, name: b.name.trim(), server: b.server.trim(), username: b.username.trim(), password_last4: (b.password ?? '').slice(-4), created_at: now, updated_at: now }
  F.registryCredentials.push(c)
  return json(201, c)
})
on('PUT', '/orgs/:org/registry-credentials/:id', (m, b: { name: string; server: string; username: string; password?: string }) => {
  if (roleOverride !== 'owner') return err(403, 'forbidden', 'owner required')
  const c = F.registryCredentials.find((x) => x.id === m[2] && x.org_id === m[1])
  if (!c) return err(404, 'not_found', 'registry credential not found')
  Object.assign(c, { name: b.name.trim(), server: b.server.trim(), username: b.username.trim(), updated_at: new Date().toISOString(), ...(b.password ? { password_last4: b.password.slice(-4) } : {}) })
  return json(200, c)
})
on('DELETE', '/orgs/:org/registry-credentials/:id', (m) => {
  if (roleOverride !== 'owner') return err(403, 'forbidden', 'owner required')
  const i = F.registryCredentials.findIndex((x) => x.id === m[2] && x.org_id === m[1])
  if (i < 0) return err(404, 'not_found', 'registry credential not found')
  F.registryCredentials.splice(i, 1)
  return new Response(null, { status: 204 })
})

// The wizard's early warning: a deterministic stand-in for the anonymous probe. An image whose
// path contains "private" is private, "unreachable" cannot be told, anything else is public.
on('POST', '/orgs/:org/registry/check', (m, b: { image?: string }) => {
  const image = (b?.image ?? '').trim()
  if (!image || /\s/.test(image)) return err(422, 'invalid', 'image is not a valid image reference', 'image')
  const first = image.split('/')[0]!.toLowerCase()
  const host = image.includes('/') && /[.:]|^localhost$/.test(first) ? first : 'docker.io'
  const has_credential = F.registryCredentials.some((c) => c.org_id === m[1] && c.server.toLowerCase() === host)
  if (/unreachable/.test(image)) return json(200, { host, public: 'unknown', has_credential, reason: 'unreachable' })
  return json(200, { host, public: !/private/.test(image), has_credential })
})

on('GET', '/public/templates', () => list(F.templates))
on('GET', '/templates', () => list(F.templates))
on('GET', '/database-catalog', () => json(200, MOCK_DB_CATALOG))
on('GET', '/orgs/:org/services/:s/storage', (m, _b, url) => {
  const s = F.services.find((x) => x.id === m[2] && x.org_id === m[1])
  if (!s) return err(404, 'not_found', 'service not found')
  if (s.source.type !== 'database') return err(422, 'invalid', 'the service is not a database')
  return json(200, mockDbStorage(s, url.searchParams.get('environment') || prodOf(s.project_id).id))
})
on('PUT', '/orgs/:org/services/:s/storage', (m, b, url) => {
  const s = F.services.find((x) => x.id === m[2] && x.org_id === m[1])
  if (!s) return err(404, 'not_found', 'service not found')
  if (s.source.type !== 'database') return err(422, 'invalid', 'the service is not a database')
  const data = s.volumes?.find((x) => x.name === 'data')
  const size = b?.size_gb
  if (!data || !Number.isInteger(size) || size < 1 || size > 16384) return err(422, 'invalid', 'size_gb must be between 1 and 16384', 'size_gb')
  if (size < (data.size_gb ?? 0)) return err(422, 'invalid', `the volume size threshold can only grow (from ${data.size_gb} GB)`, 'volume_size_gb')
  data.size_gb = size
  return json(200, mockDbStorage(s, url.searchParams.get('environment') || prodOf(s.project_id).id))
})
on('POST', '/orgs/:org/projects/:p/templates/:t', (m, b, url) => {
  const tpl = F.templates.find((x) => x.id === m[3])
  if (!tpl) return err(404, 'not_found', 'template not found')
  const vars: Record<string, string> = b?.variables ?? {}
  for (const k of Object.keys(vars)) if (!tpl.variables.some((v) => v.key === k)) return err(422, 'invalid', `unknown variable ${k}`, `variables.${k}`)
  const miss = tpl.variables.find((v) => v.required && !v.generate && !vars[v.key]?.trim())
  if (miss) return err(422, 'invalid', `${miss.key} is required`, `variables.${miss.key}`)
  if (tpl.kind === 'git') {
    if (F.services.some((s) => s.project_id === m[2] && s.source.type === 'worker')) return err(409, 'conflict', 'this project already has a worker')
    const production = prodOf(m[2]!)
    if (url.searchParams.get('dry_run')) return json(200, { services: [], planned: [], warnings: [], environment: production, d2: !!tpl.database })
    // Like the panel: the template's source is copied in once and deployed to production.
    const doc = worker.create(m[1]!, m[2]!, undefined, tpl.database ? 'libsql' : 'none', blogAppFiles)
    if (tpl.database) enableD2(m[2]!, doc.service.id)
    for (const v of tpl.variables) if (vars[v.key]?.trim() || v.generate || v.default) addVar(production.id, v.key, doc.service.id)
    const deployment: Deployment = { id: rid('dep'), org_id: m[1]!, project_id: m[2]!, service_id: doc.service.id, environment_id: production.id, status: 'building', trigger: 'manual', commit_sha: doc.revision, image: '', created_at: new Date().toISOString() }
    F.deployments.unshift(deployment)
    return json(201, { services: [doc.service], warnings: [], d2: !!tpl.database, environment: production, commit: 'a'.repeat(40), deployment })
  }
  const names = [...tpl.services, ...(tpl.database ? [tpl.database.name] : [])]
  const clash = names.find((n) => F.services.some((s) => s.project_id === m[2] && s.slug === n))
  if (clash) return err(409, 'conflict', `a service named ${clash} already exists in the project`)
  const apps = tpl.services.map((n) =>
    baseService(m[1]!, m[2]!, n, { source: { type: 'image', image: tpl.images?.[n] ?? `${n}:latest`, registry_credential_id: b?.registry_credentials?.[n] || undefined }, port: 3000, public: true, stateful: tpl.id !== 'uptime-kuma' ? false : true, volumes: [{ name: `${n}-data`, mount_path: '/data' }] }),
  )
  const db = tpl.database ? dbService(m[1]!, m[2]!, tpl.database.name, tpl.database.kind) : undefined
  const warnings = tpl.id === 'ghost' ? [{ service: 'ghost', key: 'volumes', message: 'volume ghost-content is mounted read-write (read_only is not supported)' }] : []
  if (url.searchParams.get('dry_run')) {
    return json(200, {
      services: [],
      planned: apps.map((s) => ({ service: s, variables: tpl.variables.map((v) => v.key), compose_name: s.name })),
      database: db,
      warnings,
    })
  }
  F.services.push(...apps)
  if (db) {
    F.services.push(db)
    for (const k of DB[db.source.database_kind as DbKind].creds) addVar(prodOf(db.project_id).id, k, db.id)
    for (const a of apps) linkDb(db, a.id)
    F.backupHours[db.id] = -1
  }
  return json(201, { services: apps, database: db, warnings })
})

// A tiny compose reader, just enough for the mock: top-level services, image, ports, volumes,
// environment keys and a few unsupported keys.
function parseCompose(yaml: string) {
  const lines = yaml.split(/\r?\n/)
  const svcs: { name: string; image?: string; ports: string[]; volumes: string[]; env: string[]; keys: string[]; build: boolean; depends: string[] }[] = []
  let inServices = false
  let cur: (typeof svcs)[number] | null = null
  let section = ''
  for (const raw of lines) {
    if (!raw.trim() || raw.trim().startsWith('#')) continue
    const indent = raw.length - raw.trimStart().length
    const line = raw.trim()
    if (indent === 0) {
      inServices = line.startsWith('services:')
      cur = null
      continue
    }
    if (!inServices) continue
    if (indent === 2 && /^[\w.-]+:$/.test(line)) {
      cur = { name: line.slice(0, -1), ports: [], volumes: [], env: [], keys: [], build: false, depends: [] }
      svcs.push(cur)
      continue
    }
    if (!cur) continue
    if (indent === 4) {
      const [k, ...rest] = line.split(':')
      const v = rest.join(':').trim()
      section = k!
      cur.keys.push(k!)
      if (k === 'image') cur.image = v.replace(/^["']|["']$/g, '')
      if (k === 'build') cur.build = true
      if (k === 'ports' && v.startsWith('[')) cur.ports.push(...v.slice(1, -1).split(',').map((x) => x.trim().replace(/^["']|["']$/g, '')))
      if (k === 'depends_on' && v.startsWith('[')) cur.depends.push(...v.slice(1, -1).split(',').map((x) => x.trim()))
      continue
    }
    if (indent >= 6) {
      const item = line.replace(/^-\s*/, '').replace(/^["']|["']$/g, '')
      if (section === 'ports') cur.ports.push(item)
      if (section === 'volumes') cur.volumes.push(item)
      if (section === 'environment') cur.env.push(item.split(/[:=]/)[0]!.trim())
      if (section === 'depends_on') cur.depends.push(item)
    }
  }
  return svcs
}

on('POST', '/orgs/:org/projects/:p/compose', (m, b, url) => {
  const parsed = parseCompose(b?.compose_yaml ?? '')
  if (!parsed.length) return err(422, 'invalid', 'the file has no services')
  const problems: string[] = []
  const warnings: { service?: string; key: string; message: string }[] = []
  const planned = parsed.map((c) => {
    const slug = c.name.toLowerCase().replace(/[^a-z0-9]+/g, '-')
    if (slug !== c.name) warnings.push({ service: c.name, key: 'name', message: `the service is reachable as "${slug}" on the environment network, not "${c.name}"; update references to it` })
    if (!c.image && c.build && !b.repo_url) problems.push(`${c.name}: build-only services need repo_url`)
    for (const v of c.volumes) if (/^[./~]/.test(v)) problems.push(`${c.name}: bind mount ${v.split(':')[0]} is not allowed; use a named volume`)
    let port = 0
    for (const p of c.ports) {
      const parts = p.split(':')
      const target = Number(parts[parts.length - 1])
      if (parts.length > 1) warnings.push({ service: c.name, key: 'ports', message: `host port ${parts[0]} is ignored: Berth never publishes host ports; traffic reaches the container port ${target} through the ingress` })
      if (!port) port = target
    }
    for (const k of c.keys) {
      if (['privileged', 'cap_add', 'network_mode', 'devices'].includes(k)) warnings.push({ service: c.name, key: k, message: `${k} is ignored: ${k === 'privileged' ? 'privileged mode is never allowed' : 'not available to containers'}` })
      if (k === 'restart') warnings.push({ service: c.name, key: 'restart', message: 'restart is not supported and was ignored' })
      if (k === 'env_file') warnings.push({ service: c.name, key: 'env_file', message: "env files are not read; set those variables in the service's variables" })
    }
    if (c.depends.length) warnings.push({ service: c.name, key: 'depends_on', message: `condition service_started on ${c.depends[0]} only orders creation; Berth deploys services independently` })
    const stateful = c.volumes.length > 0
    return {
      service: baseService(m[1]!, m[2]!, slug, {
        source: c.image ? { type: 'image', image: c.image } : { type: 'git', repo_url: b.repo_url, branch: b.branch || 'main' },
        port,
        public: port > 0,
        stateful,
        strategy: stateful ? 'recreate' : 'bluegreen',
        volumes: c.volumes.map((v) => ({ name: v.split(':')[0]!, mount_path: v.split(':')[1] ?? '/data' })),
      }),
      variables: c.env,
      depends_on: c.depends.length ? c.depends : undefined,
      compose_name: c.name,
    }
  })
  if (problems.length) return err(422, 'invalid', problems.join('; '))
  const clash = planned.find((p) => F.services.some((s) => s.project_id === m[2] && s.slug === p.service.slug))
  if (clash) return err(409, 'conflict', 'a service with one of these names already exists in the project')
  if (url.searchParams.get('dry_run')) return json(200, { services: [], planned, warnings })
  for (const p of planned) {
    F.services.push(p.service)
    for (const k of p.variables) addVar(prodOf(m[2]!).id, k, p.service.id)
  }
  return json(201, { services: planned.map((p) => p.service), warnings })
})

on('GET', '/orgs/:org/services/:s/links', (m) => {
  const s = F.services.find((x) => x.id === m[2])
  if (!s) return err(404, 'not_found', 'service not found')
  if (s.source.type !== 'database') return err(422, 'invalid', 'the service is not a database')
  return json(200, dbView(s))
})
on('POST', '/orgs/:org/services/:s/links', (m, b) => {
  const s = F.services.find((x) => x.id === m[2])
  if (!s || s.source.type !== 'database') return err(422, 'invalid', 'the service is not a database')
  const t = F.services.find((x) => x.id === b?.service_id)
  if (!t) return err(404, 'not_found', 'service not found')
  if (t.project_id !== s.project_id && !orgShared.has(s.id)) return err(404, 'not_found', 'service not found')
  if (t.project_id !== s.project_id && t.source.type === 'database') return err(422, 'invalid', 'link applications to databases', 'service_id')
  // One database of a kind across the project boundary, like the panel (LinkConflictError).
  const crossing = t.project_id !== s.project_id
  const other = F.services.find((d) => d.id !== s.id && d.source.type === 'database' && d.source.database_kind === s.source.database_kind &&
    (F.links[d.id] ?? []).includes(t.id) && (crossing || d.project_id !== t.project_id))
  if (other) return err(409, 'conflict', `${t.name} already gets ${DB[s.source.database_kind as DbKind]?.url ?? 'its URL'} from ${other.name}; unlink it first so one database does not overwrite the other's connection variables`)
  linkDb(s, b.service_id)
  return json(200, dbView(s))
})
on('PUT', '/orgs/:org/services/:s/org-share', (m, b) => {
  const s = F.services.find((x) => x.id === m[2])
  if (!s || s.source.type !== 'database') return err(404, 'not_found', 'service not found')
  if (typeof b?.shared !== 'boolean') return err(422, 'invalid', 'shared must be true or false', 'shared')
  if (b.shared) {
    if (s.source.database_kind !== 'postgres' && s.source.database_kind !== 'redis') return err(422, 'invalid', 'only Postgres and Redis databases can be shared with other projects')
    orgShared.add(s.id)
  } else {
    if (sharedConsumers(s).length) return err(409, 'conflict', 'services of other projects are linked to this database; unlink them first')
    orgShared.delete(s.id)
  }
  return json(200, dbView(s))
})
on('GET', '/orgs/:org/shared-databases', (_m, _b, url) => {
  const skip = url.searchParams.get('project')
  return json(200, F.services
    .filter((s) => orgShared.has(s.id) && s.project_id !== skip)
    .map((s) => ({ id: s.id, name: s.name, kind: s.source.database_kind, project_id: s.project_id, project_name: F.projects.find((p) => p.id === s.project_id)?.name ?? '', linked_services: sharedConsumers(s).map((c) => c.service_id) })))
})
on('PUT', '/orgs/:org/services/:s/preview-database', (m, b) => {
  const s = F.services.find((x) => x.id === m[2])
  if (!s || s.source.type !== 'database') return err(404, 'not_found', 'service not found')
  if (b?.mode !== 'shared' && b?.mode !== 'environment') return err(422, 'invalid', 'mode must be shared or environment', 'mode')
  return json(200, { mode: b.mode, previous: '', gateway_port: 7310, rewritten: [], customized: [], redeploy: [], scope_queued: b.mode === 'shared', previews_queued: [] })
})
on('DELETE', '/orgs/:org/services/:s/links/:t', (m) => {
  F.links[m[2]!] = (F.links[m[2]!] ?? []).filter((x) => x !== m[3])
  return json(204, undefined)
})
const mockDeps = new Map<string, { project_id: string; source_service_id: string; target_service_id: string; env_key?: string; created_at: string }>()
on('GET', '/orgs/:org/projects/:p/dependencies', (m, _b, url) => {
  const project = m[2]!
  const envId = url.searchParams.get('environment_id') || F.environments.find((e) => e.project_id === project && e.kind === 'production')?.id || ''
  const declared = [...mockDeps.values()].filter((d) => d.project_id === project)
  return json(200, { environment_id: envId, declared, inferred: [] })
})
on('POST', '/orgs/:org/projects/:p/dependencies', (m, b) => {
  const project = m[2]!
  const src = F.services.find((s) => s.id === b?.source_service_id && s.project_id === project)
  const dst = F.services.find((s) => s.id === b?.target_service_id && s.project_id === project)
  if (!src || !dst) return err(404, 'not_found', 'service not found')
  if (src.id === dst.id) return err(422, 'invalid', 'a service cannot depend on itself', 'target_service_id')
  if (src.source.type === 'database' || dst.source.type === 'database') return err(422, 'invalid', 'use database links for database services', 'target_service_id')
  const envKey = typeof b?.env_key === 'string' ? b.env_key.trim() : ''
  if (envKey) {
    if (!validVarKey(envKey)) {
      return err(422, 'invalid', 'keys match ^[A-Za-z_][A-Za-z0-9_.-]{0,127}$ and must not start with BERTH_', 'env_key')
    }
    if (dst.kind === 'static') {
      return err(422, 'invalid', 'static services have no internal container address', 'env_key')
    }
  }
  const key = `${project}:${src.id}:${dst.id}`
  const existing = mockDeps.get(key)
  const dep = {
    project_id: project,
    source_service_id: src.id,
    target_service_id: dst.id,
    ...(envKey ? { env_key: envKey } : existing?.env_key ? { env_key: existing.env_key } : {}),
    created_at: existing?.created_at ?? new Date().toISOString(),
  }
  mockDeps.set(key, dep)
  return json(200, dep)
})
on('DELETE', '/orgs/:org/projects/:p/dependencies/:src/:dst', (m) => {
  const key = `${m[2]}:${m[3]}:${m[4]}`
  if (!mockDeps.delete(key)) return err(404, 'not_found', 'dependency not found')
  return json(204, undefined)
})
// ?allowlist=off → the database's node reports that it cannot enforce IP allowlists
const allowlistOff = flag('allowlist', 'on') === 'off'
const mockTlsExpiry = new Date(Date.now() + 30 * 86400_000).toISOString()
// ?extclosing=1 → the database's old container still holds a port that was turned off (closing)
const extClosing = flag('extclosing', '0') === '1'
// ?pubip=none → no node reported a public IP and the panel has none either
const pubIPNone = flag('pubip', 'on') === 'none'
// ?legacyports=1 → svc_pg's running container still publishes a pre-TLS plaintext port
const legacyPlaintext = flag('legacyports', '0') === '1'
/** Fake credentials for the reveal mock (never real). */
function mockPassword(seed: string) {
  const a = 'ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789'
  let h = 7
  for (const ch of seed) h = (h * 31 + ch.charCodeAt(0)) >>> 0
  let out = ''
  for (let i = 0; i < 32; i++) {
    h = (h * 1103515245 + 12345) >>> 0
    out += a[h % a.length]
  }
  return out
}
const DB_USERS: Record<DbKind, { user: string; database: string; password: string }> = {
  postgres: { user: 'app', database: 'app', password: 'POSTGRES_PASSWORD' },
  mysql: { user: 'app', database: 'app', password: 'MYSQL_PASSWORD' },
  redis: { user: 'default', database: '', password: 'REDIS_PASSWORD' },
  mongodb: { user: 'root', database: '', password: 'MONGO_INITDB_ROOT_PASSWORD' },
  libsql: { user: '', database: '', password: 'LIBSQL_AUTH_TOKEN' },
}
function dbURL(kind: DbKind, user: string, hostPort: string, database: string) {
  const u = `${user}:<password>@${hostPort}`
  switch (kind) {
    case 'postgres':
      return `postgres://${u}/${database}?sslmode=disable`
    case 'mysql':
      return `mysql://${u}/${database}`
    case 'redis':
      return `redis://${u}/0`
    case 'mongodb':
      return `mongodb://${u}/?authSource=admin&replicaSet=rs0`
    case 'libsql':
      return `http://${hostPort}`
  }
}
function connectionView(s: Service, envId: string) {
  const kind = s.source.database_kind as DbKind
  const env = F.environments.find((e) => e.id === envId)
  const k = DB_USERS[kind]
  const row = F.externalAccess[s.id] ?? { enabled: false, requested_port: 0, port: 0, allow_cidrs: [], node_id: '', tls_issuer: 'self_signed' }
  const available = env?.kind === 'production'
  const node = F.nodes.find((n) => n.id === row.node_id)
  const [host, hostSource] = pubIPNone
    ? ['', '']
    : row.tls_issuer === 'platform' && row.host
      ? [row.host, 'platform']
      : node?.public_address
        ? [node.public_address, 'admin']
        : node?.public_ip
          ? [node.public_ip, 'node']
          : ['198.51.100.20', 'panel']
  // External access is TLS-only: kinds without a TLS listener are never published.
  const tlsSupported = ['postgres', 'mysql', 'redis'].includes(kind)
  const tls = tlsSupported
  const active = available && row.enabled && tlsSupported
  let externalUrl = active && row.port && host ? dbURL(kind, k.user, `${host.includes(':') ? `[${host}]` : host}:${row.port}`, k.database) : ''
  if (tls && externalUrl) {
    if (kind === 'postgres') externalUrl = externalUrl.replace('sslmode=disable', row.tls_issuer === 'platform' ? 'sslmode=require' : 'sslmode=verify-full&sslrootcert=ca.pem')
    if (kind === 'mysql') externalUrl += row.tls_issuer === 'platform' ? '?tls=true' : '?tls=berth'
    if (kind === 'redis') externalUrl = externalUrl.replace('redis:', 'rediss:')
  }
  const closing = [...(row.closing_ports ?? []), ...(extClosing && s.id === 'svc_pg' && !row.closing_ports?.length ? [25433] : [])]
  const legacyPorts = row.legacy_plaintext_ports ?? (legacyPlaintext && s.id === 'svc_pg' ? [5432] : [])
  return {
    environment_id: envId,
    internal: {
      ready: true,
      host: s.slug,
      port: s.port,
      user: k.user,
      database: k.database,
      password_variable: k.password,
      url_template: dbURL(kind, k.user, `${s.slug}:${s.port}`, k.database),
      url_variable: DB[kind].url,
      link_variables: linkKeys(kind),
    },
    external: {
      available,
      enabled: active,
      requested_port: row.requested_port,
      port: active ? row.port : 0,
      allow_cidrs: row.allow_cidrs,
      open_to_all: active && (row.allow_cidrs.length === 0 || row.allow_cidrs.some(isOpenCidr)),
      host: active ? host : '',
      host_source: active ? hostSource : '',
      node_id: row.node_id,
      url_template: externalUrl,
      tls,
      tls_supported: tlsSupported,
      tls_required: tls,
      tls_expires_at: tls ? mockTlsExpiry : undefined,
      tls_issuer: row.tls_issuer ?? 'self_signed',
      tls_hosts: row.tls_hosts ?? [],
      allowlist_enforced: !row.node_id ? null : !allowlistOff,
      // Tenants get a fixed reason; the node's raw iptables output is only on the Nodes page.
      allowlist_error: row.node_id && allowlistOff ? "The node's agent does not run as root, so it cannot program the firewall." : '',
      allowlist_error_code: row.node_id && allowlistOff ? ('not_root' as const) : ('' as const),
      state: (available && closing.length ? 'closing' : active ? 'enabled' : 'disabled') as 'closing' | 'enabled' | 'disabled',
      closing_ports: available ? closing : [],
      legacy_plaintext_ports: legacyPorts,
      platform_certificate: tlsSupported ? platformCertView() : { enabled: false, status: 'off' as const },
    },
  }
}
on('GET', '/orgs/:org/services/:s/connection', (m, _b, url) => {
  const s = F.services.find((x) => x.id === m[2])
  if (!s) return err(404, 'not_found', 'service not found')
  if (s.source.type !== 'database') return err(422, 'invalid', 'the service is not a database')
  const env = url.searchParams.get('environment') || prodOf(s.project_id).id
  if (!F.environments.some((e) => e.id === env && e.project_id === s.project_id)) return err(404, 'not_found', 'environment not found')
  return json(200, connectionView(s, env))
})
on('POST', '/orgs/:org/services/:s/connection/reveal', (m, _b, url) => {
  const s = F.services.find((x) => x.id === m[2])
  if (!s) return err(404, 'not_found', 'service not found')
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'this needs the member role')
  if (s.source.type !== 'database') return err(422, 'invalid', 'the service is not a database')
  const env = url.searchParams.get('environment') || prodOf(s.project_id).id
  if (!F.environments.some((e) => e.id === env && e.project_id === s.project_id)) return err(404, 'not_found', 'environment not found')
  const view = connectionView(s, env)
  // libSQL's credential is a JWT (header {"alg":"EdDSA","typ":"JWT"}); fake claims and signature.
  const password = s.source.database_kind === 'libsql' ? `eyJhbGciOiJFZERTQSIsInR5cCI6IkpXVCJ9.eyJhIjoicnciLCJpYXQiOjE3OTM0MDAwMDB9.${mockPassword(s.id + env)}${mockPassword(env)}` : mockPassword(s.id + env)
  const fill = (tpl: string) => tpl.split('<password>').join(password)
  return json(200, {
    environment_id: env,
    user: view.internal.user,
    password,
    database: view.internal.database,
    internal_url: fill(view.internal.url_template),
    external_url: view.external.url_template ? fill(view.external.url_template) : '',
  })
})
on('GET', '/orgs/:org/services/:s/external-access/ca.pem', (m) => {
  const s = F.services.find((s) => s.id === m[2])
  if (!s) return err(404, 'not_found', 'service not found')
  const view = connectionView(s, prodOf(s.project_id).id)
  if (!view.external.tls) return err(404, 'not_found', 'external TLS is not configured')
  // Platform issuer: certificate is publicly trusted, no CA needed
  if (view.external.tls_issuer === 'platform') return err(404, 'publicly_trusted', 'certificate chains to a public root')
  // Public fixture material only; this endpoint never returns a private key.
  return new Response('-----BEGIN CERTIFICATE-----\nQmVydGggbW9jayBDQSBjZXJ0aWZpY2F0ZQ==\n-----END CERTIFICATE-----\n', { headers: { 'Content-Type': 'application/x-pem-file', 'Cache-Control': 'no-store' } })
})
on('POST', '/orgs/:org/services/:s/external-access/dns-check', (m) => {
  const s = F.services.find((s) => s.id === m[2])
  if (!s) return err(404, 'not_found', 'service not found')
  const view = connectionView(s, prodOf(s.project_id).id)
  if (view.external.tls_issuer !== 'platform') return err(422, 'invalid', 'dns-check only for platform TLS issuer', 'tls_issuer')
  // Mock: expected and actual resolve to 203.0.113.1 (documentation prefix)
  return json(200, { host: view.external.host || 'unknown', expected: ['203.0.113.1'], actual: ['203.0.113.1'], ok: true })
})
on('PUT', '/orgs/:org/services/:s/external-access', (m, b) => {
  const s = F.services.find((x) => x.id === m[2])
  if (!s) return err(404, 'not_found', 'service not found')
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'this needs the member role')
  if (s.source.type !== 'database') return err(422, 'invalid', 'the service is not a database')
  const enabled = !!b?.enabled
  const port = Number(b?.port ?? 0)
  if (!Number.isInteger(port) || (port !== 0 && (port < 1024 || port > 65535))) return err(422, 'invalid', 'port must be 0 (auto) or 1024-65535', 'port')
  if (port && reservedPort(port)) return err(422, 'invalid', `port ${port} is reserved by the platform`, 'port')
  const raw: unknown[] = Array.isArray(b?.allow_cidrs) ? b.allow_cidrs : (F.externalAccess[s.id]?.allow_cidrs ?? [])
  if (raw.length > 50) return err(422, 'invalid', 'at most 50 IP ranges', 'allow_cidrs')
  const cidrs: string[] = []
  for (const [i, c] of raw.entries()) {
    const fam = typeof c === 'string' ? cidrFamily(c) : null
    if (!fam) return err(422, 'invalid', `"${String(c)}" is not an IP address or CIDR range`, `allow_cidrs[${i}]`)
    let v = (c as string).trim()
    if (!v.includes('/')) v += fam === 4 ? '/32' : '/128'
    if (!cidrs.includes(v)) cidrs.push(v)
  }
  const prev = F.externalAccess[s.id] ?? { enabled: false, requested_port: 0, port: 0, allow_cidrs: [], node_id: '', tls_issuer: 'self_signed' }
  const node = F.instances.find((i) => i.service_id === s.id && i.state === 'healthy')?.node_id ?? (prev.node_id || 'node_tokyo1')
  const used = new Set(Object.entries(F.externalAccess).filter(([id, r]) => id !== s.id && r.enabled && r.node_id === node).map(([, r]) => r.port))
  if (enabled && port && used.has(port)) return err(409, 'conflict', `port ${port} is already used on this node`, 'port')
  let assigned = enabled ? port || (prev.enabled && !prev.requested_port ? prev.port : 0) : 0
  while (enabled && !assigned) {
    const p = 20000 + Math.floor(Math.random() * 10000)
    if (!used.has(p)) assigned = p
  }
  const tls = ['postgres', 'mysql', 'redis'].includes(s.source.database_kind ?? '')
  if (b?.tls === false) return err(422, 'invalid', 'external access is always TLS; it cannot be turned off', 'tls')
  if (enabled && !tls) return err(422, 'invalid', 'external access is TLS-only and supports Postgres, MySQL and Redis databases; this database cannot be published', 'enabled')
  const tls_issuer = b?.tls_issuer ?? prev.tls_issuer ?? 'self_signed'
  // Choosing the platform certificate is checked whether or not external access is enabled yet.
  if (b?.tls_issuer === 'platform') {
    const plat = platformHTTPSState()
    if (!plat.base_domain) return err(422, 'invalid', 'no platform base domain is configured', 'tls_issuer')
    if (F.orgs.find((o) => o.id === m[1])?.slug === 'db') return err(422, 'invalid', 'the organization slug "db" is reserved; rename the organization first', 'tls_issuer')
    if (!plat.default_provider_id) return err(422, 'invalid', 'no platform default DNS provider is set', 'tls_issuer')
    if (!tls) return err(422, 'invalid', 'this database engine has no external TLS listener', 'tls_issuer')
    if (platformDBCertState.status !== 'issued') return err(409, 'certificate_pending', 'the platform database certificate is not issued; nothing was saved', 'tls_issuer')
  }
  const portChanged = enabled !== prev.enabled || (enabled && assigned !== prev.port) || tls !== !!prev.tls
  const prodId = prodOf(s.project_id).id
  const deployed = F.deployments.some((d) => d.service_id === s.id && d.environment_id === prodId)
  // The running container keeps publishing the old port (closed) until the redeploy replaces it.
  const closingPorts = deployed && prev.enabled && prev.port && (!enabled || assigned !== prev.port) ? [prev.port] : []
  const host = tls_issuer === 'platform' ? `${s.id.substring(0, 10)}.db.preview.berth.example.com` : prev.host || ''
  const host_source = tls_issuer === 'platform' ? 'platform' : prev.host_source || ''
  const tls_hosts = tls_issuer === 'platform' ? [host] : []
  F.externalAccess[s.id] = { enabled, requested_port: port, port: assigned, allow_cidrs: cidrs, node_id: node, closing_ports: closingPorts, tls, tls_issuer, host, host_source, tls_hosts, legacy_plaintext_ports: [] }
  if (closingPorts.length) {
    setTimeout(() => {
      const r = F.externalAccess[s.id]
      if (r) r.closing_ports = []
    }, 8000)
  }
  const warnings: { code: string; message: string }[] = []
  let redeploy: { queued: boolean; deployment_id?: string } = { queued: false }
  if (portChanged && deployed && s.paused) {
    warnings.push({ code: 'service_paused', message: 'the database is paused; the change applies when it is resumed' })
  } else if (portChanged && deployed) {
    const d = createDeployment(s, prodId, 'config')
    redeploy = { queued: true, deployment_id: d.id }
    warnings.push({ code: 'redeploy_queued', message: 'the database is redeployed (recreate): it is down for a few seconds' })
  } else if (portChanged && enabled) {
    warnings.push({ code: 'not_deployed', message: 'the database has not been deployed yet; external access starts with its first deploy' })
  }
  const view = connectionView(s, prodId)
  if (view.external.open_to_all) warnings.push({ code: 'open_to_all', message: 'no IP ranges: the port is open to the whole internet' })
  if (enabled && view.external.allowlist_enforced === false) warnings.push({ code: 'allowlist_not_enforced', message: 'the node cannot enforce IP allowlists' })
  if (enabled && cidrs.some((c) => c.startsWith('100.') && Number(c.split('.')[1]) >= 64 && Number(c.split('.')[1]) <= 127))
    warnings.push({ code: 'allowlist_internal_range', message: "the allowlist includes Berth's internal network" })
  if (closingPorts.length) warnings.push({ code: 'closing', message: 'the old port is closed and stays reserved until the database runs without it' })
  return json(200, { connection: view, redeploy, allowlist_applied: !portChanged && enabled && deployed, warnings })
})
installPitrMock({
  on, json, err, flag,
  kindOf: (id) => F.services.find((x) => x.id === id)?.source.database_kind,
  newService: (source, name) => {
    const src = F.services.find((x) => x.id === source)!
    const copy = { ...src, id: rid('svc'), name }
    F.services.push(copy)
    F.backupHours[copy.id] = -1
    return copy.id
  },
})
on('GET', '/orgs/:org/services/:s/backups', (m) => list(F.backups.filter((b) => b.service_id === m[2]).sort((a, b) => b.at.localeCompare(a.at))))
on('POST', '/orgs/:org/services/:s/backups', (m, b) => {
  const s = F.services.find((x) => x.id === m[2])
  if (!s || s.source.type !== 'database') return err(422, 'invalid', 'the service is not a database')
  if (!F.backupTarget) return err(422, 'invalid', 'the org has no backup target; set one in team settings')
  if (F.backups.some((x) => x.service_id === s.id && x.status === 'running')) return err(409, 'conflict', 'a backup of this database is already running')
  const at = new Date().toISOString()
  const bk = {
    id: rid('bak'),
    service_id: s.id,
    environment_id: b?.environment_id || prodOf(s.project_id).id,
    status: 'running' as const,
    trigger: 'manual',
    object_key: `berth/${s.org_id}/${s.id}/${at.replace(/\.\d+Z$/, 'Z')}.sql.gz`,
    size_bytes: 0,
    at,
  }
  F.backups.push(bk)
  setTimeout(() => Object.assign(bk, { status: 'succeeded', size_bytes: 48_400_128, finished_at: new Date().toISOString() }), 4000)
  return json(201, bk)
})
// Rough stand-in for backups.Normalize/Compile: enough for the picker's preview in mock mode.
function scheduleOf(id: string): BackupSchedule {
  const h = F.backupHours[id] ?? -1
  return F.backupSchedules[id] ? { ...F.backupSchedules[id]!, enabled: h >= 0 } : { enabled: h >= 0, frequency: 'daily', hour: h >= 0 ? h : 3, minute: 0, timezone: 'UTC', retention: {} }
}
function mockScheduleCheck(s: BackupSchedule): { field: string; msg: string } | null {
  if (!['hourly', 'daily', 'weekly', 'monthly', 'cron'].includes(s.frequency)) return { field: 'schedule.frequency', msg: 'frequency must be hourly, daily, weekly, monthly or cron' }
  if (s.frequency === 'weekly' && !s.weekdays?.length) return { field: 'schedule.weekdays', msg: 'pick at least one day of the week' }
  if (s.frequency === 'cron' && (s.cron ?? '').trim().split(/\s+/).length !== 5 && !(s.cron ?? '').startsWith('@')) return { field: 'schedule.cron', msg: 'a schedule has 5 fields (minute hour day-of-month month day-of-week)' }
  if (s.retention?.keep_last && s.retention?.keep_for) return { field: 'schedule.retention', msg: 'set keep_last or keep_for, not both' }
  return null
}
function mockScheduleView(s: BackupSchedule) {
  // UTC only, minute steps over 40 days: the real panel evaluates the schedule's timezone.
  const runs: string[] = []
  if (s.enabled && s.frequency !== 'cron') {
    const t = new Date()
    t.setUTCSeconds(0, 0)
    for (let i = 0; i < 40 * 24 * 60 && runs.length < 5; i++) {
      t.setTime(t.getTime() + 60_000)
      const last = new Date(t.getTime() + 86400_000).getUTCDate() === 1
      const ok = t.getUTCMinutes() === s.minute && (s.frequency === 'hourly' ? t.getUTCHours() % (s.every_hours ?? 1) === 0 : t.getUTCHours() === s.hour &&
        (s.frequency === 'daily' || (s.frequency === 'weekly' && (s.weekdays ?? []).includes(t.getUTCDay())) ||
          (s.frequency === 'monthly' && (s.month_day === -1 ? last : t.getUTCDate() === s.month_day))))
      if (ok) runs.push(t.toISOString())
    }
  }
  return { ...s, timezone: s.timezone || 'UTC', next_runs: runs, default_timezone: 'UTC' }
}
on('GET', '/orgs/:org/projects/:project/backup-settings', (m) => {
  if (!F.projects.some((p) => p.id === m[2] && p.org_id === m[1])) return err(404, 'not_found', 'project not found')
  return json(200, { target_configured: !!F.backupTarget })
})
on('GET', '/orgs/:org/services/:s/backup-settings', (m, _b, url) => {
  const svc = F.services.find((s) => s.id === m[2] && s.org_id === m[1])
  if (!svc) return err(404, 'not_found', 'service not found')
  return json(200, {
    service_id: svc.id, environment_id: url.searchParams.get('environment') || prodOf(svc.project_id).id,
    backup_type: svc.source.type === 'database' ? 'logical' : 'volume', consistency_mode: 'online',
    exclude_globs: [], volume_generation: 0, volumes: svc.volumes ?? [], available_nodes: [],
    schedule_hour: F.backupHours[svc.id] ?? -1, schedule: mockScheduleView(scheduleOf(svc.id)),
    target_configured: !!F.backupTarget, encryption_enabled: !!F.backupTarget?.encryption_enabled,
  })
})
on('PUT', '/orgs/:org/services/:s/backup-schedule', (m, b) => {
  if (!F.backupTarget && (b?.frequency ? b.enabled !== false : b?.hour >= 0)) {
    return err(422, 'invalid', 'configure a backup target first', b?.frequency ? 'schedule.enabled' : 'hour')
  }
  if (!b?.frequency) {
    if (typeof b?.hour !== 'number' || b.hour < -1 || b.hour > 23) return err(422, 'invalid', 'hour is the UTC hour 0-23, or -1', 'hour')
    // As the panel: the legacy hour edits the stored schedule (pause, or move its hour).
    const cur = F.backupSchedules[m[2]!]
    if (cur && b.hour >= 0) {
      F.backupSchedules[m[2]!] = cur.frequency === 'hourly' || cur.frequency === 'cron'
        ? { enabled: true, frequency: 'daily', hour: b.hour, minute: 0, timezone: cur.timezone, retention: cur.retention }
        : { ...cur, enabled: true, hour: b.hour }
    }
    F.backupHours[m[2]!] = b.hour
  } else {
    const bad = mockScheduleCheck(b)
    if (bad) return err(422, 'invalid', bad.msg, bad.field)
    const s: BackupSchedule = { ...b, enabled: b.enabled !== false, timezone: b.timezone || 'UTC' }
    F.backupSchedules[m[2]!] = s
    F.backupHours[m[2]!] = s.enabled ? s.hour : -1
  }
  const s = scheduleOf(m[2]!)
  return json(200, { service_id: m[2], hour: F.backupHours[m[2]!], schedule: mockScheduleView(s) })
})
on('POST', '/orgs/:org/backup-schedule/preview', (_m, b) => {
  const bad = mockScheduleCheck(b)
  if (bad) return err(422, 'invalid', bad.msg, bad.field)
  return json(200, mockScheduleView({ ...b, enabled: true }))
})
on('GET', '/orgs/:org/backup-target', () => (F.backupTarget ? json(200, F.backupTarget) : err(404, 'not_found', 'backup target not found')))
on('PUT', '/orgs/:org/backup-target', (_m, b) => {
  if (!/^https:\/\/[^/\s]+\/?$/.test(b?.endpoint ?? '')) return err(422, 'invalid', 'endpoint must be an https URL such as https://s3.eu-central-1.amazonaws.com', 'endpoint')
  if (!/^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$/.test(b?.bucket ?? '')) return err(422, 'invalid', 'bucket must be a valid S3 bucket name', 'bucket')
  if (!b.secret_key && !F.backupTarget) return err(422, 'invalid', 'secret_key is required', 'secret_key')
  F.setBackupTarget({
    endpoint: b.endpoint,
    region: b.region ?? '',
    bucket: b.bucket,
    prefix: b.prefix ?? '',
    access_key: b.access_key,
    secret_key_last4: b.secret_key ? String(b.secret_key).slice(-4) : F.backupTarget!.secret_key_last4,
    retention_days: b.retention_days || 14,
    updated_at: new Date().toISOString(),
  })
  return json(200, F.backupTarget)
})
on('DELETE', '/orgs/:org/backup-target', () => {
  F.setBackupTarget(null)
  return json(204, undefined)
})
on('GET', '/orgs/:org/notifications', () => json(200, F.notifications))
on('PUT', '/orgs/:org/notifications', (_m, b) => {
  const items = (b?.items ?? []) as { id?: string; kind: string; target?: string; url?: string; signing_secret?: string; bot_token?: string; events: string[]; format?: string }[]
  if (items.length > 20) return err(422, 'invalid', 'at most 20 channels', 'items')
  const out = []
  for (const [i, it] of items.entries()) {
    const old = F.notifications.items.find((x) => x.id === it.id)
    if (it.kind === 'webhook' && !old && (!it.url || (it.signing_secret ?? '').length < 16))
      return err(422, 'invalid', 'webhook channels need a url and a signing_secret of at least 16 characters', `items[${i}].signing_secret`)
    if ((it.url ?? '').startsWith('http://')) return err(422, 'invalid', 'url must be https', `items[${i}].url`)
    if (isChatKind(it.kind as ChannelKind)) {
      const kind = it.kind as ChatChannelKind
      if ((!old || it.url !== undefined) && !validChatUrl(kind, it.url ?? ''))
        return err(422, 'invalid', `${kind} channels need the bot webhook url: ${CHAT_URL_EXAMPLE[kind]}`, `items[${i}].url`)
      if (signedChatKind(kind) && it.signing_secret && !validBotSecret(it.signing_secret))
        return err(422, 'invalid', "signing_secret must be the bot's signing secret (8-256 characters, no spaces)", `items[${i}].signing_secret`)
    }
    if (it.format && it.format !== 'text' && it.format !== 'widget') return err(422, 'invalid', 'format must be text or widget', `items[${i}].format`)
    if (it.format === 'widget' && it.kind !== 'telegram') return err(422, 'invalid', 'only telegram channels can send widgets', `items[${i}].format`)
    const secret = it.url ?? it.bot_token
    out.push({
      id: old?.id ?? rid('nch'),
      kind: it.kind as ChannelKind,
      target: it.target,
      secret_last4: secret ? secret.slice(-4) : old?.secret_last4,
      events: it.events ?? [],
      format: (it.format ?? old?.format ?? 'text') as ChannelFormat,
      created_at: old?.created_at ?? new Date().toISOString(),
      updated_at: new Date().toISOString(),
    })
  }
  F.notifications.items = out
  if (b.language) F.notifications.language = b.language
  return json(200, F.notifications)
})

// "Send test": a canned answer per kind, so the dialog's states can be seen without a chat.
on('POST', '/orgs/:org/notifications/:channel/test', (m, b) => {
  const c = F.notifications.items.find((x) => x.id === m[2])
  if (!c) return err(404, 'not_found', 'notification channel not found')
  const event = String(b?.event ?? '')
  if (!(NOTIFY_EVENTS as readonly string[]).includes(event)) return err(422, 'invalid', `unknown event ${event}`, 'event')
  if (b?.state && !isAlertEvent(event)) return err(422, 'invalid', 'only alert events have a state', 'state')
  if (b?.format && c.kind !== 'telegram') return err(422, 'invalid', 'only telegram channels have a format', 'format')
  const subscribed = c.events.length === 0 || c.events.includes(event)
  if (c.kind === 'webhook') return json(200, { ok: false, subscribed, error: 'dial tcp hooks.example.com:443: i/o timeout' })
  if (c.kind === 'telegram') {
    const format = b?.format ?? c.format ?? 'text'
    if (format === 'widget' && !telegramPrivateChat(c.target ?? '')) return json(200, { ok: true, subscribed, delivered_as: 'text', fallback: 'private_only' })
    return json(200, { ok: true, subscribed, delivered_as: format })
  }
  return json(200, { ok: true, subscribed })
})

// Probes for the SSE endpoints (src/lib/api.ts asks once with fetch after an EventSource error).
// Counters the screenshot suite reads to prove nothing retries in a loop.
// Test hooks: expire the session, drop the open log streams (the client reconnects by itself),
// push a burst of log lines, or change the notification settings "from another tab".
const openLogStreams = new Set<MockEventSource>()
const openDeploymentStreams = new Set<MockEventSource>()
export const counters = {
  deploymentDetailsDown: false,
  logStreams: 0,
  logProbes: 0,
  requests: [] as { method: string; path: string; body: unknown }[],
  /** Every GET path (with query) the app asked for. */
  gets: [] as string[],
  /** The URL of every log stream opened. */
  logUrls: [] as string[],
  /** Terminal sockets: every URL opened, every resize frame, and the bytes typed. */
  /** `redraw: false` makes the shell behave like one without line editing: no prompt redraw after a resize. */
  terminal: { urls: [] as string[], resizes: [] as { cols: number; rows: number }[], typed: '', redraw: true },
  expireSession() {
    loggedIn = false
  },
  dropLogStreams() {
    for (const s of [...openLogStreams]) s.fail()
  },
  dropDeploymentStreams() {
    for (const s of [...openDeploymentStreams]) s.fail()
  },
  burstLogs(n: number) {
    for (const s of openLogStreams) s.burst(n)
  },
  touchNotifications() {
    F.notifications.items = F.notifications.items.map((c, i) => (i === 0 ? { ...c, events: ['backup.failed'], updated_at: new Date().toISOString() } : c))
  },
}
if (typeof window !== 'undefined') (window as unknown as { __berthMock: typeof counters }).__berthMock = counters
on('GET', '/orgs/:org/services/:s/logs', () => {
  counters.logProbes++
  return logsDown
    ? err(503, 'unavailable', 'log streaming is not available')
    : new Response('', { status: 200, headers: { 'Content-Type': 'text/event-stream' } })
})
on('GET', '/orgs/:org/deployments/:d/stream', () => new Response('', { status: 200, headers: { 'Content-Type': 'text/event-stream' } }))

export async function mockFetch(input: string, init: RequestInit): Promise<Response> {
  const url = new URL(input, location.origin)
  const path = url.pathname.slice(BASE.length)
  const method = (init.method ?? 'GET').toUpperCase()
  if (/\/(http-metrics|metrics)$/.test(path) && flag('metricdelay', '') === 'slow')
    await new Promise((r) => setTimeout(r, 1800))
  await new Promise((r) => setTimeout(r, 120 + Math.random() * 200))
  const open = path === '/setup' || path === '/auth/login' || path === '/auth/login/2fa' || path === '/auth/registration' || path === '/auth/methods' || path === '/public/templates' || path.startsWith('/auth/code/') || path.startsWith('/auth/passkey/')
  if (!open && !loggedIn) return err(401, 'unauthorized', 'not signed in')
  if (method !== 'GET' && !open && !new Headers(init.headers).has('X-Berth-CSRF'))
    return err(403, 'forbidden', 'missing CSRF header')
  for (const [m, re, h] of routes) {
    if (m !== method) continue
    const match = path.match(re)
    if (match) {
      const body = init.body instanceof Blob ? { size: init.body.size, type: init.body.type, key: url.searchParams.get('key'), overwrite: url.searchParams.get('overwrite') === 'true' } : typeof init.body === 'string' ? JSON.parse(init.body) : undefined
      if (method !== 'GET') counters.requests.push({ method, path, body: /^\/orgs\/[^/]+\/services\/[^/]+\/query$/.test(path) ? undefined : body })
      else counters.gets.push(path + url.search)
      return h(match, body, url)
    }
  }
  return err(404, 'not_found', `mock: no route for ${method} ${path}`)
}

// ---------- deployment simulator ----------

type Listener = (type: string, data: unknown) => void
const depListeners = new Map<string, Set<Listener>>()
const emit = (dep: string, type: string, data: unknown) => depListeners.get(dep)?.forEach((l) => l(type, data))

function setStatus(d: Deployment, st: DeployStatus, message: string, error?: string) {
  d.status = st
  if (error) d.error = error
  if (['live', 'failed', 'cancelled'].includes(st)) d.finished_at = new Date().toISOString()
  const ev = { deployment_id: d.id, at: new Date().toISOString(), status: st, message }
  F.events.set(d.id, [...(F.events.get(d.id) ?? []), ev])
  emit(d.id, 'event', ev)
  emit(d.id, 'status', { status: st, error: d.error })
  if (['live', 'failed', 'cancelled'].includes(st)) F.applyRetention(d.service_id, d.environment_id)
}

function createDeployment(s: Service, envId: string, trigger: string, from?: Deployment, held: { awaiting?: boolean; override?: string } = {}): Deployment {
  for (const d of F.deployments)
    if (d.service_id === s.id && d.environment_id === envId && d.status === 'queued') setStatus(d, 'cancelled', 'Replaced by a newer deployment')
  const prev = latest(s.id, envId)[0]
  const d: Deployment = {
    id: F.newDepId(),
    org_id: s.org_id,
    project_id: s.project_id,
    service_id: s.id,
    environment_id: envId,
    status: 'queued',
    trigger,
    commit_sha: from?.commit_sha ?? (s.source.type === 'git' ? Math.random().toString(16).slice(2, 14) : undefined),
    commit_message: from?.commit_message ?? (s.source.type === 'git' ? prev?.commit_message ?? 'Initial deploy' : undefined),
    image: from?.image ?? (s.source.type === 'image' ? s.source.image : `berth/${s.id}:pending`),
    rollback_of: from?.id,
    created_by: ME,
    created_at: new Date().toISOString(),
    started_at: new Date().toISOString(),
    ...(held.awaiting ? { awaiting_approval: true, awaiting_since: new Date().toISOString() } : {}),
    ...(held.override ? { override_reason: held.override } : {}),
  }
  F.deployments.push(d)
  F.events.set(d.id, [{ deployment_id: d.id, at: d.created_at, status: 'queued', message: held.awaiting ? 'Waiting for approval' : 'Deployment queued' }])
  if (!held.awaiting) void simulate(d, s, s.source.type === 'git' && !from)
  return d
}

const wait = (ms: number) => new Promise((r) => setTimeout(r, ms))

async function simulate(d: Deployment, s: Service, build: boolean, startAt: DeployStatus = 'queued') {
  const alive = () => d.status !== 'cancelled'
  if (startAt === 'queued') {
    await wait(1200)
    if (!alive()) return
  }
  // The deployment log, line by line as the panel stores and streams it.
  const append = (lines: string[]) => {
    const chunk = lines.map((l) => l + '\n').join('')
    F.buildLogs.set(d.id, (F.buildLogs.get(d.id) ?? '') + chunk)
    emit(d.id, 'build_log', { chunk })
  }
  if (build) {
    if (startAt === 'queued') {
      setStatus(d, 'building', 'Building image on node tokyo-1')
      append(['==> Build', 'Building on node tokyo-1 (node_tokyo1).'])
    }
    const lines = ['==> Build', 'Building on node tokyo-1 (node_tokyo1).', ...F.sampleBuildLog(d.commit_sha ?? 'abcdef0')]
    const skip = (F.buildLogs.get(d.id) ?? '').split('\n').filter(Boolean).length
    for (const line of lines.slice(skip)) {
      await wait(700 + Math.random() * 900)
      if (!alive()) return
      append([line])
    }
  }
  if (!alive()) return
  setStatus(d, 'starting', `Starting ${s.replicas} instance${s.replicas > 1 ? 's' : ''}`)
  const run = F.runPhaseLog(d, s, 'running')
  // Header and pull first, then each instance's start-up output as it comes.
  const firstInstance = run.findIndex((l) => l.startsWith('Creating instance'))
  append(run.slice(0, firstInstance))
  for (const line of run.slice(firstInstance)) {
    await wait(150 + Math.random() * 250)
    if (!alive()) return
    append([line])
  }
  await wait(600)
  if (!alive()) return
  setStatus(d, 'healthy', 'All instances passed health checks')
  append([`All ${Math.max(1, s.replicas)} instance(s) passed their health checks.`])
  await wait(1500)
  if (!alive()) return
  setStatus(d, 'switching', 'Switching traffic to the new version')
  append(['Switching traffic to the new version.'])
  await wait(1800)
  for (const o of F.deployments)
    if (o !== d && o.service_id === d.service_id && o.environment_id === d.environment_id && o.status === 'live') o.status = 'superseded'
  F.instances.forEach((i) => {
    if (i.service_id === d.service_id && i.environment_id === d.environment_id) i.deployment_id = d.id
  })
  append(['==> Live', 'Deployment is live.'])
  setStatus(d, 'live', 'Live. Old instances drain in 30 s')
}

// The fixture's in-progress API deployment keeps building when the mock loads.
if (typeof window !== 'undefined') {
  const d = F.activeApiDep
  F.buildLogs.set(d.id, ['==> Build', 'Building on node tokyo-1 (node_tokyo1).', ...F.sampleBuildLog(d.commit_sha!).slice(0, 9)].join('\n') + '\n')
  void simulate(d, F.services.find((s) => s.id === d.service_id)!, true, 'building')
}

// ---------- logs ----------

const logTemplates: [boolean, string][] = [
  [false, 'GET /api/products?page=2 200 18ms'],
  [false, 'GET /api/cart 200 7ms'],
  [false, 'POST /api/orders 201 64ms'],
  [false, 'cache hit ratio 0.94 (search:products)'],
  [false, 'GET /healthz 200 1ms'],
  [true, 'WARN slow query: SELECT * FROM orders WHERE user_id=$1 took 812ms'],
  [false, 'GET /api/products/sku-4821 200 11ms'],
  [true, 'ERROR payment webhook signature mismatch (request id 7f3c2a)'],
  [false, 'POST /api/auth/refresh 200 9ms'],
  [false, 'worker: processed 42 jobs in 1.2s'],
]

function logLine(instances: string[], t: number, i: number): LogLine {
  const [stderr, line] = logTemplates[i % logTemplates.length]!
  return { instance_id: instances[i % instances.length]!, at: new Date(t).toISOString(), stderr, line }
}

// Live lines per service, so a reconnect with `since` gets what it missed (and a little more).
const recentLines = new Map<string, LogLine[]>()

// ---------- EventSource ----------

export class MockEventSource {
  readonly url: string
  readyState = 0
  onopen: ((e: Event) => void) | null = null
  onerror: ((e: Event) => void) | null = null
  onmessage: ((e: MessageEvent) => void) | null = null
  private listeners = new Map<string, Set<(e: MessageEvent) => void>>()
  private cleanup: (() => void)[] = []

  constructor(url: string) {
    this.url = url
    setTimeout(() => this.start(), 150)
  }

  addEventListener(type: string, fn: (e: MessageEvent) => void) {
    if (!this.listeners.has(type)) this.listeners.set(type, new Set())
    this.listeners.get(type)!.add(fn)
  }
  removeEventListener(type: string, fn: (e: MessageEvent) => void) {
    this.listeners.get(type)?.delete(fn)
  }
  close() {
    this.readyState = 2
    openLogStreams.delete(this)
    openDeploymentStreams.delete(this)
    this.cleanup.forEach((f) => f())
    this.cleanup = []
  }

  /** The connection dropped (test hook). */
  fail() {
    this.close()
    this.onerror?.(new Event('error'))
  }

  private burstFn: ((n: number) => void) | null = null
  burst(n: number) {
    this.burstFn?.(n)
  }

  private send(type: string, data: unknown) {
    if (this.readyState === 2) return
    const ev = new MessageEvent(type, { data: JSON.stringify(data) })
    this.listeners.get(type)?.forEach((f) => f(ev))
  }

  private start() {
    if (this.readyState === 2) return
    if (/\/logs(\?|$)/.test(this.url)) {
      counters.logStreams++
      counters.logUrls.push(this.url)
    }
    if (logsDown && /\/logs(\?|$)/.test(this.url)) {
      this.readyState = 2
      this.onerror?.(new Event('error'))
      return
    }
    if (!loggedIn) {
      this.onerror?.(new Event('error'))
      return
    }
    this.readyState = 1
    this.onopen?.(new Event('open'))
    const u = new URL(this.url, location.origin)
    const path = u.pathname.slice(BASE.length)
    let m = path.match(/^\/orgs\/[^/]+\/deployments\/([^/]+)\/stream$/)
    if (m) return this.streamDeployment(m[1]!)
    m = path.match(/^\/orgs\/[^/]+\/services\/([^/]+)\/logs$/)
    if (m) return this.streamLogs(m[1]!, u)
  }

  private streamDeployment(id: string) {
    const d = F.deployments.find((x) => x.id === id)
    if (!d) return
    openDeploymentStreams.add(this)
    this.send('status', { status: d.status, error: d.error })
    if (['live', 'failed', 'rolled_back', 'superseded', 'cancelled'].includes(d.status)) return
    const log = F.buildLogs.get(id)
    if (log) this.send('build_log', { chunk: log })
    const l: Listener = (type, data) => this.send(type, data)
    if (!depListeners.has(id)) depListeners.set(id, new Set())
    depListeners.get(id)!.add(l)
    this.cleanup.push(() => depListeners.get(id)?.delete(l))
  }

  private streamLogs(svc: string, u: URL) {
    const env = u.searchParams.get('environment')
    const only = u.searchParams.get('instance')
    let ins = F.instances.filter((i) => i.service_id === svc && (!env || i.environment_id === env)).map((i) => i.id)
    if (only) ins = ins.filter((i) => i === only)
    if (!ins.length) return
    openLogStreams.add(this)
    const rkey = `${svc}|${env ?? ''}|${only ?? ''}`
    const tail = Math.min(Number(u.searchParams.get('tail') ?? 200), 60)
    // Like the node agent: `since` has whole-second precision, so the rest of that second comes again.
    const sinceParam = u.searchParams.get('since')
    const since = sinceParam ? Math.floor(Date.parse(sinceParam) / 1000) * 1000 : -Infinity
    const start = Date.now() - tail * 1500
    if (sinceParam) {
      for (const l of recentLines.get(rkey) ?? []) if (Date.parse(l.at) >= since) this.send('log', l)
    } else {
      for (let i = 0; i < tail; i++) this.send('log', logLine(ins, start + i * 1500, i))
    }
    let i = tail
    const live = (l: LogLine) => {
      const r = recentLines.get(rkey) ?? []
      r.push(l)
      if (r.length > 200) r.shift()
      recentLines.set(rkey, r)
      this.send('log', l)
    }
    const timer = setInterval(() => live(logLine(ins, Date.now(), i++)), 900)
    this.burstFn = (n) => {
      const now = Date.now()
      for (let k = 0; k < n; k++) this.send('log', logLine(ins, now - n + k, i++))
    }
    this.cleanup.push(() => clearInterval(timer))
  }
}

// ---------- WebSocket: a fake PTY for the terminal tab ----------
//
// Speaks the panel's framing (docs/API.md "Terminal"): binary frames are terminal bytes, text
// frames JSON control. A tiny line discipline echoes input and runs a handful of commands.

const te = new TextEncoder()
const td = new TextDecoder()

const VT_DEMO = [
  'graphemes: [👨‍👩‍👧‍👦] [🇯🇵] [e\u0301] [क्षि] [漢字] [👍🏽]',
  'sgr: \x1b[1mbold\x1b[0m \x1b[2mdim\x1b[0m \x1b[3mitalic\x1b[0m \x1b[7mreverse\x1b[0m \x1b[9mstrike\x1b[0m',
  'underline: \x1b[4:1msingle\x1b[0m \x1b[4:2mdouble\x1b[0m \x1b[4:3;58:2::247:110:102mcurly\x1b[0m \x1b[4:4mdotted\x1b[0m \x1b[4:5mdashed\x1b[0m',
  'ansi: ' + Array.from({ length: 16 }, (_, i) => `\x1b[${i < 8 ? 30 + i : 90 + i - 8}m${i.toString(16)}`).join('') + '\x1b[0m',
  'rgb: \x1b[38;2;57;135;229mtruecolor\x1b[0m \x1b[48;5;208m 256 \x1b[0m',
  'link: \x1b]8;;https://berth.example.com/docs\x1b\\berth docs\x1b]8;;\x1b\\',
].join('\n')

export class MockWebSocket {
  static readonly CONNECTING = 0
  static readonly OPEN = 1
  static readonly CLOSING = 2
  static readonly CLOSED = 3
  readonly url: string
  readyState = 0
  binaryType: BinaryType = 'blob'
  onopen: ((e: Event) => void) | null = null
  onmessage: ((e: MessageEvent) => void) | null = null
  onclose: ((e: CloseEvent) => void) | null = null
  onerror: ((e: Event) => void) | null = null
  private line = ''
  private pager = false // `less` holds the alternate screen until q
  private cols = 80
  private rows = 24
  private cwd = '/app'
  private host = 'web'

  constructor(url: string) {
    this.url = url
    counters.terminal.urls.push(url)
    setTimeout(() => this.start(), 250)
  }

  send(data: string | ArrayBufferLike | ArrayBufferView) {
    if (this.readyState !== 1) return
    if (typeof data === 'string') {
      try {
        const c = JSON.parse(data)
        if (c?.type === 'resize') {
          const changed = this.cols !== c.cols || this.rows !== c.rows
          this.cols = c.cols
          this.rows = c.rows
          counters.terminal.resizes.push({ cols: c.cols, rows: c.rows })
          // Like a shell with line editing after SIGWINCH: redraw the prompt and what is typed.
          // The emulator reflows its lines on a resize and can leave the cursor a column off;
          // the redraw puts it back, as it does with bash in a real container.
          if (changed && !this.pager && counters.terminal.redraw) {
            this.out('\r\x1b[K')
            this.prompt()
            this.out(this.line)
          }
        }
      } catch {
        // ignore
      }
      return
    }
    const bytes = ArrayBuffer.isView(data) ? new Uint8Array(data.buffer, data.byteOffset, data.byteLength) : new Uint8Array(data)
    this.input(td.decode(bytes))
  }

  close(code = 1000) {
    if (this.readyState >= 2) return
    this.readyState = 3
    setTimeout(() => this.onclose?.(new CloseEvent('close', { code, wasClean: true })), 0)
  }

  private text(v: unknown) {
    this.onmessage?.(new MessageEvent('message', { data: JSON.stringify(v) }))
  }
  private out(s: string) {
    if (this.readyState !== 1) return
    this.onmessage?.(new MessageEvent('message', { data: te.encode(s).buffer }))
  }
  private prompt() {
    this.out(`\x1b[1;32mroot@${this.host}\x1b[0m:\x1b[1;34m${this.cwd}\x1b[0m# `)
  }

  private fail(code: string, message: string) {
    this.text({ type: 'error', code, message })
    this.close(1008)
  }

  private start() {
    if (this.readyState !== 0) return
    if (!loggedIn) {
      // A refused handshake: the socket closes without ever opening.
      this.readyState = 3
      this.onclose?.(new CloseEvent('close', { code: 1006 }))
      return
    }
    this.readyState = 1
    this.onopen?.(new Event('open'))
    const u = new URL(this.url, location.origin)
    this.cols = Number(u.searchParams.get('cols')) || 80
    this.rows = Number(u.searchParams.get('rows')) || 24
    const m = u.pathname.match(/\/orgs\/([^/]+)\/instances\/([^/]+)\/terminal$/)
    const ms = u.pathname.match(/\/orgs\/([^/]+)\/sandboxes\/([^/]+)\/terminal$/)
    if (ms) {
      const sbxId = decodeURIComponent(ms[2] ?? '')
      if (termMode === 'limit') return this.fail('session_limit', 'too many terminal sessions')
      if (termMode === 'noshell') return this.fail('no_shell', 'no shell found in the image')
      const shells: Record<string, string> = { bash: '/bin/bash', ash: '/bin/ash', sh: '/bin/sh' }
      const shell = shells[u.searchParams.get('shell') ?? ''] ?? '/bin/sh'
      this.host = 'sbx-' + sbxId.slice(4, 10)
      this.text({ type: 'ready', shell })
      this.out(`\x1b[2mBerth mock sandbox terminal · ${sbxId} · ${shell}\x1b[0m\r\n`)
      this.prompt()
      return
    }
    const ins = F.instances.find((i) => i.id === m?.[2] && i.org_id === m?.[1])
    if (!ins) return this.fail('not_found', 'instance not found')
    const node = F.nodes.find((n) => n.id === ins.node_id)
    if (!node || node.status !== 'online') return this.fail('node_offline', 'node is offline')
    if (termMode === 'limit') return this.fail('session_limit', 'too many terminal sessions')
    if (termMode === 'noshell') return this.fail('no_shell', 'no shell found in the image')
    const shells: Record<string, string> = { bash: '/bin/bash', ash: '/bin/ash', sh: '/bin/sh' }
    const shell = shells[u.searchParams.get('shell') ?? ''] ?? '/bin/sh'
    this.host = (F.services.find((x) => x.id === ins.service_id)?.slug ?? 'app') + '-' + ins.id.slice(4, 9)
    this.text({ type: 'ready', shell })
    this.out(`\x1b[2mBerth mock terminal · ${ins.id} on ${node.name} · ${shell}\x1b[0m\r\n`)
    this.prompt()
  }

  private input(s: string) {
    counters.terminal.typed += s
    for (const ch of s) {
      if (this.readyState !== 1) return
      if (this.pager) {
        if (ch === 'q') {
          this.pager = false
          this.out('\x1b[?1049l')
          this.prompt()
        }
        continue
      }
      if (ch === '\r' || ch === '\n') {
        this.out('\r\n')
        const cmd = this.line.trim()
        this.line = ''
        if (this.run(cmd)) return
        this.prompt()
      } else if (ch === '\x7f' || ch === '\b') {
        if (this.line) {
          this.line = this.line.slice(0, -1)
          this.out('\b \b')
        }
      } else if (ch === '\x03') {
        this.line = ''
        this.out('^C\r\n')
        this.prompt()
      } else if (ch === '\x04' && !this.line) {
        this.out('exit\r\n')
        this.exit(0)
        return
      } else if (ch >= ' ') {
        this.line += ch
        this.out(ch)
      }
    }
  }

  private exit(code: number) {
    this.text({ type: 'exit', code })
    this.close(1000)
  }

  /** Runs one command line; true when the session ended. */
  private run(cmd: string): boolean {
    const [name = '', ...args] = cmd.split(/\s+/)
    const w = (s: string) => this.out(s.replace(/\n/g, '\r\n') + '\r\n')
    switch (name) {
      case '':
        return false
      case 'exit': {
        const n = Number(args[0] ?? 0)
        this.exit(Number.isInteger(n) ? n : 2)
        return true
      }
      case 'echo':
        w(args.join(' '))
        return false
      case 'pwd':
        w(this.cwd)
        return false
      case 'whoami':
        w('root')
        return false
      case 'hostname':
        w(this.host)
        return false
      case 'ls':
        w('\x1b[1;34mnode_modules\x1b[0m  package.json  \x1b[1;34mpublic\x1b[0m  server.js  \x1b[1;34msrc\x1b[0m')
        return false
      case 'cd':
        this.cwd = args[0]?.startsWith('/') ? args[0] : args[0] ? `${this.cwd.replace(/\/$/, '')}/${args[0]}` : '/root'
        return false
      case 'stty':
        if (args[0] === 'size') w(`${this.rows} ${this.cols}`)
        return false
      case 'env':
      case 'printenv':
        w('PORT=3000\nNODE_ENV=production\nBERTH_SERVICE=web\nBERTH_ENVIRONMENT=production\nDATABASE_URL=***\nHOME=/root')
        return false
      case 'uname':
        w('Linux')
        return false
      case 'vtdemo':
        // Emulator fixture: graphemes, SGR and underline styles, colors, OSC 8.
        w(VT_DEMO)
        return false
      case 'less': {
        // A full-screen app: alternate screen, cursor addressing, reverse-video status line.
        this.pager = true
        const body = Array.from({ length: Math.max(1, this.rows - 1) }, (_, i) => `\x1b[${i + 1};1H${i === 0 ? 'PAGER-SCREEN' : '~'}`).join('')
        this.out(`\x1b[?1049h\x1b[H\x1b[2J${body}\x1b[${this.rows};1H\x1b[7m(END) q to quit\x1b[0m`)
        return true
      }
      default:
        w(`sh: ${name}: not found`)
        return false
    }
  }
}

// HTTPS: one store per scope key ("platform" or an org id). DNS providers and certificate
// requests are organization-scoped (DNS-PROVIDERS-AND-DB-TLS.md §3); the per-project alias
// below reads/writes the same org-level state, filtered and tagged by `project_id`.
const httpsStore = new Map<string, import('@/lib/types').ProjectHTTPS>()
const httpsStarted = new Map<string, number>()
const httpsRetryErrors = new Set<string>()
if (flag('https', 'default') === 'failed') {
  const updated_at = new Date().toISOString()
  const platformProvider = 'dns-retry-platform'
  httpsStore.set('platform', {
    providers: [{ id: platformProvider, name: 'platform DNS', kind: 'cloudflare', configured: true, updated_at, source: 'platform', zones: ['preview.berth.example.com'], zones_at: updated_at }],
    certificates: [
      { id: 'crt-retry-platform', provider_id: platformProvider, name: '*.retry.preview.berth.example.com', status: 'failed', error: 'DNS provider rejected the previous request.', attempts: 3, retry_at: new Date(Date.now() + 86400000).toISOString(), updated_at },
      { id: 'crt-issued-platform', provider_id: platformProvider, name: 'platform.issued.example.com', status: 'issued', error: '', attempts: 1, retry_at: '0001-01-01T00:00:00Z', updated_at },
    ],
  })
  // Simulates the org_https backfill (§3.1): prj_shop and prj_blog both belonged to org_harbor,
  // so their old project-scoped requests merge into one org entry, each keeping its project_id.
  const orgProvider = 'dns-retry-org_harbor'
  httpsStore.set('org_harbor', {
    scope: 'org',
    providers: [{ id: orgProvider, name: 'org_harbor DNS', kind: 'cloudflare', configured: true, updated_at, source: 'org', zones: ['example.com', 'retry.example.com'], zones_at: updated_at }],
    certificates: [
      { id: 'crt-retry-prj_shop', provider_id: orgProvider, name: 'prj_shop.retry.example.com', status: 'failed', error: 'DNS provider rejected the previous request.', attempts: 3, retry_at: new Date(Date.now() + 86400000).toISOString(), updated_at, project_id: 'prj_shop' },
      { id: 'crt-issued-prj_shop', provider_id: orgProvider, name: 'prj_shop.issued.example.com', status: 'issued', error: '', attempts: 1, retry_at: '0001-01-01T00:00:00Z', updated_at, project_id: 'prj_shop' },
      { id: 'crt-retry-prj_blog', provider_id: orgProvider, name: 'prj_blog.retry.example.com', status: 'failed', error: 'DNS provider rejected the previous request.', attempts: 3, retry_at: new Date(Date.now() + 86400000).toISOString(), updated_at, project_id: 'prj_blog' },
      { id: 'crt-issued-prj_blog', provider_id: orgProvider, name: 'prj_blog.issued.example.com', status: 'issued', error: '', attempts: 1, retry_at: '0001-01-01T00:00:00Z', updated_at, project_id: 'prj_blog' },
    ],
  })
}
/** The scope's own state (own providers only; shared platform providers are joined in by callers). */
function httpsState(key: string) {
  if (!httpsStore.has(key)) httpsStore.set(key, { providers: [], certificates: [] })
  const state = httpsStore.get(key)!
  for (const c of state.certificates) {
    const started = httpsStarted.get(c.id)
    if (started !== undefined) {
      const age = Date.now() - started
      c.status = age < 1000 ? 'pending' : age < 3500 ? 'issuing' : age < 6500 ? 'deploying' : 'issued'
      if (c.status === 'issued') {
        c.not_after = new Date(Date.now() + 90 * 86400000).toISOString()
        c.renew_after = new Date(Date.now() + 60 * 86400000).toISOString()
      }
    }
  }
  return state
}
function defaultZones(kind: string) {
  if (kind === 'cloudflare') return ['example.com', 'test.io']
  if (kind === 'route53') return ['example.net', 'aws.example.com']
  if (kind === 'digitalocean') return ['example.dev', 'do.example.com']
  if (kind === 'hetzner') return ['example.eu', 'hz.example.com']
  return ['example.org']
}
/** Token kinds carry `token`; the rest a `key_id` + `key_secret` pair. A new provider needs them; an edit may leave them blank. */
function providerCredentialError(b: any, creating: boolean) {
  const kind = b.kind ?? 'cloudflare'
  const token = kind === 'cloudflare' || kind === 'digitalocean' || kind === 'hetzner'
  if (!['cloudflare', 'route53', 'digitalocean', 'hetzner', 'alidns', 'tencentcloud', 'baiducloud'].includes(kind)) return err(422, 'invalid', 'unsupported provider kind', 'kind')
  if (token) {
    if (creating && !b.token) return err(422, 'invalid', 'token is required', 'token')
  } else if (creating ? !b.key_id || !b.key_secret : !!b.key_id !== !!b.key_secret) return err(422, 'invalid', 'key_id and key_secret are required together', 'key_id')
  return null
}
/** Platform providers shared into this org (§3.2), read-only and credential-free. */
function sharedPlatformProviders(orgId: string): import('@/lib/types').DNSProvider[] {
  return httpsState('platform').providers
    .filter((p) => (p.shared_org_ids ?? []).includes(orgId))
    .map((p) => ({ id: p.id, name: p.name, kind: p.kind, configured: true, updated_at: p.updated_at, zones: p.zones, zones_at: p.zones_at, source: 'platform' as const, shared: true as const }))
}
/** What an org can pick from: its own providers, then every platform provider shared into it. */
function orgVisibleProviders(orgId: string): import('@/lib/types').DNSProvider[] {
  return [...httpsState(orgId).providers.map((p) => ({ ...p, source: 'org' as const })), ...sharedPlatformProviders(orgId)]
}
/** A custom domain already added to one of the org's services (non-generated `F.domains`). */
function orgOwnsName(orgId: string, name: string): boolean {
  const n = name.trim().toLowerCase()
  const bare = n.startsWith('*.') ? n.slice(2) : n
  return F.domains.some((d) => {
    if (d.org_id !== orgId || d.generated) return false
    const h = d.hostname.toLowerCase()
    return h === n || h === bare || h.endsWith('.' + bare)
  })
}
/** Longest DNS-zone-suffix match among candidate providers (§3.3). */
function matchProviders(providers: import('@/lib/types').DNSProvider[], name: string) {
  const bare = name.trim().toLowerCase().replace(/^\*\./, '')
  const matches: { provider: import('@/lib/types').DNSProvider; zoneLen: number }[] = []
  for (const p of providers) {
    let best = -1
    for (const z of p.zones ?? []) {
      const zone = z.toLowerCase()
      if (bare === zone || bare.endsWith('.' + zone)) best = Math.max(best, zone.length)
    }
    if (best >= 0) matches.push({ provider: p, zoneLen: best })
  }
  if (!matches.length) return { ok: false as const, code: 'no_provider_for_zone' as const }
  const maxLen = Math.max(...matches.map((m) => m.zoneLen))
  const best = matches.filter((m) => m.zoneLen === maxLen)
  if (best.length > 1) return { ok: false as const, code: 'ambiguous_provider' as const, candidates: best.map((m) => m.provider.id) }
  return { ok: true as const, provider: best[0]!.provider }
}
/** Resolves (or validates) the provider for one requested name; see POST /orgs/{org}/https/certificates. */
function resolveCertProvider(orgId: string, visible: import('@/lib/types').DNSProvider[], explicitProviderId: string | undefined, name: string) {
  let provider: import('@/lib/types').DNSProvider | undefined
  if (explicitProviderId) {
    provider = visible.find((p) => p.id === explicitProviderId)
    if (!provider) return { ok: false as const, status: 404, code: 'not_found', message: 'DNS provider not found' }
  } else {
    const m = matchProviders(visible, name)
    if (!m.ok && m.code === 'no_provider_for_zone') return { ok: false as const, status: 422, code: 'no_provider_for_zone', message: `no DNS provider's zones match ${name}` }
    if (!m.ok) return { ok: false as const, status: 422, code: 'ambiguous_provider', message: `more than one DNS provider matches ${name}`, candidates: m.candidates }
    provider = m.provider
  }
  if (provider.source === 'platform' && !orgOwnsName(orgId, name)) {
    return { ok: false as const, status: 422, code: 'shared_name_not_owned', message: `${name} is not a domain this organization has added to a service` }
  }
  return { ok: true as const, providerId: provider.id }
}
/** Moves one certificate to another provider (PUT .../certificates/{id}/provider): issued/deploying keep serving, failed/pending re-queue. */
function moveCertificate(c: import('@/lib/types').ProjectHTTPS['certificates'][number], providerId: string) {
  if (c.status === 'issuing') return err(409, 'conflict', 'The certificate is being issued; try again shortly')
  c.provider_id = providerId
  if (c.status === 'failed' || c.status === 'pending') {
    c.status = 'pending'
    c.error = ''
    c.retry_at = '0001-01-01T00:00:00Z'
    httpsStarted.set(c.id, Date.now())
  }
  c.updated_at = new Date().toISOString()
  return undefined
}
/** DELETE .../providers/{id}[?replace_with=]; `visible` is what the scope may pick as a replacement. */
function deleteProvider(state: import('@/lib/types').ProjectHTTPS, platform: boolean, id: string, replaceWith: string | null, visible: import('@/lib/types').DNSProvider[]) {
  const idx = state.providers.findIndex((p) => p.id === id)
  if (idx < 0) return err(404, 'not_found', 'Provider not found')
  const used = state.certificates.filter((c) => c.provider_id === id)
  const isDefault = state.default_provider_id === id
  if (platform) {
    for (const [key, other] of httpsStore) {
      if (key !== 'platform' && other.certificates.some((c) => c.provider_id === id)) return err(409, 'provider_shared_in_use', 'Organizations still renew through this provider')
    }
  }
  if (!replaceWith) {
    if (used.length || isDefault) return err(409, 'provider_in_use', 'Certificates still use this provider')
  } else {
    if (replaceWith === id || !visible.some((p) => p.id === replaceWith)) return err(422, 'invalid', 'Invalid replacement provider', 'replace_with')
    if (used.some((c) => c.status === 'issuing')) return err(409, 'conflict', 'A certificate is being issued; try again shortly')
    for (const c of used) moveCertificate(c, replaceWith)
    if (isDefault) state.default_provider_id = replaceWith
  }
  state.providers.splice(idx, 1)
  return undefined
}
function orgView(orgId: string) {
  const state = httpsState(orgId)
  const visible = orgVisibleProviders(orgId)
  const visibleIds = new Set(visible.map((p) => p.id))
  const platformIds = new Set(httpsState('platform').providers.map((p) => p.id))
  // A certificate issued through a platform-shared provider keeps renewing after the share is
  // revoked (§3.2), but it is flagged here so the org can see why it is no longer re-selectable.
  const certificates = state.certificates.map((c) =>
    c.status === 'issued' && platformIds.has(c.provider_id) && !visibleIds.has(c.provider_id) ? { ...c, error: 'shared_revoked' } : c,
  )
  return { ...state, certificates, providers: visible, scope: 'org' as const }
}
on('GET', '/orgs/:org/https', (m) => {
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'Member required')
  return json(200, orgView(m[1]!))
})
on('PUT', '/orgs/:org/https/providers', (m, b) => {
  if (roleOverride !== 'owner') return err(403, 'forbidden', 'Owner required')
  const orgId = m[1]!
  const state = httpsState(orgId)
  const old = state.providers.find((p) => p.id === b.id)
  const credErr = providerCredentialError(b, !old)
  if (credErr) return credErr
  const now = new Date().toISOString()
  if (old) {
    old.name = b.name
    old.updated_at = now
  } else {
    if (state.providers.length >= 10) return err(422, 'invalid', 'at most 10 DNS providers per organization', 'id')
    const newId = rid('dns')
    const zones = defaultZones(b.kind)
    state.providers.push({ id: newId, kind: b.kind ?? 'cloudflare', name: b.name, configured: true, updated_at: now, source: 'org', zones, zones_at: now })
  }
  return json(200, orgView(orgId))
})
on('POST', '/orgs/:org/https/providers/:provider/test', (m) => {
  if (roleOverride !== 'owner') return err(403, 'forbidden', 'Owner required')
  const orgId = m[1]!
  // A platform provider shared into this org is visible but not testable here (only the
  // platform itself tests it): it is not in this org's own store, so this naturally 404s.
  const provider = httpsState(orgId).providers.find((p) => p.id === m[2])
  if (!provider) return err(404, 'not_found', 'Provider not found')
  if (!provider.zones) {
    provider.zones = defaultZones(provider.kind)
    provider.zones_at = new Date().toISOString()
  }
  return json(200, { ok: true })
})
on('POST', '/orgs/:org/https/certificates', (m, b) => {
  if (roleOverride !== 'owner') return err(403, 'forbidden', 'Owner required')
  const orgId = m[1]!
  const state = httpsState(orgId)
  const names = Array.from(new Set((Array.isArray(b?.names) ? b.names as string[] : []).map((n) => n.trim()).filter(Boolean)))
  if (!names.length) return err(422, 'invalid', 'at least one name is required', 'names')
  if (names.length > 20) return err(422, 'invalid', 'at most 20 unique names per request', 'names')
  const visible = orgVisibleProviders(orgId)
  const resolved: { name: string; providerId: string }[] = []
  for (const name of names) {
    const r = resolveCertProvider(orgId, visible, b?.provider_id, name)
    if (!r.ok) {
      if (r.code === 'ambiguous_provider') return json(r.status, { error: { code: r.code, message: r.message, candidates: r.candidates } })
      return err(r.status, r.code, r.message, 'names')
    }
    resolved.push({ name, providerId: r.providerId })
  }
  for (const { name, providerId } of resolved) {
    const existing = state.certificates.find((c) => c.name === name)
    if (existing) {
      if (existing.provider_id === providerId) continue
      if (existing.status === 'issuing' || existing.status === 'deploying' || existing.status === 'issued') return err(409, 'conflict', `${name} already has a certificate request in progress`, 'names')
      existing.provider_id = providerId
      existing.status = 'pending'
      existing.error = ''
      existing.retry_at = '0001-01-01T00:00:00Z'
      existing.updated_at = new Date().toISOString()
      if (b?.project_id) existing.project_id = b.project_id
      httpsStarted.set(existing.id, Date.now())
      continue
    }
    const id = rid('crtorg')
    state.certificates.push({ id, provider_id: providerId, name, status: 'pending', error: '', attempts: 1, retry_at: '0001-01-01T00:00:00Z', updated_at: new Date().toISOString(), project_id: b?.project_id ?? '' })
    httpsStarted.set(id, Date.now())
  }
  return json(200, orgView(orgId))
})
function retryCertificate(state: import('@/lib/types').ProjectHTTPS, id: string) {
  const c = state.certificates.find((c) => c.id === id)
  if (!c) return err(404, 'not_found', 'Certificate request not found')
  if (c.status !== 'failed') return err(409, 'conflict', 'Only failed requests can be retried')
  if (flag('httpsretry', 'ok') === 'error-once' && !httpsRetryErrors.has(id)) {
    httpsRetryErrors.add(id)
    return err(503, 'unavailable', 'Unable to queue the certificate request. Try again.')
  }
  c.status = 'pending'
  c.error = ''
  c.retry_at = '0001-01-01T00:00:00Z'
  c.updated_at = new Date().toISOString()
  httpsStarted.set(c.id, Date.now())
  return undefined
}
on('POST', '/orgs/:org/https/certificates/:certificate/retry', (m) => {
  if (roleOverride !== 'owner') return err(403, 'forbidden', 'Owner required')
  const orgId = m[1]!
  const state = httpsState(orgId)
  const failed = retryCertificate(state, m[2]!)
  if (failed) return failed
  return json(200, orgView(orgId))
})

on('PUT', '/orgs/:org/https/certificates/:certificate/provider', (m, b) => {
  if (roleOverride !== 'owner') return err(403, 'forbidden', 'Owner required')
  const orgId = m[1]!
  const c = httpsState(orgId).certificates.find((x) => x.id === m[2])
  if (!c) return err(404, 'not_found', 'Certificate request not found')
  if (!orgVisibleProviders(orgId).some((p) => p.id === b?.provider_id)) return err(404, 'not_found', 'DNS provider not found')
  const failed = moveCertificate(c, b.provider_id)
  if (failed) return failed
  return json(200, orgView(orgId))
})
on('DELETE', '/orgs/:org/https/providers/:provider', (m, _b, url) => {
  if (roleOverride !== 'owner') return err(403, 'forbidden', 'Owner required')
  const orgId = m[1]!
  const state = httpsState(orgId)
  const failed = deleteProvider(state, false, m[2]!, url.searchParams.get('replace_with'), orgVisibleProviders(orgId))
  if (failed) return failed
  return json(200, orgView(orgId))
})

// Deprecated per-project alias (docs/API.md "Organization HTTPS certificates"): reads and
// writes the same org-level state above, filtered/tagged to the URL's {project}.
on('GET', '/orgs/:org/projects/:project/https', (m) => {
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'Member required')
  const orgId = m[1]!, project = m[2]!
  const view = orgView(orgId)
  return json(200, { ...view, certificates: view.certificates.filter((c) => !c.project_id || c.project_id === project), deprecated: true })
})
on('PUT', '/orgs/:org/projects/:project/https/providers', (m, b) => {
  if (roleOverride !== 'owner') return err(403, 'forbidden', 'Owner required')
  const orgId = m[1]!
  const state = httpsState(orgId)
  const old = state.providers.find((p) => p.id === b.id)
  const credErr = providerCredentialError(b, !old)
  if (credErr) return credErr
  const now = new Date().toISOString()
  if (old) { old.name = b.name; old.updated_at = now }
  else state.providers.push({ id: rid('dns'), kind: b.kind ?? 'cloudflare', name: b.name, configured: true, updated_at: now, source: 'org', zones: defaultZones(b.kind), zones_at: now })
  const view = orgView(orgId)
  return json(200, { ...view, certificates: view.certificates.filter((c) => !c.project_id || c.project_id === m[2]), deprecated: true })
})
on('POST', '/orgs/:org/projects/:project/https/providers/:provider/test', (m) => {
  if (roleOverride !== 'owner') return err(403, 'forbidden', 'Owner required')
  const provider = httpsState(m[1]!).providers.find((p) => p.id === m[3])
  if (!provider) return err(404, 'not_found', 'Provider not found')
  if (!provider.zones) { provider.zones = defaultZones(provider.kind); provider.zones_at = new Date().toISOString() }
  return json(200, { ok: true })
})
on('POST', '/orgs/:org/projects/:project/https/certificates', (m, b) => {
  if (roleOverride !== 'owner') return err(403, 'forbidden', 'Owner required')
  const orgId = m[1]!, project = m[2]!
  const state = httpsState(orgId)
  const visible = orgVisibleProviders(orgId)
  const names = Array.from(new Set((Array.isArray(b?.names) ? b.names as string[] : []).map((n) => n.trim()).filter(Boolean)))
  for (const name of names) {
    const r = resolveCertProvider(orgId, visible, b?.provider_id, name)
    if (!r.ok) {
      if (r.code === 'ambiguous_provider') return json(r.status, { error: { code: r.code, message: r.message, candidates: r.candidates } })
      return err(r.status, r.code, r.message, 'names')
    }
    if (state.certificates.some((c) => c.name === name)) continue
    const id = rid('crtproj')
    state.certificates.push({ id, provider_id: r.providerId, name, status: 'pending', error: '', attempts: 1, retry_at: '0001-01-01T00:00:00Z', updated_at: new Date().toISOString(), project_id: project })
    httpsStarted.set(id, Date.now())
  }
  const view = orgView(orgId)
  return json(200, { ...view, certificates: view.certificates.filter((c) => !c.project_id || c.project_id === project), deprecated: true })
})
on('POST', '/orgs/:org/projects/:project/https/certificates/:certificate/retry', (m) => {
  if (roleOverride !== 'owner') return err(403, 'forbidden', 'Owner required')
  if (!F.projects.some((p) => p.org_id === m[1] && p.id === m[2])) return err(404, 'not_found', 'Project not found')
  const orgId = m[1]!, project = m[2]!, certId = m[3]!
  const state = httpsState(orgId)
  // A certificate request from another project in the same org is out of this scope's reach.
  const c = state.certificates.find((c) => c.id === certId)
  if (!c || (c.project_id && c.project_id !== project)) return err(404, 'not_found', 'Certificate request not found')
  const failed = retryCertificate(state, certId)
  if (failed) return failed
  const view = orgView(orgId)
  return json(200, { ...view, certificates: view.certificates.filter((c) => !c.project_id || c.project_id === project), deprecated: true })
})

const platformDBCertFlag = flag('dbcert', 'off') as 'off' | 'issued' | 'pending' | 'failed'
const platformDBCertState: { enabled: boolean; status: 'issued' | 'pending' | 'failed' | 'off' } =
  { enabled: platformDBCertFlag !== 'off', status: platformDBCertFlag }
// ?dbprovider=1 starts with a platform default DNS provider (a reload resets the in-page mock).
if (flag('dbprovider', '0') === '1') {
  const st = httpsState('platform'), now = new Date().toISOString()
  st.providers.push({ id: 'dns_platform_default', kind: 'cloudflare', name: 'Default DNS', configured: true, updated_at: now, source: 'platform', zones: defaultZones('cloudflare'), zones_at: now, shared_org_ids: [] })
  st.default_provider_id = 'dns_platform_default'
}
/** Mirrors the panel's platformDBCertState: issued, the request's state, else why it is off. */
function platformCertView() {
  const st = platformDBCertState
  if (st.status === 'issued') return { enabled: st.enabled, status: 'issued' as const }
  if (st.status === 'pending') return { enabled: st.enabled, status: 'pending' as const, reason: 'issuing' as const }
  if (st.status === 'failed') return { enabled: st.enabled, status: 'failed' as const, reason: 'failed' as const }
  const reason = !httpsState('platform').default_provider_id ? ('no_default_provider' as const) : ('not_enabled' as const)
  return { enabled: st.enabled, status: 'off' as const, reason }
}
function platformHTTPSState() {
  const state = httpsState('platform')
  return { ...state, scope: 'platform' as const, base_domain: 'preview.berth.example.com', db_certificate: platformDBCertState, providers: state.providers.map((p) => ({ ...p, source: 'platform' as const })) }
}
on('GET', '/platform/https', () => (platformAdmin ? json(200, platformHTTPSState()) : err(403, 'forbidden', 'Platform admin required')))
const demoSandboxExempt = new Set<string>()
on('GET', '/platform/demo', () =>
  platformAdmin
    ? json(200, { enabled: true, initialized: true, org_id: 'org_demo', org_slug: 'demows', org_name: 'Demo', user_email: 'demo@berth.demo', ttl_seconds: 14400, protected_projects: 1, temporary_projects: 2, temporary_services: 3 })
    : err(403, 'forbidden', 'Platform admin required'),
)
on('PUT', '/platform/orgs/:org/demo-sandbox-exemption', (m, b) => {
  if (!platformAdmin) return err(403, 'forbidden', 'Platform admin required')
  const exempt = Boolean(b?.exempt)
  const id = m[1] ?? ''
  if (exempt) demoSandboxExempt.add(id)
  else demoSandboxExempt.delete(id)
  return json(200, { org_id: id, exempt })
})
on('GET', '/platform/orgs', () => {
  if (!platformAdmin) return err(403, 'forbidden', 'Platform admin required')
  const items = F.orgs
    .map((o) => ({ id: o.id, name: o.name, slug: o.slug, created_at: o.created_at, demo_sandbox_exempt: demoSandboxExempt.has(o.id) }))
    .sort((a, b) => a.name.localeCompare(b.name) || a.id.localeCompare(b.id))
  return json(200, { items })
})
on('GET', '/platform/https/records', () => {
  if (!platformAdmin) return err(403, 'forbidden', 'Platform admin required')
  const items: import('@/lib/types').CertificateRecord[] = certificateRecords.map((c) => ({ ...c }))
  for (const [key] of httpsStore) {
    const platform = key === 'platform'
    const state = httpsState(key)
    if (!state.certificates.length) continue
    const org = platform ? undefined : F.orgs.find((o) => o.id === key)
    const visible = platform ? state.providers : orgVisibleProviders(key)
    for (const c of state.certificates) {
      const project = !platform && c.project_id ? F.projects.find((p) => p.id === c.project_id) : undefined
      items.push({
        id: c.id, names: [c.name], scope: platform ? 'platform' : 'project',
        ...(!platform && { org_id: key, org_name: org?.name ?? key, project_id: c.project_id || undefined, project_name: project?.name }),
        usages: platform ? ['preview'] : ['service'], status: c.status,
        provider_name: visible.find((p) => p.id === c.provider_id)?.name,
        issuer: c.status === 'issued' ? "Let's Encrypt" : undefined,
        attempts: c.attempts, error: c.error || undefined, retry_at: c.retry_at,
        not_after: c.not_after, renew_after: c.renew_after, updated_at: c.updated_at,
      })
    }
  }
  return json(200, { items, next: '' })
})
on('PUT', '/platform/https/providers', (_m, b) => {
  if (!platformAdmin) return err(403, 'forbidden', 'Owner required')
  const state = httpsState('platform')
  const old = state.providers.find((p) => p.id === b.id)
  const credErr = providerCredentialError(b, !old)
  if (credErr) return credErr
  const now = new Date().toISOString()
  if (b.shared_org_ids !== undefined) {
    const unknown = (b.shared_org_ids as string[]).find((id) => !F.orgs.some((o) => o.id === id))
    if (unknown) return err(422, 'invalid', `"${unknown}" is not an organization`, 'shared_org_ids')
  }
  if (old) {
    old.name = b.name
    old.updated_at = now
    if (b.shared_org_ids !== undefined) old.shared_org_ids = b.shared_org_ids
  } else {
    const newId = rid('dns')
    state.providers.push({ id: newId, kind: b.kind ?? 'cloudflare', name: b.name, configured: true, updated_at: now, source: 'platform', zones: defaultZones(b.kind), zones_at: now, shared_org_ids: b.shared_org_ids ?? [] })
  }
  return json(200, platformHTTPSState())
})
on('POST', '/platform/https/providers/:provider/test', (m) => {
  if (!platformAdmin) return err(403, 'forbidden', 'Platform admin required')
  const provider = httpsState('platform').providers.find((p) => p.id === m[1])
  if (!provider) return err(404, 'not_found', 'Provider not found')
  if (!provider.zones) {
    provider.zones = defaultZones(provider.kind)
    provider.zones_at = new Date().toISOString()
  }
  return json(200, { ok: true })
})
on('POST', '/platform/https/certificates', (_m, b) => {
  if (!platformAdmin) return err(403, 'forbidden', 'Owner required')
  const state = httpsState('platform')
  const names = Array.from(new Set((Array.isArray(b?.names) ? b.names as string[] : []).map((n) => n.trim()).filter(Boolean)))
  if (!names.length) return err(422, 'invalid', 'at least one name is required', 'names')
  const resolved: { name: string; providerId: string }[] = []
  for (const name of names) {
    let providerId = b?.provider_id as string | undefined
    if (!providerId) {
      const match = matchProviders(state.providers, name)
      if (!match.ok && match.code === 'no_provider_for_zone') return err(422, 'no_provider_for_zone', `no DNS provider's zones match ${name}`, 'names')
      if (!match.ok) return json(422, { error: { code: 'ambiguous_provider', message: `more than one DNS provider matches ${name}`, candidates: match.candidates } })
      providerId = match.provider.id
    } else if (!state.providers.some((p) => p.id === providerId)) return err(404, 'not_found', 'DNS provider not found')
    resolved.push({ name, providerId })
  }
  for (const { name, providerId } of resolved) {
    if (state.certificates.some((c) => c.name === name)) continue
    const id = rid('crtplat')
    state.certificates.push({ id, provider_id: providerId, name, status: 'pending', error: '', attempts: 1, retry_at: '0001-01-01T00:00:00Z', updated_at: new Date().toISOString() })
    httpsStarted.set(id, Date.now())
  }
  return json(200, platformHTTPSState())
})
on('POST', '/platform/https/certificates/:certificate/retry', (m) => {
  if (!platformAdmin) return err(403, 'forbidden', 'Platform admin required')
  const failed = retryCertificate(httpsState('platform'), m[1]!)
  if (failed) return failed
  return json(200, platformHTTPSState())
})
on('PUT', '/platform/https/certificates/:certificate/provider', (m, b) => {
  if (!platformAdmin) return err(403, 'forbidden', 'Platform admin required')
  const state = httpsState('platform')
  const c = state.certificates.find((x) => x.id === m[1])
  if (!c) return err(404, 'not_found', 'Certificate request not found')
  if (!state.providers.some((p) => p.id === b?.provider_id)) return err(404, 'not_found', 'DNS provider not found')
  const failed = moveCertificate(c, b.provider_id)
  if (failed) return failed
  return json(200, platformHTTPSState())
})
on('DELETE', '/platform/https/providers/:provider', (m, _b, url) => {
  if (!platformAdmin) return err(403, 'forbidden', 'Platform admin required')
  const state = httpsState('platform')
  const failed = deleteProvider(state, true, m[1]!, url.searchParams.get('replace_with'), state.providers)
  if (failed) return failed
  return json(200, platformHTTPSState())
})
on('PUT', '/platform/https/db-certificate', (_m, b) => {
  if (!platformAdmin) return err(403, 'forbidden', 'Platform admin required')
  platformDBCertState.enabled = !!b?.enabled
  platformDBCertState.status = b?.enabled ? 'issued' : 'off'
  return json(200, platformDBCertState)
})
on('PUT', '/platform/https/default-provider', (_m, b) => {
  if (!platformAdmin) return err(403, 'forbidden', 'Platform admin required')
  const state = httpsState('platform')
  const prev = state.default_provider_id
  if (b.rebind_certificates && prev && b.provider_id && prev !== b.provider_id) {
    const moving = state.certificates.filter((c) => c.provider_id === prev)
    if (moving.some((c) => c.status === 'issuing')) return err(409, 'conflict', 'A certificate is being issued; try again shortly')
    for (const c of moving) moveCertificate(c, b.provider_id)
  }
  state.default_provider_id = b.provider_id
  return json(200, platformHTTPSState())
})
// SQL fixtures only simulate bounded outcomes; the production agent validates SQL and permissions.
on('POST', '/orgs/:org/services/:service/query', async (m, b, url) => {
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'Member required')
  const svc = F.services.find((s) => s.id === m[2] && s.org_id === m[1])
  const env = F.environments.find((e) => e.id === url.searchParams.get('environment') && e.project_id === svc?.project_id && e.org_id === m[1])
  if (!svc || svc.source.type !== 'database' || !env) return err(404, 'not_found', 'Database environment not found')
  if (env.status === 'archived' || env.status === 'archiving') return err(422, 'invalid', 'Environment is archived')
  if (!['postgres', 'mysql', 'libsql'].includes(svc.source.database_kind ?? '')) return err(422, 'invalid', 'SQL is unavailable for this engine')
  const mode = b.mode ?? 'read'
  if (mode !== 'read' && mode !== 'write') return err(422, 'invalid', 'Invalid query mode', 'mode')
  if (mode === 'write' && roleOverride !== 'owner') return err(403, 'forbidden', 'Owner required for writes')
  if (mode === 'write' && b.confirm_write !== true) return err(422, 'confirm_required', 'Write confirmation required', 'confirm_write')
  if (typeof b.sql !== 'string' || !b.sql.trim() || new TextEncoder().encode(b.sql).length > 32768) return err(422, 'invalid', 'SQL must contain 1–32768 bytes', 'sql')
  const sql = b.sql.trim().replace(/;\s*$/, '')
  if (sql.includes(';') || !/^(select|with|insert|update|delete)\b/i.test(sql)) return err(422, 'invalid', 'Only one supported statement is allowed', 'sql')
  const mutation = /^(insert|update|delete)\b/i.test(sql) || (/^with\b/i.test(sql) && /\b(insert|update|delete)\b/i.test(sql))
  if (mutation && mode !== 'write') return err(422, 'invalid', 'Writes require confirmed write mode', 'sql')
  if (/\b(missing_table|syntax_error)\b/i.test(sql)) return err(422, 'invalid', 'Database query failed', 'sql')
  if (/\b(pg_sleep|sleep)\s*\(/i.test(sql)) await new Promise((resolve) => setTimeout(resolve, 2500))
  const truncated = /\bgenerate_series\s*\(/i.test(sql)
  const response = json(200, {
    columns: mutation ? [] : /\bfrom\b/i.test(sql) ? ['id', 'title', 'published_at'] : ['result'],
    rows: mutation ? [] : truncated ? Array.from({ length: 200 }, (_, i) => [String(i + 1)]) : /\bfrom\b/i.test(sql) ? [['1', 'Example record', null], ['2', 'Welcome to Berth', '2026-10-27']] : [['1']],
    affected_rows: mutation ? 1 : 0, truncated, duration_ms: 12, mode,
  })
  response.headers.set('Cache-Control', 'no-store')
  return response
})
// Bounded database browsing fixtures; production uses the scoped node command.
on('POST','/orgs/:org/services/:service/data',(m,b)=>{
 if(roleOverride==='viewer')return err(403,'forbidden','Member required')
 const svc=F.services.find(s=>s.id===m[2]);if(!svc||svc.source.type!=='database')return err(404,'not_found','Database not found')
 return json(200,b.collection?{columns:['id','title'],rows:[['1','Example record']],more:false,objects:false}:{columns:['schema','name'],rows:[['public',b.database==='ttt_backup'?'backup_jobs':'posts']],more:false,objects:true})
})
on('GET', '/orgs/:org/services/:service/data/databases', (m) => {
  if (roleOverride === 'viewer') return err(403, 'forbidden', 'Member required')
  const svc = F.services.find((s) => s.id === m[2] && s.org_id === m[1])
  if (!svc || svc.source.type !== 'database') return err(404, 'not_found', 'Database not found')
  if (svc.source.database_kind === 'redis') return json(200, { databases: ['0', '2'], default: '0', supported: true, more: false })
  return json(200, { databases: ['app', 'postgres', 'ttt_backup'], default: 'app', supported: true, more: false })
})
