// Cron schedules in the browser: a parser that mirrors internal/cronexpr (so the dialog can say
// what is wrong and what a schedule means while typing; the API's GET .../cron/schedule stays
// authoritative for the next run times), a human description, and run helpers.
import type { CronJob, CronRun, CronRunStatus } from './types'

export interface Schedule {
  minute: Set<number>
  hour: Set<number>
  dom: Set<number>
  month: Set<number>
  dow: Set<number>
  domStar: boolean
  dowStar: boolean
  fields: [string, string, string, string, string]
}

const MACROS: Record<string, string> = {
  '@yearly': '0 0 1 1 *',
  '@annually': '0 0 1 1 *',
  '@monthly': '0 0 1 * *',
  '@weekly': '0 0 * * 0',
  '@daily': '0 0 * * *',
  '@midnight': '0 0 * * *',
  '@hourly': '0 * * * *',
}
const MONTHS = ['jan', 'feb', 'mar', 'apr', 'may', 'jun', 'jul', 'aug', 'sep', 'oct', 'nov', 'dec']
const DAYS = ['sun', 'mon', 'tue', 'wed', 'thu', 'fri', 'sat']

type Field = { name: string; min: number; max: number; names?: string[]; namesFrom?: number }
const F: Field[] = [
  { name: 'minute', min: 0, max: 59 },
  { name: 'hour', min: 0, max: 23 },
  { name: 'day of month', min: 1, max: 31 },
  { name: 'month', min: 1, max: 12, names: MONTHS, namesFrom: 1 },
  { name: 'day of week', min: 0, max: 7, names: DAYS, namesFrom: 0 },
]

export class ScheduleError extends Error {}

function value(s: string, f: Field): number {
  if (s === '') throw new ScheduleError(`${f.name}: missing value`)
  if (f.names) {
    const i = f.names.indexOf(s.toLowerCase())
    if (i >= 0) return i + (f.namesFrom ?? 0)
  }
  if (!/^\d+$/.test(s)) throw new ScheduleError(`${f.name}: "${s}" is not a number`)
  const v = Number(s)
  if (v < f.min || v > f.max) throw new ScheduleError(`${f.name}: ${v} is outside ${f.min}-${f.max}`)
  return v
}

function parseField(s: string, f: Field): Set<number> {
  const out = new Set<number>()
  const top = f.name === 'day of week' ? 6 : f.max
  for (const part of s.split(',')) {
    if (part === '') throw new ScheduleError(`${f.name}: empty list item in "${s}"`)
    const [rng, stepStr, extra] = part.split('/')
    if (extra !== undefined) throw new ScheduleError(`${f.name}: invalid step in "${part}"`)
    let lo = f.min
    let hi = top
    if (rng !== '*' && rng !== '?') {
      const [a, b, more] = rng!.split('-')
      if (more !== undefined) throw new ScheduleError(`${f.name}: invalid range "${rng}"`)
      lo = value(a!, f)
      hi = lo
      if (b !== undefined) {
        hi = value(b, f)
        if (hi < lo) throw new ScheduleError(`${f.name}: range "${rng}" goes backwards`)
      } else if (stepStr !== undefined) hi = top
    }
    let step = 1
    if (stepStr !== undefined) {
      if (!/^\d+$/.test(stepStr) || Number(stepStr) <= 0 || Number(stepStr) > f.max + 1) throw new ScheduleError(`${f.name}: invalid step "${stepStr}"`)
      step = Number(stepStr)
    }
    for (let v = lo; v <= hi; v += step) out.add(v)
  }
  return out
}

/** Parses a 5-field expression or a macro; throws ScheduleError with an English reason. */
export function parseSchedule(expr: string): Schedule {
  let e = expr.trim()
  if (!e) throw new ScheduleError('the schedule is empty')
  if (e.length > 200) throw new ScheduleError('the schedule is longer than 200 characters')
  if (e.startsWith('@')) {
    const m = MACROS[e.toLowerCase()]
    if (!m) throw new ScheduleError(`unknown schedule "${e}"`)
    e = m
  }
  const f = e.split(/\s+/)
  if (f.length !== 5) throw new ScheduleError(`a schedule has 5 fields, not ${f.length}`)
  const dow = parseField(f[4]!, F[4]!)
  if (dow.has(7)) {
    dow.delete(7)
    dow.add(0)
  }
  const s: Schedule = {
    minute: parseField(f[0]!, F[0]!),
    hour: parseField(f[1]!, F[1]!),
    dom: parseField(f[2]!, F[2]!),
    month: parseField(f[3]!, F[3]!),
    dow,
    domStar: f[2] === '*' || f[2] === '?',
    dowStar: f[4] === '*' || f[4] === '?',
    fields: f as Schedule['fields'],
  }
  if (!nextRun(s, new Date(Date.UTC(2000, 0, 1)))) throw new ScheduleError('the schedule never runs (no such date)')
  return s
}

export function validSchedule(expr: string): string | undefined {
  try {
    parseSchedule(expr)
    return undefined
  } catch (e) {
    return e instanceof Error ? e.message : String(e)
  }
}

function dayMatches(s: Schedule, d: Date): boolean {
  const dm = s.dom.has(d.getUTCDate())
  const wm = s.dow.has(d.getUTCDay())
  if (s.domStar && s.dowStar) return true
  if (s.domStar) return wm
  if (s.dowStar) return dm
  return dm || wm
}

/** The first run strictly after `after` (UTC minutes), or undefined within 30 years. */
export function nextRun(s: Schedule, after: Date): Date | undefined {
  let t = Math.floor(after.getTime() / 60_000) * 60_000 + 60_000
  const limit = t + 30 * 366 * 86_400_000
  while (t < limit) {
    const d = new Date(t)
    if (!s.month.has(d.getUTCMonth() + 1)) {
      t = Date.UTC(d.getUTCFullYear(), d.getUTCMonth() + 1, 1)
      continue
    }
    if (!dayMatches(s, d)) {
      t = Date.UTC(d.getUTCFullYear(), d.getUTCMonth(), d.getUTCDate() + 1)
      continue
    }
    if (!s.hour.has(d.getUTCHours())) {
      t = Date.UTC(d.getUTCFullYear(), d.getUTCMonth(), d.getUTCDate(), d.getUTCHours() + 1)
      continue
    }
    if (!s.minute.has(d.getUTCMinutes())) {
      t += 60_000
      continue
    }
    return d
  }
  return undefined
}

export function nextRuns(s: Schedule, after: Date, n: number): Date[] {
  const out: Date[] = []
  let t: Date | undefined = after
  while (out.length < n && (t = nextRun(s, t))) out.push(t)
  return out
}

/** What a schedule means, for t.cron.describe. `custom` when no short sentence fits. */
export type ScheduleDesc =
  | { k: 'everyMinute' }
  | { k: 'everyNMinutes'; n: number }
  | { k: 'hourly'; minute: number }
  | { k: 'everyNHours'; n: number; minute: number }
  | { k: 'daily'; time: string }
  | { k: 'weekdays'; time: string }
  | { k: 'weekly'; days: number[]; time: string }
  | { k: 'monthly'; day: number; time: string }
  | { k: 'yearly'; month: number; day: number; time: string }
  | { k: 'custom' }

const pad = (n: number) => String(n).padStart(2, '0')
const num = (s: string) => (/^\d+$/.test(s) ? Number(s) : undefined)
const stepOf = (s: string) => {
  const m = /^\*\/(\d+)$/.exec(s)
  return m ? Number(m[1]) : undefined
}

export function describeSchedule(expr: string): ScheduleDesc {
  let s: Schedule
  try {
    s = parseSchedule(expr)
  } catch {
    return { k: 'custom' }
  }
  const [mi, ho, dm, mo, dw] = s.fields
  const all = (x: string) => x === '*' || x === '?'
  const minute = num(mi)
  const hour = num(ho)
  const time = minute !== undefined && hour !== undefined ? `${pad(hour)}:${pad(minute)}` : undefined
  if (all(dm) && all(mo) && all(dw)) {
    if (all(mi) && all(ho)) return { k: 'everyMinute' }
    const sm = stepOf(mi)
    if (sm && all(ho)) return { k: 'everyNMinutes', n: sm }
    if (minute !== undefined && all(ho)) return { k: 'hourly', minute }
    const sh = stepOf(ho)
    if (minute !== undefined && sh) return { k: 'everyNHours', n: sh, minute }
    if (time) return { k: 'daily', time }
    return { k: 'custom' }
  }
  if (!time) return { k: 'custom' }
  if (all(dm) && all(mo)) {
    const days = [...s.dow].sort((a, b) => a - b)
    if (days.join() === '1,2,3,4,5') return { k: 'weekdays', time }
    return { k: 'weekly', days, time }
  }
  const d = num(dm)
  if (d !== undefined && all(mo) && all(dw)) return { k: 'monthly', day: d, time }
  const m = num(mo) ?? (MONTHS.indexOf(mo.toLowerCase()) + 1 || undefined)
  if (d !== undefined && m !== undefined && all(dw)) return { k: 'yearly', month: m, day: d, time }
  return { k: 'custom' }
}

export const SCHEDULE_PRESETS = [
  { id: 'every15', expr: '*/15 * * * *' },
  { id: 'hourly', expr: '0 * * * *' },
  { id: 'daily', expr: '0 3 * * *' },
  { id: 'weekly', expr: '0 3 * * 1' },
  { id: 'monthly', expr: '0 3 1 * *' },
] as const
export type SchedulePresetId = (typeof SCHEDULE_PRESETS)[number]['id']

export const runActive = (s: CronRunStatus | undefined) => s === 'queued' || s === 'running' || s === 'recovering'
export const runTone = (s: CronRunStatus): 'ok' | 'danger' | 'warn' | 'progress' | 'neutral' | 'outline' =>
  s === 'succeeded' ? 'ok' : s === 'failed' || s === 'timed_out' ? 'danger' : s === 'running' || s === 'recovering' ? 'progress' : s === 'queued' ? 'neutral' : s === 'cancelled' || s === 'result_unknown' ? 'warn' : 'outline'

/** A run's duration in ms: the API's, else measured from its times (running: until now). */
export function runDuration(r: CronRun, now = Date.now()): number | undefined {
  if (typeof r.duration_ms === 'number' && r.duration_ms >= 0 && !runActive(r.status)) return r.duration_ms
  if (!r.started_at) return undefined
  const start = Date.parse(r.started_at)
  const end = r.finished_at ? Date.parse(r.finished_at) : now
  return Number.isNaN(start) || Number.isNaN(end) ? undefined : Math.max(0, end - start)
}

export const fileJob = (j: Pick<CronJob, 'source'>) => j.source !== 'ui'

/** Timeout presets for the dialog, in seconds (command jobs up to 24 h, HTTP up to 15 min). */
export const TIMEOUT_LIMITS = { command: { max: 86_400, def: 3_600 }, http: { max: 900, def: 30 } } as const

/** "1h", "30m", "90s", "1h30m" or a number of seconds → seconds; undefined when invalid. */
export function parseTimeout(s: string): number | undefined {
  const v = s.trim().toLowerCase()
  if (!v) return undefined
  if (/^\d+$/.test(v)) return Number(v)
  const m = /^(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?$/.exec(v)
  if (!m || (!m[1] && !m[2] && !m[3])) return undefined
  return Number(m[1] ?? 0) * 3600 + Number(m[2] ?? 0) * 60 + Number(m[3] ?? 0)
}

export function fmtTimeout(sec: number): string {
  const h = Math.floor(sec / 3600)
  const m = Math.floor((sec % 3600) / 60)
  const s = sec % 60
  return `${h ? `${h}h` : ''}${m ? `${m}m` : ''}${s || (!h && !m) ? `${s}s` : ''}`
}

export const BERTH_JSON_EXAMPLE = `{
  "crons": [
    { "name": "cleanup", "schedule": "0 3 * * *",
      "command": ["node", "scripts/cleanup.js"], "timeout": "1h" },
    { "name": "digest", "schedule": "*/15 * * * *",
      "path": "/api/cron/digest", "previews": true }
  ],
  "predeploy": ["npm", "run", "migrate"]
}`

export const VERCEL_JSON_EXAMPLE = `{
  "crons": [
    { "path": "/api/cron/digest", "schedule": "*/15 * * * *" }
  ]
}`

export const SIGNATURE_EXAMPLE = `import crypto from 'node:crypto'

// Berth-Signature: t=<unix>,v1=<hex HMAC-SHA256(secret, t + "." + body)>
export function verify(req, body) {
  const sig = req.headers['berth-signature'] ?? ''
  const t = /t=(\\d+)/.exec(sig)?.[1]
  const v1 = /v1=([0-9a-f]+)/.exec(sig)?.[1]
  if (!t || !v1 || Math.abs(Date.now() / 1000 - Number(t)) > 300) return false
  const want = crypto.createHmac('sha256', process.env.BERTH_SIGNING_SECRET)
    .update(t + '.' + body).digest('hex')
  return crypto.timingSafeEqual(Buffer.from(v1), Buffer.from(want))
}`

export const CRON_DOCS_URL = 'https://github.com/evumi/berth/blob/main/docs/PLATFORM-SERVICES.md#2-cron'
