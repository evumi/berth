// Calendar arithmetic for the date picker, on plain local dates written "YYYY-MM-DD".

const pad = (n: number) => String(n).padStart(2, '0')

/** "YYYY-MM-DD" of a year, month (0-11) and day; out-of-range parts roll over like Date. */
export function ymd(year: number, month: number, day: number): string {
  const d = new Date(year, month, day)
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`
}

/** Year, month (0-11) and day of "YYYY-MM-DD"; undefined when it is not a real date. */
export function parseYMD(v: string | undefined): { year: number; month: number; day: number } | undefined {
  const m = /^(\d{4})-(\d{2})-(\d{2})$/.exec(v ?? '')
  if (!m) return undefined
  const year = Number(m[1])
  const month = Number(m[2]) - 1
  const day = Number(m[3])
  return ymd(year, month, day) === v ? { year, month, day } : undefined
}

export function addDays(v: string, n: number): string {
  const p = parseYMD(v)
  return p ? ymd(p.year, p.month, p.day + n) : v
}

/** The same day n months away, clamped to the last day of a shorter month. */
export function addMonths(v: string, n: number): string {
  const p = parseYMD(v)
  if (!p) return v
  const last = new Date(p.year, p.month + n + 1, 0).getDate()
  return ymd(p.year, p.month + n, Math.min(p.day, last))
}

export function today(now = new Date()): string {
  return ymd(now.getFullYear(), now.getMonth(), now.getDate())
}

/**
 * The six weeks shown for a month, each a row of seven dates starting on weekStart
 * (0 = Sunday, 1 = Monday). Days of the neighbouring months fill the first and last rows.
 */
export function monthGrid(year: number, month: number, weekStart = 1): string[][] {
  const first = new Date(year, month, 1).getDay()
  const lead = (first - weekStart + 7) % 7
  return Array.from({ length: 6 }, (_, week) => Array.from({ length: 7 }, (_, day) => ymd(year, month, 1 - lead + week * 7 + day)))
}

/** Times of day every `step` minutes as "HH:MM", plus `keep` when it is off that grid. */
export function timeOptions(step = 15, keep?: string): string[] {
  const out: string[] = []
  for (let m = 0; m < 1440; m += Math.max(1, step)) out.push(`${pad(Math.floor(m / 60))}:${pad(m % 60)}`)
  if (keep && /^([01]\d|2[0-3]):[0-5]\d$/.test(keep) && !out.includes(keep)) {
    out.push(keep)
    out.sort()
  }
  return out
}
