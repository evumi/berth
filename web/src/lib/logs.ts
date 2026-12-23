import { localeFor, type Lang } from '@/i18n'
import type { LogLine } from './types'

const key = (l: LogLine) => `${l.at}\u0000${l.instance_id}\u0000${l.stderr ? 1 : 0}\u0000${l.line}`

/**
 * Remembers the lines already shown so a reconnect can resume with `since=<last line time>`
 * without showing anything twice. The node agent's `since` has whole-second precision, so the
 * server replays the rest of that second; those lines are dropped here by exact identity
 * (timestamp with nanoseconds, instance, stream, text). Lines are never dropped for being
 * older than the newest one: several instances interleave, so order is not guaranteed.
 */
export class SeenLines {
  private keys = new Set<string>()
  private lastMs = -Infinity
  /** The newest `at` seen, exactly as the server sent it. */
  last: string | undefined

  constructor(private readonly cap = 4000) {}

  /** Records the line; false when it was already seen. */
  add(l: LogLine): boolean {
    const k = key(l)
    if (this.keys.has(k)) return false
    this.keys.add(k)
    if (this.keys.size > this.cap) this.keys.delete(this.keys.values().next().value as string)
    const ms = Date.parse(l.at)
    if (!Number.isNaN(ms) && ms >= this.lastMs) {
      this.lastMs = ms
      this.last = l.at
    }
    return true
  }

  clear() {
    this.keys.clear()
    this.lastMs = -Infinity
    this.last = undefined
  }
}

/** Keeps the newest `max` entries of `buf` in place; returns how many were dropped. */
export function capBuffer<T>(buf: T[], max: number): number {
  const over = buf.length - max
  if (over <= 0) return 0
  buf.splice(0, over)
  return over
}

/** A line with the id it got on arrival: the render key, so trimming the buffer moves no row. */
export type ShownLine = LogLine & { id: number }

let lastId = 0
export const numbered = (l: LogLine): ShownLine => ({ ...l, id: ++lastId })

/** About eight renders a second, however fast a service talks. */
export const FLUSH_MS = 125

/** Runs `flush` once, FLUSH_MS after the first `schedule` of a burst. */
export function batched(flush: () => void) {
  let timer: ReturnType<typeof setTimeout> | undefined
  return {
    schedule() {
      timer ??= setTimeout(() => {
        timer = undefined
        flush()
      }, FLUSH_MS)
    },
    cancel() {
      clearTimeout(timer)
      timer = undefined
    },
  }
}

const clocks = new Map<Lang, Intl.DateTimeFormat>()

/** HH:MM:SS of a log line; `invalid` for a timestamp that does not parse. */
export function logTime(lang: Lang, iso: string, invalid: string): string {
  const ms = Date.parse(iso)
  if (!Number.isFinite(ms)) return invalid
  let f = clocks.get(lang)
  if (!f) {
    f = new Intl.DateTimeFormat(lang === 'en' ? 'en-GB' : localeFor(lang), { hour12: false, hour: '2-digit', minute: '2-digit', second: '2-digit' })
    clocks.set(lang, f)
  }
  return f.format(ms)
}
