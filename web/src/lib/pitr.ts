import { ymd } from './calendar'
import type { PitrRange, PitrRestoreStatus } from './types'

const MIN = 60_000
const pad = (n: number) => String(n).padStart(2, '0')

/** Valid ranges as epoch ms, oldest first; entries with unparsable or inverted times are dropped. */
export function parseRanges(ranges: PitrRange[]): { from: number; to: number }[] {
  return ranges
    .map((r) => ({ from: Date.parse(r.from), to: Date.parse(r.to) }))
    .filter((r) => Number.isFinite(r.from) && Number.isFinite(r.to) && r.to >= r.from)
    .sort((a, b) => a.from - b.from)
}

/** Whether an instant lies inside any recoverable range (inclusive). */
export function inRanges(ms: number, ranges: PitrRange[]): boolean {
  return parseRanges(ranges).some((r) => ms >= r.from && ms <= r.to)
}

/** The first and last local day ("YYYY-MM-DD") that has any recoverable time. */
export function rangeDays(ranges: PitrRange[]): { min: string; max: string } | undefined {
  const r = parseRanges(ranges)
  if (r.length === 0) return undefined
  const day = (ms: number) => {
    const d = new Date(ms)
    return ymd(d.getFullYear(), d.getMonth(), d.getDate())
  }
  return { min: day(r[0]!.from), max: day(r[r.length - 1]!.to) }
}

/** A local date and time ("YYYY-MM-DD", "HH:MM") as epoch ms in the browser's zone; NaN when incomplete. */
export function localMs(date: string, time: string): number {
  if (!/^\d{4}-\d{2}-\d{2}$/.test(date) || !/^\d{2}:\d{2}/.test(time)) return NaN
  return new Date(`${date}T${time.slice(0, 5)}:00`).getTime()
}

/** The local "YYYY-MM-DD" and "HH:MM" of an instant. */
export function splitMs(ms: number): [string, string] {
  const d = new Date(ms)
  return [ymd(d.getFullYear(), d.getMonth(), d.getDate()), `${pad(d.getHours())}:${pad(d.getMinutes())}`]
}

/** The latest recoverable minute: the end of the last range, rounded down so it stays inside it. */
export function latestTarget(ranges: PitrRange[]): number | undefined {
  const r = parseRanges(ranges)
  const last = r[r.length - 1]
  if (!last) return undefined
  const floored = Math.floor(last.to / MIN) * MIN
  return floored >= last.from ? floored : last.to
}

/** The recoverable window of one local day as "HH:MM" bounds (first range start to last range end that day). */
export function dayBounds(ranges: PitrRange[], date: string): { min: string; max: string } | undefined {
  const start = localMs(date, '00:00')
  if (!Number.isFinite(start)) return undefined
  const end = start + 24 * 60 * MIN - 1
  const hit = parseRanges(ranges).filter((r) => r.to >= start && r.from <= end)
  if (hit.length === 0) return undefined
  const lo = Math.max(hit[0]!.from, start)
  const hi = Math.min(hit[hit.length - 1]!.to, end)
  // Round inward so both bounds are minutes that are really recoverable.
  return { min: splitMs(Math.ceil(lo / MIN) * MIN)[1], max: splitMs(Math.floor(hi / MIN) * MIN)[1] }
}

const STEPS: PitrRestoreStatus[] = ['preparing', 'deploying', 'replaying', 'finalizing', 'succeeded']

/** Position of a restore status in the progress line; a failed restore has no position. */
export function restoreStep(status: PitrRestoreStatus): number {
  return STEPS.indexOf(status)
}
export const RESTORE_STEPS = STEPS

/** Window sizes offered when enabling; the API accepts 1-30. */
export const PITR_WINDOWS = [1, 3, 7, 14, 30]
