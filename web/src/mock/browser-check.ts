import type { BrowserCheckRange, BrowserCheckRecords, CheckCounts, CheckKind } from '@/lib/browser-check'
import type { WAFSettings } from '@/lib/waf'

type Err = (status: number, code: string, message: string, field?: string) => Response
type Env = 'production' | 'previews'
const HOUR = 3600e3
const KINDS: CheckKind[] = ['pages', 'light', 'full', 'refused', 'would_light', 'would_full', 'would_refuse', 'passed_light', 'passed_full', 'failed', 'observed']

/** Merges a patch's attack_mode as the panel does: absent fields keep their value. */
export function mergeAttackMode(old: WAFSettings, body: Partial<WAFSettings>, next: WAFSettings, fail: Err): Response | null {
  for (const env of ['production', 'previews'] as const) {
    const patch = body[env]?.attack_mode
    if (!patch) {
      next[env] = { ...next[env], attack_mode: old[env].attack_mode }
      continue
    }
    const merged = { ...old[env].attack_mode, ...patch }
    if (merged.adaptive === 'off') delete merged.adaptive
    if (merged.adaptive === 'on' && old[env].attack_mode?.adaptive !== 'on' && next[env].detection?.mode === 'off')
      return fail(422, 'invalid', 'attack_mode.adaptive needs attack detection: turn detection on for this environment first', 'attack_mode.adaptive')
    next[env] = { ...next[env], attack_mode: merged }
  }
  return null
}

/** Made-up counts of one hour: busier by day, the same on every read. */
function hourCounts(at: number, would: boolean, high: boolean): CheckCounts {
  const hour = at / HOUR
  const day = Math.max(0.15, Math.sin((new Date(at).getUTCHours() - 2) / 24 * Math.PI * 2) + 0.9)
  const vary = 1 + (Math.sin(hour * 12.9898) % 0.4)
  const pages = Math.round(460 * day * vary)
  const light = Math.round(pages * (high ? 0.018 : 0.0034) * (1 + Math.sin(hour / 7) * 0.5))
  const full = Math.round(pages * (high ? 0.004 : 0.0006) * (1 + Math.cos(hour / 11)))
  const refused = Math.round(1.1 * day * vary)
  if (would) return { pages, observed: pages, would_light: light, would_full: full, would_refuse: refused }
  return { pages, light, full, refused, passed_light: Math.round(light * 0.97), passed_full: Math.round(full * 0.86), failed: Math.round(full * 0.05) }
}

const zero = (): CheckCounts => Object.fromEntries(KINDS.map((k) => [k, 0]))
const add = (to: CheckCounts, from: CheckCounts) => {
  for (const k of KINDS) to[k] = (to[k] ?? 0) + (from[k] ?? 0)
}

export function browserCheckRecords(settings: WAFSettings, url: URL, flag: string, fail: Err, now = Date.now()): Response {
  const env = (url.searchParams.get('env') || 'production') as Env
  const range = (url.searchParams.get('range') || '7d') as BrowserCheckRange
  if (env !== 'production' && env !== 'previews') return fail(422, 'invalid', 'env must be production or previews', 'env')
  if (!['24h', '7d', '30d'].includes(range)) return fail(422, 'invalid', 'range must be 24h, 7d or 30d', 'range')
  const am = settings[env].attack_mode
  const mode = am?.enabled ? 'always' : am?.adaptive === 'observe' || am?.adaptive === 'on' ? am.adaptive : 'off'
  // Previews have nothing recorded until something is switched on there.
  const empty = flag === 'empty' || (env === 'previews' && mode === 'off')
  const thisHour = Math.floor(now / HOUR) * HOUR
  const days = flag === 'new' ? 3 : 40
  const since = empty ? null : thisHour - days * 24 * HOUR
  // "Off" shows what was observed before it was switched off.
  const would = mode === 'observe' || mode === 'off'
  const step = range === '24h' ? HOUR : 24 * HOUR
  const n = range === '24h' ? 24 : range === '7d' ? 7 : 30
  const from = Math.floor(now / step) * step - (n - 1) * step
  const sum = (start: number, end: number) => {
    const out = zero()
    if (since !== null) for (let at = Math.max(start, since); at < Math.min(end, thisHour + HOUR); at += HOUR) add(out, hourCounts(at, would, flag === 'high'))
    return out
  }
  const items = Array.from({ length: n }, (_, i) => ({ at: new Date(from + i * step).toISOString(), counts: sum(from + i * step, from + (i + 1) * step) }))
  const total = zero()
  for (const item of items) add(total, item.counts)
  const body: BrowserCheckRecords = {
    range, env, mode, items, total,
    since: since === null ? null : new Date(since).toISOString(),
    last7d: { total: sum(Math.floor(now / (24 * HOUR)) * 24 * HOUR - 6 * 24 * HOUR, thisHour + HOUR), observed_days: since === null ? 0 : Math.min(7, days) },
  }
  return new Response(JSON.stringify(body), { headers: { 'Content-Type': 'application/json' } })
}
