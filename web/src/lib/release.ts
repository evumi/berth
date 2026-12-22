// Pure helpers of release controls (freeze windows, policies) and of the deployment kinds they
// add (scale bookkeeping, "waiting for approval").
import { localeFor, pickLang, type Lang } from '@/i18n'
import { ApiError } from './api'
import type { Deployment, DeployStatus, FreezeWindow, ReleasePolicy, ReleasePolicyBody, ReleaseRole } from './types'

/** What a deployment shows as its status: the API status, or one of the two derived states. */
export type StatusKey = DeployStatus | 'awaiting_approval' | 'scale_done'

/** A deployment that only records a replica change; it deploys no code. */
export const isScale = (d: Pick<Deployment, 'trigger'>) => d.trigger === 'scale'

/**
 * Waiting for approval is a queued deployment with `awaiting_approval`; a scale that succeeded
 * ends `superseded`, which for it just means "done".
 */
export function statusKey(d: Pick<Deployment, 'status' | 'trigger' | 'awaiting_approval'>): StatusKey {
  if (d.status === 'queued' && d.awaiting_approval) return 'awaiting_approval'
  if (d.trigger === 'scale' && d.status === 'superseded') return 'scale_done'
  return d.status
}

/** The status an environment summary shows: waiting for approval, else its status, else 'none'. */
export function envStatusKey(st: { status?: DeployStatus; awaiting_approval?: boolean } | undefined): StatusKey | 'none' {
  if (!st?.status) return 'none'
  return st.status === 'queued' && st.awaiting_approval ? 'awaiting_approval' : st.status
}

/** The server refused a release because a freeze window is open. */
export const isFrozenError = (e: unknown): e is ApiError => e instanceof ApiError && e.code === 'release_frozen'

export const RELEASE_ROLES: readonly ReleaseRole[] = ['owner', 'eng', 'qa']

/** Normalize a release role set: owner is always included, member maps to eng, canonical order. */
export function normalizeReleaseRoles(roles: readonly string[] | undefined, legacy: string | undefined, fallback: readonly ReleaseRole[]): ReleaseRole[] {
  const set = new Set<ReleaseRole>(['owner'])
  if (roles && roles.length > 0) {
    for (const r of roles) {
      if (r === 'owner' || r === 'eng' || r === 'qa') set.add(r)
      else if (r === 'member') set.add('eng')
    }
  } else if (legacy) {
    if (legacy === 'member' || legacy === 'eng') set.add('eng')
    else if (legacy === 'qa') set.add('qa')
  } else {
    for (const r of fallback) set.add(r)
  }
  return RELEASE_ROLES.filter((r) => set.has(r))
}

function legacyFromRoles(roles: readonly ReleaseRole[]): 'owner' | 'eng' | 'qa' {
  if (roles.includes('eng')) return 'eng'
  if (roles.includes('qa')) return 'qa'
  return 'owner'
}

/** Defaults of a policy being created (nothing required, so saving it changes little). */
export function emptyPolicy(): ReleasePolicy {
  return {
    deployers: 'eng',
    deployer_roles: ['owner', 'eng'],
    required_approvals: 0,
    approvers: 'owner',
    approver_roles: ['owner'],
    forbid_self_approval: false,
    rollback_needs_approval: false,
    approval_timeout_hours: 24,
    freezes: [],
    updated_at: '',
  }
}

const DAY_MS = 86_400_000
const SUNDAY = Date.UTC(2023, 0, 1) // a Sunday: day d is this + d days

/** Localized weekday name of day 0 = Sunday .. 6. */
export function weekdayName(lang: Lang, day: number): string {
  return new Intl.DateTimeFormat(localeFor(lang), { weekday: 'long', timeZone: 'UTC' }).format(SUNDAY + (((day % 7) + 7) % 7) * DAY_MS)
}

export const browserZone = (): string => {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC'
  } catch {
    return 'UTC'
  }
}

/** A new window of the given kind; weekly ones default to Friday evening to Monday morning. */
export function newFreeze(kind: FreezeWindow['kind'], zone = browserZone()): FreezeWindow {
  if (kind === 'once') {
    const start = new Date(Math.ceil(Date.now() / 3_600_000) * 3_600_000)
    return { name: '', kind, start: start.toISOString(), end: new Date(start.getTime() + 24 * 3_600_000).toISOString() }
  }
  return { name: '', kind, start_day: 5, start_time: '18:00', end_day: 1, end_time: '09:00', timezone: zone }
}

/** Switching kind keeps the name and drops the other kind's fields. */
export function withKind(w: FreezeWindow, kind: FreezeWindow['kind'], zone?: string): FreezeWindow {
  return w.kind === kind ? w : { ...newFreeze(kind, zone), name: w.name }
}

/** `start_day` / `end_day` are absent from the JSON when 0 (Sunday): read them as 0, always write them. */
export function normalizeFreeze(w: FreezeWindow): FreezeWindow {
  if (w.kind === 'once') return { name: w.name, kind: 'once', start: w.start, end: w.end }
  return {
    name: w.name,
    kind: 'weekly',
    start_day: w.start_day ?? 0,
    start_time: w.start_time ?? '00:00',
    end_day: w.end_day ?? 0,
    end_time: w.end_time ?? '00:00',
    timezone: w.timezone || browserZone(),
  }
}

export function normalizePolicy(p: ReleasePolicy): ReleasePolicy {
  const deployer_roles = normalizeReleaseRoles(p.deployer_roles, p.deployers, ['owner', 'eng'])
  const approver_roles = normalizeReleaseRoles(p.approver_roles, p.approvers, ['owner'])
  return {
    ...p,
    deployers: legacyFromRoles(deployer_roles),
    deployer_roles,
    approvers: legacyFromRoles(approver_roles),
    approver_roles,
    freezes: (p.freezes ?? []).map(normalizeFreeze),
  }
}

const HHMM = /^([01]\d|2[0-3]):[0-5]\d$/

export type FreezeProblem = 'name' | 'range' | 'time' | 'zone'

/** What is wrong with a window, if anything (the server checks again). */
export function freezeProblem(w: FreezeWindow): FreezeProblem | undefined {
  if (!w.name.trim()) return 'name'
  if (w.kind === 'once') {
    const a = Date.parse(w.start ?? '')
    const b = Date.parse(w.end ?? '')
    return Number.isNaN(a) || Number.isNaN(b) || b <= a ? 'range' : undefined
  }
  if (!HHMM.test(w.start_time ?? '') || !HHMM.test(w.end_time ?? '')) return 'time'
  if (!w.timezone || !validZone(w.timezone)) return 'zone'
  return undefined
}

export function validZone(z: string): boolean {
  try {
    new Intl.DateTimeFormat('en', { timeZone: z })
    return true
  } catch {
    return false
  }
}

/** The first problem of a whole policy, as the window's index and kind, or undefined. */
export function policyProblem(p: ReleasePolicy): { index: number; problem: FreezeProblem } | undefined {
  for (const [index, w] of p.freezes.entries()) {
    const problem = freezeProblem(w)
    if (problem) return { index, problem }
  }
  return undefined
}

/**
 * The body to PUT: only the settable fields, whole-number settings clamped into the contract's
 * ranges. Never the stamps (`updated_at`, `updated_by`) or the scope ids.
 */
export function policyBody(p: ReleasePolicy): ReleasePolicyBody {
  const n = normalizePolicy(p)
  return {
    deployers: n.deployers,
    deployer_roles: n.deployer_roles,
    required_approvals: clampInt(n.required_approvals, 0, 3),
    approvers: n.approvers,
    approver_roles: n.approver_roles,
    forbid_self_approval: !!n.forbid_self_approval,
    rollback_needs_approval: !!n.rollback_needs_approval,
    approval_timeout_hours: clampInt(n.approval_timeout_hours, 1, 168),
    freezes: n.freezes,
  }
}

function clampInt(v: number, min: number, max: number): number {
  const x = Math.trunc(Number(v))
  return Number.isFinite(x) ? Math.min(max, Math.max(min, x)) : min
}

/** True when two policies say the same thing (the editor's dirty check; ignores update stamps). */
export function samePolicy(a: ReleasePolicy, b: ReleasePolicy): boolean {
  const strip = (p: ReleasePolicy) => {
    const { updated_at: _u, updated_by: _b, project_id: _p, ...rest } = normalizePolicy(p)
    return JSON.stringify(rest)
  }
  return strip(a) === strip(b)
}

/** `<input type="datetime-local">` value of an instant, in the browser's zone. */
export function toLocalInput(iso: string | undefined): string {
  const t = Date.parse(iso ?? '')
  if (Number.isNaN(t)) return ''
  const d = new Date(t)
  const p = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}T${p(d.getHours())}:${p(d.getMinutes())}`
}

/** The instant (RFC3339, UTC) a `datetime-local` value means in the browser's zone; '' when empty. */
export function fromLocalInput(v: string): string {
  const t = new Date(v).getTime()
  return Number.isNaN(t) ? '' : new Date(t).toISOString()
}

/** One line for a window, e.g. "Friday 18:00 to Monday 09:00 (Asia/Shanghai)". */
export function freezeSummary(w: FreezeWindow, lang: Lang): string {
  const sep = pickLang(lang, { zh: ' 至 ', en: ' to ', ja: ' 〜 ', es: ' a ' })
  if (w.kind === 'once') {
    const f = new Intl.DateTimeFormat(localeFor(lang), { dateStyle: 'medium', timeStyle: 'short' })
    const a = Date.parse(w.start ?? '')
    const b = Date.parse(w.end ?? '')
    if (Number.isNaN(a) || Number.isNaN(b)) return w.name
    return `${f.format(a)}${sep}${f.format(b)}`
  }
  const from = `${weekdayName(lang, w.start_day ?? 0)} ${w.start_time ?? ''}`
  const to = `${weekdayName(lang, w.end_day ?? 0)} ${w.end_time ?? ''}`
  return `${from}${sep}${to}${w.timezone ? ` (${w.timezone})` : ''}`
}

/** Who made a scale event: the autoscaler, else the member (by `names`) or the raw id. */
export function scaleActor(actor: string, names: (id: string) => string): { auto: boolean; name: string } {
  return actor === 'autoscale' ? { auto: true, name: '' } : { auto: false, name: names(actor) || actor }
}

/** The tabs of the release controls, read by the route's search validation too. */
export const RELEASE_SECTIONS = ['rules', 'freezes', 'pending'] as const
export type ReleaseSection = (typeof RELEASE_SECTIONS)[number]
