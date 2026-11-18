import type { FreezeWindow, FrozenState } from '@/lib/types'

const WEEK = 7 * 24 * 60

/** Minute of the week (Sunday 00:00 = 0) in `zone` at `at`. */
function minuteOfWeek(at: number, zone: string): number {
  const parts = new Intl.DateTimeFormat('en-US', { timeZone: zone, weekday: 'short', hour: '2-digit', minute: '2-digit', hourCycle: 'h23' }).formatToParts(at)
  const get = (t: string) => parts.find((p) => p.type === t)?.value ?? ''
  const day = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'].indexOf(get('weekday'))
  return day * 1440 + Number(get('hour')) * 60 + Number(get('minute'))
}

const hhmm = (v: string | undefined) => {
  const [h, m] = (v ?? '00:00').split(':').map(Number)
  return (h ?? 0) * 60 + (m ?? 0)
}

/** The first freeze window that is open at `at`, with when it ends (DST shifts are ignored). */
export function isFrozenNow(freezes: FreezeWindow[], at = Date.now()): FrozenState | null {
  for (const f of freezes) {
    if (f.kind === 'once') {
      const a = Date.parse(f.start ?? '')
      const b = Date.parse(f.end ?? '')
      if (a <= at && at < b) return { name: f.name, until: new Date(b).toISOString() }
      continue
    }
    const start = (f.start_day ?? 0) * 1440 + hhmm(f.start_time)
    const end = (f.end_day ?? 0) * 1440 + hhmm(f.end_time)
    const now = minuteOfWeek(at, f.timezone || 'UTC')
    const span = (((end - start) % WEEK) + WEEK) % WEEK || WEEK
    const into = (((now - start) % WEEK) + WEEK) % WEEK
    if (into < span) return { name: f.name, until: new Date(at + (span - into) * 60_000).toISOString() }
  }
  return null
}
