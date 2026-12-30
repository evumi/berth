// The node mesh's Headscale (docs/API.md "Mesh"): the API's shape and the page's rules.
// The shape mirrors internal/panel/meshadmin/types.go.

export interface MeshNodeRef { id: string; name: string }

/** A machine-readable code with an English message for codes this page does not know. */
export interface MeshReason {
  code: string
  message: string
  params?: Record<string, string>
}

export interface MeshIssue extends MeshReason {
  severity: 'info' | 'warning' | 'critical'
  /** Set: the issue is about these nodes, not about the whole mesh. */
  nodes?: MeshNodeRef[]
}

export interface MeshCertificate {
  host: string
  not_after: string | null
  issuer: string
  error: string
  restart_needed: boolean
}

export type MeshOperationKind = 'setup' | 'upgrade' | 'rollback' | 'restart' | 'certificate'

export interface MeshOperation {
  id: string
  kind: MeshOperationKind
  state: 'running' | 'done' | 'failed' | 'rolled_back'
  step: string
  from: string
  to: string
  error: string
  started_at: string
  finished_at: string | null
  missing_nodes: MeshNodeRef[] | null
  /** The record the admin has to add while the "dns" step waits. */
  dns?: { name: string; type: string; value: string }
  /** A set-up that was cancelled and is still being taken back; there is no operation once it is. */
  cancelling?: boolean
}

export type MeshCertMode = 'files' | 'berth'

export interface MeshStatus {
  mode: 'disabled' | 'external' | 'managed'
  config_source: 'flags' | 'database' | ''
  private_network: boolean
  login_server: string
  container: string
  health: 'ok' | 'down' | 'unknown'
  health_since: string | null
  health_error: string
  version: string
  nodes_online: number
  nodes_total: number
  memory_mb: number | null
  checked_at: string | null
  certificates: MeshCertificate[] | null
  cert_mode: MeshCertMode | ''
  cert_berth_blocked: MeshReason | null
  api_key: { prefix: string; expires_at: string | null; source: 'environment' | 'database' | ''; rotates: boolean; error: string }
  adoption: { available: boolean; reasons: MeshReason[] | null; checked_at: string | null } | null
  drift: MeshReason | null
  managed_at: string | null
  upgrade: {
    available: boolean
    target: string
    blocked: MeshReason[] | null
    relayed_nodes: MeshNodeRef[] | null
    previous: string
    previous_until: string | null
  }
  operation: MeshOperation | null
  issues: MeshIssue[] | null
  setup: { domain: string; public_ip: string; dns_managed: boolean; blocked: MeshReason[] | null; tailscale_command: string } | null
}

export const MESH_STEPS: Record<MeshOperationKind, readonly string[]> = {
  setup: ['preflight', 'dns', 'certificate', 'install', 'api_key', 'restart', 'join'],
  upgrade: ['prepare', 'pull', 'backup', 'trial', 'switch', 'verify', 'nodes', 'commit'],
  rollback: ['prepare', 'switch', 'verify', 'commit'],
  restart: ['restart', 'verify'],
  certificate: ['issue', 'install', 'restart', 'verify'],
}

export const MESH_POLL_RUNNING = 2_000
export const MESH_POLL_IDLE = 30_000

/** The operation that is running now, if any. */
export function runningOperation(s: MeshStatus | undefined): MeshOperation | null {
  return s?.operation?.state === 'running' ? s.operation : null
}

/** Failed polls keep the last status, so an operation is still followed while the panel is away. */
export function meshPollInterval(s: MeshStatus | undefined): number {
  return runningOperation(s) ? MESH_POLL_RUNNING : MESH_POLL_IDLE
}

/**
 * Failed polls that are the set-up's own panel restart, not an error. The panel can go away
 * before a poll sees the "restart" step, and "api_key" is shorter than a poll: both steps before
 * it count too.
 */
export function meshRestarting(s: MeshStatus | undefined, failing: boolean): boolean {
  const op = runningOperation(s)
  return failing && op?.kind === 'setup' && ['install', 'api_key', 'restart'].includes(op.step)
}

/** A set-up can be cancelled until the panel restarts with the mesh. */
export function setupCancellable(op: MeshOperation | null | undefined): boolean {
  return !!op && op.state === 'running' && op.kind === 'setup' && MESH_STEPS.setup.indexOf(op.step) < MESH_STEPS.setup.indexOf('restart')
}

/** The nodes have private addresses, so the set-up is not for this platform; undefined: it may be. */
export function privateNetworkReason(s: MeshStatus): MeshReason | undefined {
  return s.setup?.blocked?.find((r) => r.code === 'private_network')
}

export type MeshAction = 'setup' | 'recheck' | 'adopt' | 'restart' | 'certificate' | 'rotate_key' | 'keep_key' | 'release'

/** The buttons of the mesh card. None while an operation runs. */
export function meshActions(s: MeshStatus): MeshAction[] {
  if (runningOperation(s)) return []
  if (s.mode === 'disabled') return privateNetworkReason(s) ? [] : ['setup']
  if (s.mode === 'external') return s.adoption?.available ? ['recheck', 'adopt'] : ['recheck']
  // The server refuses every operation on a container it does not recognize.
  if (s.drift) return ['recheck', 'adopt', 'release']
  return ['recheck', 'restart', 'certificate', s.api_key.source === 'database' ? 'rotate_key' : 'keep_key', 'release']
}

/** The version a manual rollback would return to; "" when it is not offered. */
export function rollbackVersion(s: MeshStatus, now = Date.now()): string {
  const { previous, previous_until: until } = s.upgrade
  if (s.mode !== 'managed' || s.drift || !previous || runningOperation(s)) return ''
  return until && Date.parse(until) <= now ? '' : previous
}

const parts = (v: string) => /^v?(\d+)\.(\d+)\.(\d+)/.exec(v)?.slice(1).map(Number)

/** -1, 0 or 1; null when a version cannot be read. */
export function compareVersions(a: string, b: string): number | null {
  const x = parts(a), y = parts(b)
  if (!x || !y) return null
  for (let i = 0; i < 3; i++) if (x[i] !== y[i]) return x[i]! < y[i]! ? -1 : 1
  return 0
}

export type MeshUpgradeState = 'running' | 'available' | 'current' | 'ahead' | 'unknown'

export function meshUpgradeState(s: MeshStatus): MeshUpgradeState {
  const op = runningOperation(s)
  if (op && (op.kind === 'upgrade' || op.kind === 'rollback')) return 'running'
  if (s.upgrade.available) return 'available'
  const order = compareVersions(s.version, s.upgrade.target)
  return order === null ? 'unknown' : order < 0 ? 'available' : order > 0 ? 'ahead' : 'current'
}

/** Why the offered upgrade cannot start; "already current" is the state, not an obstacle. */
export function upgradeBlockers(s: MeshStatus): MeshReason[] {
  return (s.upgrade.blocked ?? []).filter((r) => r.code !== 'already_current')
}

const LABEL = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/
export function validMeshDomain(v: string): boolean {
  const labels = v.trim().toLowerCase().split('.')
  return v.trim().length <= 253 && labels.length >= 2 && labels.every((l) => LABEL.test(l)) && !/^\d+$/.test(labels.at(-1)!)
}

/** A private address as `--backend-ip` takes it. It goes into a command, so nothing else passes. */
export function validPrivateIP(v: string): boolean {
  const s = v.trim()
  const m = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/.exec(s)
  if (m) {
    const [a, b, c, d] = m.slice(1).map(Number) as [number, number, number, number]
    if ([a, b, c, d].some((x) => x > 255)) return false
    return a === 10 || (a === 172 && b >= 16 && b <= 31) || (a === 192 && b === 168) || (a === 100 && b >= 64 && b <= 127)
  }
  // IPv6 unique local addresses, with at most one "::".
  const halves = s.split('::')
  const groups = halves.flatMap((h) => (h ? h.split(':') : []))
  return /^f[cd][0-9a-f]{2}:/i.test(s) && groups.every((g) => /^[0-9a-f]{1,4}$/i.test(g)) && (halves.length === 1 ? groups.length === 8 : halves.length === 2 && groups.length < 8)
}

export type JoinVia = 'ask' | 'private' | 'mesh'
/**
 * How another machine reaches this one. Without a mesh it needs a private address; a single node
 * still has the choice to set one up instead.
 */
export function joinVia(s: MeshStatus | undefined, nodes: number): JoinVia {
  if (s?.mode !== 'disabled') return 'mesh'
  return nodes > 1 ? 'private' : 'ask'
}

export type SetupView = 'form' | 'progress' | 'done'
/** `followed` is the set-up this dialog saw running: an older finished one is not news. */
export function setupView(s: MeshStatus | undefined, followed: string): SetupView {
  const op = s?.operation
  if (op?.kind !== 'setup') return 'form'
  if (op.state === 'running') return 'progress'
  return op.state === 'done' && op.id === followed ? 'done' : 'form'
}

// ---------- issues ----------

const SEVERITY = { critical: 0, warning: 1, info: 2 } as const

/** Issues of the mesh as a whole, worst first. */
export function meshIssues(s: MeshStatus | undefined): MeshIssue[] {
  return (s?.issues ?? []).filter((i) => !i.nodes?.length).sort((a, b) => (SEVERITY[a.severity] ?? 1) - (SEVERITY[b.severity] ?? 1))
}

/** Issues about single nodes, by node id. */
export function nodeMeshIssues(s: MeshStatus | undefined): Map<string, MeshIssue[]> {
  const out = new Map<string, MeshIssue[]>()
  for (const i of s?.issues ?? []) for (const n of i.nodes ?? []) out.set(n.id, [...(out.get(n.id) ?? []), i])
  return out
}

/** As long as the server points a failure out (meshadmin failureShown). */
const FAILURE_SHOWN = 7 * 86_400_000

/** The last operation when its outcome still needs a look. */
export function unresolvedOperation(s: MeshStatus, now = Date.now()): MeshOperation | null {
  const op = s.operation
  if (!op || op.state === 'running') return null
  if (op.state === 'done') {
    // The operation lists who was away when it ended; the issue, who still is.
    const away = s.issues?.find((i) => i.code === 'nodes_missing')?.nodes
    return away?.length && rollbackVersion(s, now) ? { ...op, missing_nodes: away } : null
  }
  return op.finished_at && now - Date.parse(op.finished_at) >= FAILURE_SHOWN ? null : op
}

/** Fills `{name}` from params; null when one is missing, so that a sentence never has a hole. */
export function fillText(template: string, params: Record<string, string>): string | null {
  let whole = true
  const text = template.replace(/\{(\w+)\}/g, (_, k: string) => {
    if (!params[k]) whole = false
    return params[k] ?? ''
  })
  return whole ? text : null
}

interface ReasonTexts { reasons: Record<string, string> }
/** The page's own text; "" for a code or params it does not know. */
export function knownReasonText(m: ReasonTexts, r: MeshReason): string {
  return (Object.hasOwn(m.reasons, r.code) && fillText(m.reasons[r.code]!, r.params ?? {})) || ''
}

export function reasonText(m: ReasonTexts, r: MeshReason): string {
  return knownReasonText(m, r) || r.message || r.code
}

interface IssueTexts { issues: Record<string, { title: string; fix: string }>; days: (n: number) => string }
/** A title and what to do; an unknown code shows the server's sentence alone. */
export function issueText(m: IssueTexts, i: MeshIssue): { title: string; fix: string } {
  const params = { ...i.params }
  let code = i.code
  if (params.days !== undefined) {
    const days = Number(params.days)
    if (days < 0 && code.endsWith('_expiring')) code = code.replace(/_expiring$/, '_expired')
    params.days = Number.isFinite(days) ? m.days(days) : ''
  }
  const known = Object.hasOwn(m.issues, code) ? m.issues[code] : undefined
  const title = known && fillText(known.title, params)
  if (!title) return { title: i.message || i.code, fix: '' }
  return { title, fix: fillText(known.fix, params) ?? i.message }
}

/** Whole days until `iso`, negative once it has passed; null when unknown. */
export function daysUntil(iso: string | null | undefined, now = Date.now()): number | null {
  const at = iso ? Date.parse(iso) : NaN
  return Number.isNaN(at) || at <= 0 ? null : Math.floor((at - now) / 86_400_000)
}

/** "3 / 4"; null when Headscale was not asked or did not tell, which is not the same as no nodes. */
export function nodesOnlineText(s: MeshStatus): string | null {
  if (!s.checked_at || (s.nodes_total === 0 && (s.health !== 'ok' || s.api_key.error))) return null
  return `${s.nodes_online} / ${s.nodes_total}`
}

/** The manual upgrade is described where the panel is connected to Headscale. */
export function manualUpgradeDoc(lang: string): string {
  const base = 'https://github.com/evumi/berth/blob/main/docs/'
  return base + (lang === 'zh' ? 'DEPLOYMENT.zh-CN.md#84-连接-panel-与-headscale' : 'DEPLOYMENT.md#84-connect-the-panel-to-headscale')
}
