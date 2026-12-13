import { ApiError } from './api'
import type { BackupFrequency, BackupSchedule } from './types'
import { localeFor, type Lang } from '@/i18n'
import type { Messages } from '@/i18n/zh'

export const FREQUENCIES: BackupFrequency[] = ['hourly', 'daily', 'weekly', 'monthly', 'cron']
export const HOUR_STEPS = [1, 2, 3, 4, 6, 8, 12]
/** Monday first; values are the API's 0 (Sunday) - 6. */
export const WEEK = [1, 2, 3, 4, 5, 6, 0]
export const LAST_DAY = -1

export type BackupStorageState = 'configured' | 'missing' | 'checking' | 'denied' | 'error'

export function backupStorageState(
  canRead: boolean,
  query: { status: 'pending' | 'success' | 'error'; data: unknown; error: unknown },
): BackupStorageState {
  // A failed refetch may still carry a previously configured (or missing) target.
  if (!canRead) return 'denied'
  if (query.status === 'pending') return 'checking'
  if (query.status === 'error') {
    return query.error instanceof ApiError && [401, 403].includes(query.error.status) ? 'denied' : 'error'
  }
  if (query.data === null) return 'missing'
  return query.data ? 'configured' : 'error'
}

/** Keep 03:00 as the suggested time only after an explicit opt-in. */
export function defaultSchedule(enabled = false): BackupSchedule {
  return { enabled, frequency: 'daily', hour: 3, minute: 0, timezone: '', retention: {} }
}

/** Switching frequency keeps the time and fills the new fields with sensible starting values. */
export function withFrequency(s: BackupSchedule, frequency: BackupFrequency): BackupSchedule {
  const next: BackupSchedule = { ...s, frequency }
  if (frequency === 'hourly' && !HOUR_STEPS.includes(next.every_hours ?? 0)) next.every_hours = 1
  if (frequency === 'weekly' && !next.weekdays?.length) next.weekdays = [1]
  if (frequency === 'monthly' && !next.month_day) next.month_day = 1
  if (frequency === 'cron' && !next.cron?.trim()) next.cron = `${s.minute} ${s.hour} * * *`
  return next
}

/** Only the frequency's fields, as the server keeps them (a stable value for dirty checks). */
export function clean(s: BackupSchedule): BackupSchedule {
  const out: BackupSchedule = { enabled: s.enabled, frequency: s.frequency, hour: 0, minute: 0, timezone: s.timezone, retention: {} }
  if (s.retention.keep_last) out.retention = { keep_last: s.retention.keep_last }
  else if (s.retention.keep_for) out.retention = { keep_for: s.retention.keep_for, unit: s.retention.unit ?? 'days' }
  switch (s.frequency) {
    case 'hourly':
      return { ...out, every_hours: s.every_hours, minute: s.minute }
    case 'daily':
      return { ...out, hour: s.hour, minute: s.minute }
    case 'weekly':
      return { ...out, hour: s.hour, minute: s.minute, weekdays: [...(s.weekdays ?? [])].sort((a, b) => a - b) }
    case 'monthly':
      return { ...out, hour: s.hour, minute: s.minute, month_day: s.month_day }
    case 'cron':
      return { ...out, cron: (s.cron ?? '').trim().split(/\s+/).join(' ') }
  }
}

export function sameSchedule(a: BackupSchedule, b: BackupSchedule): boolean {
  return JSON.stringify(clean(a)) === JSON.stringify(clean(b))
}

export const pad2 = (n: number) => String(n).padStart(2, '0')
export const hhmm = (h: number, m: number) => `${pad2(h)}:${pad2(m)}`

/** "HH:MM" from an <input type="time">; null when incomplete. */
export function parseTime(v: string): { hour: number; minute: number } | null {
  const m = /^(\d{1,2}):(\d{2})/.exec(v)
  if (!m) return null
  const hour = Number(m[1])
  const minute = Number(m[2])
  return hour <= 23 && minute <= 59 ? { hour, minute } : null
}

const tzOffsetCache = new Map<string, string>()

/** "UTC+8", "UTC+5:30", "UTC-3", "UTC" for a zone at `at` (offsets move with DST). */
export function tzOffsetLabel(tz: string, at?: Date): string {
  const key = at ? '' : `${tz || 'UTC'}@${Math.floor(Date.now() / 3_600_000)}`
  if (key) {
    const hit = tzOffsetCache.get(key)
    if (hit !== undefined) return hit
  }
  try {
    const part = new Intl.DateTimeFormat('en-US', { timeZone: tz || 'UTC', timeZoneName: 'shortOffset' })
      .formatToParts(at ?? new Date())
      .find((p) => p.type === 'timeZoneName')?.value
    if (!part) return tz
    const label = part.replace(/^(GMT|UTC)/, 'UTC')
    const out = /^UTC([+-]0(:00)?)?$/.test(label) ? 'UTC' : label
    if (key) tzOffsetCache.set(key, out)
    return out
  } catch {
    return tz
  }
}

/** "Asia/Shanghai (UTC+8)"; plain "UTC" when the offset adds nothing. */
export function tzWithOffset(tz: string, at?: Date): string {
  const off = tzOffsetLabel(tz, at)
  return off === tz ? tz : `${tz} (${off})`
}

/** Every IANA zone the browser knows, with the ones in use kept even when it knows fewer. */
export function timezoneList(...keep: string[]): string[] {
  let all: string[] = []
  try {
    all = (Intl as unknown as { supportedValuesOf?: (k: string) => string[] }).supportedValuesOf?.('timeZone') ?? []
  } catch {
    all = []
  }
  const set = new Set(['UTC', ...all, ...keep.filter(Boolean)])
  return [...set].sort((a, b) => (a === 'UTC' ? -1 : b === 'UTC' ? 1 : a.localeCompare(b)))
}

export function weekdayName(lang: Lang, d: number, style: 'long' | 'short' = 'long'): string {
  // 2023-01-01 was a Sunday.
  return new Date(Date.UTC(2023, 0, 1 + d)).toLocaleDateString(localeFor(lang), { weekday: style, timeZone: 'UTC' })
}

/** "Every Monday at 03:00 (UTC+8)". tz is the zone the schedule runs in (resolved, not ""). */
export function describeSchedule(t: Messages, lang: Lang, s: BackupSchedule, tz: string, at?: Date): string {
  return describeScheduleWithZone(t, lang, s, tzOffsetLabel(tz, at))
}

/** Recurring plans can show their IANA zone instead of an offset that changes with DST. */
export function describeScheduleWithZone(t: Messages, lang: Lang, s: BackupSchedule, zoneLabel: string): string {
  const S = t.backups.sched.summary
  const time = hhmm(s.hour, s.minute)
  let text: string
  switch (s.frequency) {
    case 'hourly':
      text = S.hourly(s.every_hours ?? 1, pad2(s.minute))
      break
    case 'daily':
      text = S.daily(time)
      break
    case 'weekly': {
      const days = WEEK.filter((d) => s.weekdays?.includes(d))
      text = days.length === 7 ? S.daily(time) : S.weekly(days.map((d) => weekdayName(lang, d, lang === 'zh' || lang === 'ja' ? 'short' : 'long')).join(S.weekdaysJoin), time)
      break
    }
    case 'monthly':
      text = s.month_day === LAST_DAY ? S.lastDay(time) : S.monthly(s.month_day ?? 1, time)
      break
    case 'cron':
      text = S.cron((s.cron ?? '').trim())
      break
  }
  return S.withTz(text, zoneLabel)
}

/** "03:00 Mon 16 Nov" in the schedule's zone, for the next-runs list. */
export function fmtRun(lang: Lang, iso: string, tz?: string): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return iso
  return d.toLocaleString(lang === 'en' ? 'en-GB' : localeFor(lang), {
    weekday: 'short', month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit', hour12: false,
    ...(tz ? { timeZone: tz } : {}),
  })
}
