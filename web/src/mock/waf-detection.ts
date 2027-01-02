// Mock of attack detection: the settings that travel with the WAF settings, detections and releases.
// Addresses are documentation ranges only.
import type { WAFSettings } from '@/lib/waf'
import type { BlockProblem } from '@/lib/api'
import type { WAFIPBlock } from '@/lib/waf-ip-blocks'
import { WAF_APP_EVENTS, WAF_MAX_EVENT_KEYS, WAF_SIGNALS, banActive, type WAFDetection, type WAFEventKey, type WAFDetectionNode, type WAFDetectionPolicy, type WAFScanGroup } from '@/lib/waf-detection'

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
type Err = (status: number, code: string, message: string, field?: string) => Response
type Kind = 'production' | 'previews'

export const defaultDetection = (): WAFDetectionPolicy => ({
  mode: 'observe', ban_scope: 'environment', observe_score: 30, limit_score: 60, ban_score: 100, limit_rpm: 30,
  ban_minutes: 15, repeat_ban_minutes: 60, max_ban_minutes: 1440, min_signals: 2, min_error_percent: 30, group_clients: 5,
  weights: { crs: 12, ssrf: 12, group: 15, probe: 8, method: 6, rate_limited: 2, auth: 2, notfound: 1, app: 2, routes: 2 }, allow_ips: [], exempt_paths: [], app_events_off: [],
})

/** The policy with a PUT's partial one applied: absent fields keep their value. */
export const mergeDetection = (old: WAFDetectionPolicy | undefined, patch: Partial<WAFDetectionPolicy> | undefined): WAFDetectionPolicy => {
  const base = old ?? defaultDetection()
  return { ...base, ...patch, weights: { ...base.weights, ...patch?.weights } }
}

const isIPOrRange = (v: string) => /^(\d{1,3}(\.\d{1,3}){3}(\/([1-9]|[12]\d|3[0-2]))?|[0-9a-fA-F:]*:[0-9a-fA-F:]*(\/([1-9]\d?|1[01]\d|12[0-8]))?)$/.test(v)

/** The server's validation message, or '' when the policy is valid. */
export function detectionProblem(p: WAFDetectionPolicy): string {
  if (!['off', 'observe', 'enforce'].includes(p.mode)) return 'detection.mode must be off, observe or enforce'
  if (!['environment', 'project', 'organization'].includes(p.ban_scope)) return 'detection.ban_scope must be environment, project or organization'
  if (p.limit_score <= p.observe_score || p.ban_score <= p.limit_score) return 'detection.ban_score the scores must rise from observe to limit to ban, up to 1000'
  if (p.repeat_ban_minutes < p.ban_minutes || p.max_ban_minutes < p.repeat_ban_minutes) return 'detection.max_ban_minutes the durations must rise from first to repeat to longest, up to 1440 minutes'
  if (!Number.isInteger(p.group_clients) || p.group_clients < 2 || p.group_clients > 64) return 'detection.group_clients must be 2-64'
  const ip = p.allow_ips.find((v) => !isIPOrRange(v))
  if (ip !== undefined) return `detection.allow_ips "${ip}" is not an IP address or CIDR range`
  const path = p.exempt_paths.find((v) => !v.startsWith('/') || v === '/' || /[*?;%\\]|\.\.|\/\//.test(v))
  if (path !== undefined) return `detection.exempt_paths "${path}" must be a literal path other than /`
  if (p.app_events_off.some((v) => !(WAF_APP_EVENTS as readonly string[]).includes(v))) return 'detection.app_events_off must be known event types'
  return ''
}

export function installWAFDetectionMock(
  on: (method: string, path: string, h: Handler) => void,
  deps: { fail: Err; json: (body: unknown, status?: number) => Response; role: () => string; flag: (name: string, fallback: string) => string; admin: () => boolean },
) {
  const { fail, json, role, flag } = deps
  const now = Date.now()
  const at = (minutes: number) => new Date(now + minutes * 60_000).toISOString()
  const sig = (...list: [string, number, number, string[]?][]) => list.map(([kind, count, points, types]) => ({ kind, count, points, ...(types ? { types } : {}) }))
  const base = (n: number, p: Partial<WAFDetection>): WAFDetection => ({
    id: `wdt_${String(999 - n).padStart(3, '0')}`, environment_id: 'env_shop_prod', service_id: 'svc_web', host: 'shop.example.com', nodes: ['node_tokyo1'],
    client: '203.0.113.7', level: 'observe', shadow: false, scope: 'environment', scope_id: 'env_shop_prod', score: 34, window_minutes: 5, requests: 58,
    signals: sig(['notfound', 22, 22], ['routes', 6, 12]), blocked: 0, started_at: at(-n * 11 - 2), updated_at: at(-n * 11 - 1), ...p,
  })
  // ?waf-detections=empty → a project nothing has happened to.
  const seeded: WAFDetection[] = flag('waf-detections', 'seeded') === 'empty' ? [] : [
    base(0, { level: 'ban', score: 118, requests: 64, signals: sig(['probe', 12, 80], ['auth', 9, 18], ['routes', 10, 20]), strike: 1, blocked: 37, expires_at: at(14) }),
    base(1, { level: 'ban', client: '2001:db8:9:1::/64', service_id: 'svc_api', host: 'api.example.com', nodes: ['node_tokyo1', 'node_tokyo2'], scope: 'project', scope_id: 'prj_shop', score: 140, requests: 210, signals: sig(['crs', 7, 80], ['probe', 5, 40], ['method', 4, 24]), strike: 2, blocked: 412, expires_at: at(52) }),
    base(2, { level: 'ban', client: '198.51.100.44', environment_id: '', service_id: '', host: '', nodes: [], scope: 'organization', scope_id: 'org_harbor', signals: [], foreign: true, blocked: 8, expires_at: at(9) }),
    base(3, { level: 'ban', shadow: true, client: '198.51.100.8', environment_id: 'env_shop_pr42', host: 'pr-42.example.com', score: 104, signals: sig(['probe', 9, 72], ['notfound', 30, 30]), expires_at: at(4) }),
    base(4, { level: 'limit', client: '203.0.113.81', score: 76, signals: sig(['app', 3, 36, ['signup_abuse', 'invite_limit']], ['auth', 21, 40]) }),
    base(5, { level: 'ban', client: '198.51.100.201', score: 109, signals: sig(['probe', 10, 80], ['method', 5, 30]), blocked: 21, expires_at: at(20), released_at: at(-30), released_by: 'usr_owner' }),
    base(6, { level: 'ban', client: '203.0.113.150', score: 133, requests: 41, window_minutes: 1440, signals: sig(['ssrf', 5, 60], ['probe', 7, 56], ['group', 1, 15]), strike: 3, blocked: 64, expires_at: at(-45) }),
    ...Array.from({ length: 18 }, (_, i) => base(7 + i, { client: `203.0.113.${20 + i}`, score: 31 + i })),
  ]
  const of = (project: string) => (project === 'prj_shop' ? seeded : [])
  const nodes = (project: string): WAFDetectionNode[] => project !== 'prj_shop' ? [] : [{ node: 'node_tokyo1', state: 'ok' }, { node: 'node_tokyo2', state: 'unsupported' }]

  installBlockMock(on, deps, () => seeded)

  let keys: (WAFEventKey & { project: string })[] = []
  const shown = ({ id, environment_id, created_by, created_at }: WAFEventKey): WAFEventKey => ({ id, environment_id, created_by, created_at })
  on('GET', '/orgs/:org/projects/:project/waf/event-keys', (m) => json({ items: keys.filter((k) => k.project === m[2]).map(shown) }))
  on('POST', '/orgs/:org/projects/:project/waf/event-keys', (m, body) => {
    if (role() === 'viewer') return fail(403, 'forbidden', 'member role required')
    if (keys.filter((k) => k.environment_id === body?.environment_id).length >= WAF_MAX_EVENT_KEYS) return fail(409, 'conflict', 'an environment has at most two security event keys; delete one first')
    const k = { id: `wek_${Math.random().toString(36).slice(2, 12)}`, project: m[2]!, environment_id: String(body?.environment_id), created_by: 'usr_owner', created_at: new Date().toISOString() }
    keys = [k, ...keys]
    return json({ ...shown(k), key: `${k.id}.${'0123456789abcdef'.repeat(4)}` }, 201)
  })
  on('DELETE', '/orgs/:org/projects/:project/waf/event-keys/:key', (m) => {
    if (role() === 'viewer') return fail(403, 'forbidden', 'member role required')
    if (!keys.some((k) => k.id === m[3] && k.project === m[2])) return fail(404, 'not_found', 'not found')
    keys = keys.filter((k) => k.id !== m[3])
    return new Response(null, { status: 204 })
  })
  on('GET', '/orgs/:org/projects/:project/waf/detections', (m, _b, url) => {
    const q = url.searchParams, limit = Number(q.get('limit') || 50)
    if (!Number.isInteger(limit) || limit < 1 || limit > 200) return fail(422, 'invalid_argument', 'limit must be 1-200', 'limit')
    const all = of(m[2]!).filter((d) => (!q.get('env') || d.environment_id === q.get('env')) && (!q.get('level') || d.level === q.get('level'))
      && (q.get('active') !== '1' || banActive(d, Date.now())) && (!q.get('before') || d.id < q.get('before')!))
    const items = all.slice(0, limit)
    const group = (cls: WAFScanGroup['class'], clients: number): WAFScanGroup => ({ class: cls, clients, nodes: 2, first_at: at(-600), last_at: at(-3) })
    const groups = of(m[2]!).length ? [group('files', 6), group('panels', 3)] : []
    return json({ items, ...(all.length > limit ? { next_before: items[limit - 1]!.id } : {}), nodes: nodes(m[2]!), groups })
  })
  on('POST', '/orgs/:org/projects/:project/waf/detections/:id/release', (m) => {
    if (role() === 'viewer') return fail(403, 'forbidden', 'member role required')
    const d = of(m[2]!).find((x) => x.id === m[3])
    if (!d) return fail(404, 'not_found', 'detection not found')
    if (!banActive(d, Date.now())) return fail(409, 'conflict', 'this ban is not in force')
    if (d.scope === 'organization' && role() !== 'owner') return fail(403, 'forbidden', 'releasing an organization-wide ban needs the owner role')
    d.released_at = new Date().toISOString()
    d.released_by = 'usr_owner'
    return json(d)
  })
}

/** Applies a settings PUT's detection patches to next, or answers why it cannot. */
export function applyDetection(old: WAFSettings, body: any, next: WAFSettings, role: string, fail: Err): Response | null {
  for (const key of ['production', 'previews'] as Kind[]) {
    const patch = body?.[key]?.detection as Partial<WAFDetectionPolicy> | undefined
    if (!patch) { next[key].detection = old[key].detection; continue }
    if (patch.ban_scope === 'organization' && role !== 'owner') return fail(403, 'forbidden', 'an organization-wide ban scope needs the owner role')
    const stray = Object.keys(patch.weights ?? {}).find((k) => !(WAF_SIGNALS as readonly string[]).includes(k))
    const merged = mergeDetection(old[key].detection, patch)
    const problem = stray ? `detection.weights "${stray}" must be a known signal with a weight of 0-50` : detectionProblem(merged)
    if (problem) return fail(422, 'invalid_argument', `${problem}: invalid argument`, 'settings')
    next[key].detection = merged
  }
  return null
}

// ---------- IP blocks ----------

// The addresses the mock refuses to block, and the caller's own.
const OWN_NODE = '198.51.100.250'
const OWN_PROXY = '203.0.113.250'
const SELF = '198.51.100.77'

type Block = WAFIPBlock & { project: string }

/** A public address or range, as [address, prefix length], or null. */
function readBlock(value: string): [string, number] | null {
  const [address = '', bits, extra] = value.trim().split('/')
  const v6 = address.includes(':')
  const size = v6 ? 128 : 32
  const n = bits === undefined ? size : Number(bits)
  if (extra !== undefined || !isIPOrRange(address) || !Number.isInteger(n) || n > size || n < (v6 ? 32 : 16)) return null
  if (/^(10|127)\.|^192\.168\.|^(fd|fe80|::1$)/i.test(address)) return null
  return [address, n]
}

const covers = (address: string, bits: number, ip: string) => address.includes(':') ? address === ip : bits === 32 ? address === ip
  : address.split('.').slice(0, Math.floor(bits / 8)).join('.') === ip.split('.').slice(0, Math.floor(bits / 8)).join('.')

function installBlockMock(
  on: (method: string, path: string, h: Handler) => void,
  { fail, json, role, admin, flag }: { fail: Err; json: (body: unknown, status?: number) => Response; role: () => string; flag: (name: string, fallback: string) => string; admin: () => boolean },
  detections: () => WAFDetection[],
) {
  const now = Date.now()
  const at = (minutes: number) => new Date(now + minutes * 60_000).toISOString()
  const entry = (n: number, p: Partial<Block>): Block => ({
    id: `wib_${String(900 - n).padStart(3, '0')}`, project: 'prj_shop', project_id: 'prj_shop', scope: 'project', address: '203.0.113.66',
    reason: '', created_by: 'usr_lin', created_at: at(-n - 1), blocked: 0, ...p,
  })
  let blocks: Block[] = flag('waf-blocks', 'seeded') === 'empty' ? [] : [
    entry(0, { address: '203.0.113.66', reason: 'Credential stuffing on sign-in', expires_at: at(23 * 60), blocked: 1284, last_hit_at: at(-2), scope: 'environment', environment_id: 'env_shop_prod' }),
    entry(40, { address: '2001:db8:77::/64', reason: 'Card testing', scope: 'organization', project_id: undefined, blocked: 96, last_hit_at: at(-55) }),
    entry(3000, { address: '198.51.100.90', reason: 'Load test from a partner', expires_at: at(-2000), blocked: 12 }),
    entry(5000, { address: '203.0.113.12', reason: 'Wrong office address', expires_at: at(1000), removed_at: at(-4900), removed_by: 'usr_lin' }),
    entry(70, { project: '', project_id: undefined, scope: 'platform', address: '198.51.100.140', reason: 'Abuse report', expires_at: at(6 * 24 * 60), blocked: 40210, last_hit_at: at(-1) }),
  ]
  const nodes: WAFDetectionNode[] = [{ node: 'node_tokyo1', state: 'ok' }, { node: 'node_tokyo2', state: 'unsupported' }]
  const active = (b: Block) => !b.removed_at && (!b.expires_at || Date.parse(b.expires_at) > Date.now())
  const view = ({ project: _project, ...b }: Block): WAFIPBlock => b
  const answer = (b: Block, status = 200) => json({ ...view(b), unsupported_nodes: ['node_tokyo2'] }, status)

  const install = (base: string, project: (m: RegExpMatchArray) => string, guard: () => Response | null) => {
    const id = (m: RegExpMatchArray) => m[m.length - 1]!
    on('GET', base, (m, _b, url) => {
      if (!admin() && !project(m)) return fail(403, 'forbidden', 'Platform admin required')
      const q = url.searchParams, limit = Number(q.get('limit') || 50)
      const all = blocks.filter((b) => b.project === project(m) && (q.get('active') !== '1' || active(b)) && (!q.get('before') || b.id < q.get('before')!))
        .sort((a, b) => a.id < b.id ? 1 : -1)
      return json({ items: all.slice(0, limit).map(view), ...(all.length > limit ? { next_before: all[limit - 1]!.id } : {}), nodes })
    })
    on('POST', base, (m, body) => {
      const denied = guard()
      if (denied) return denied
      const owner = !project(m) || role() === 'owner'
      if (body.scope === 'organization' && !owner) return fail(403, 'forbidden', 'only owners can block an address for the whole organization', 'scope')
      if (body.permanent && !owner) return fail(403, 'forbidden', 'only owners can block an address permanently', 'permanent')
      const parsed = readBlock(String(body.address ?? ''))
      if (!parsed) return fail(422, 'invalid_argument', 'not an IP address or a range in CIDR notation: invalid argument', 'address')
      const [address, bits] = parsed, problems: BlockProblem[] = []
      if (covers(address, bits, OWN_PROXY)) problems.push({ kind: 'proxy', hard: true, value: `${OWN_PROXY}/32` })
      if (covers(address, bits, OWN_NODE)) problems.push({ kind: 'node', hard: true })
      const allowed = detections().length ? ['198.51.100.9'] : []
      for (const ip of allowed) if (project(m) && body.scope !== 'organization' && covers(address, bits, ip)) problems.push({ kind: 'allow_list', hard: bits === 32, value: ip })
      if (covers(address, bits, SELF)) problems.push({ kind: 'self', hard: false, value: SELF })
      if (bits < (address.includes(':') ? 48 : 24)) problems.push({ kind: 'wide', hard: false })
      const hard = problems.some((p) => p.hard)
      if (hard || (problems.length && !body.confirm)) {
        return json({ error: { code: hard ? 'ip_block_refused' : 'ip_block_confirm', message: 'read the warnings', field: 'address', problems } }, 409)
      }
      const full = bits === (address.includes(':') ? 128 : 32) ? address : `${address}/${bits}`
      const scope = project(m) ? body.scope : 'platform'
      if (blocks.some((b) => active(b) && b.address === full && b.scope === scope && b.project === project(m))) return fail(409, 'conflict', 'this address is blocked already in this scope')
      const created = entry(0, {
        id: `wib_${Date.now()}`, project: project(m), project_id: scope === 'project' || scope === 'environment' ? project(m) : undefined, scope,
        environment_id: scope === 'environment' ? body.environment_id : undefined, address: full, reason: String(body.reason ?? '').trim(),
        created_at: new Date().toISOString(), ...(body.permanent ? {} : { expires_at: new Date(Date.now() + (body.duration_minutes ?? 60) * 60_000).toISOString() }),
      })
      blocks = [created, ...blocks]
      return answer(created, 201)
    })
    on('DELETE', `${base}/:block`, (m) => {
      const denied = guard()
      if (denied) return denied
      const b = blocks.find((x) => x.id === id(m) && x.project === project(m))
      if (!b) return fail(404, 'not_found', 'not found')
      if (!active(b)) return fail(409, 'conflict', 'this block is no longer in force')
      if (b.scope === 'organization' && role() !== 'owner') return fail(403, 'forbidden', 'only owners can lift a block of the whole organization')
      b.removed_at = new Date().toISOString()
      b.removed_by = 'usr_lin'
      return answer(b)
    })
  }
  install('/orgs/:org/projects/:project/waf/ip-blocks', (m) => m[2]!, () => role() === 'viewer' ? fail(403, 'forbidden', 'member role required') : null)
  install('/platform/waf/ip-blocks', () => '', () => admin() ? null : fail(403, 'forbidden', 'Platform admin required'))
}
