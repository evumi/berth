import { describe, expect, it, vi } from 'vitest'
import type { LogLine } from './types'
import { FLUSH_MS, SeenLines, batched, capBuffer, logTime, numbered } from './logs'

const line = (at: string, text: string, instance = 'ins_a', stderr = false): LogLine => ({ at, line: text, instance_id: instance, stderr })

describe('SeenLines', () => {
  it('drops the replay of the last second after a reconnect, keeps new lines', () => {
    const s = new SeenLines()
    const shown = [line('2026-10-26T03:04:05.100000001Z', 'a'), line('2026-10-26T03:04:05.900000002Z', 'b')]
    expect(shown.map((l) => s.add(l))).toEqual([true, true])
    expect(s.last).toBe('2026-10-26T03:04:05.900000002Z')
    // The server answers since=…05.9 from 05.000 (whole seconds): a and b come again.
    const replay = [...shown, line('2026-10-26T03:04:06.000000003Z', 'c')]
    expect(replay.map((l) => s.add(l))).toEqual([false, false, true])
    expect(s.last).toBe('2026-10-26T03:04:06.000000003Z')
  })

  it('never drops a line for being older: instances interleave', () => {
    const s = new SeenLines()
    expect(s.add(line('2026-10-26T03:04:06Z', 'late', 'ins_a'))).toBe(true)
    expect(s.add(line('2026-10-26T03:04:05Z', 'early', 'ins_b'))).toBe(true)
    expect(s.last).toBe('2026-10-26T03:04:06Z')
  })

  it('tells the same text from different instances or streams apart', () => {
    const s = new SeenLines()
    const at = '2026-10-26T03:04:05.5Z'
    expect([s.add(line(at, 'x', 'ins_a')), s.add(line(at, 'x', 'ins_b')), s.add(line(at, 'x', 'ins_a', true))]).toEqual([true, true, true])
  })

  it('forgets the oldest keys past its cap', () => {
    const s = new SeenLines(2)
    const a = line('2026-10-26T03:04:01Z', 'a')
    s.add(a)
    s.add(line('2026-10-26T03:04:02Z', 'b'))
    s.add(line('2026-10-26T03:04:03Z', 'c'))
    expect(s.add(a)).toBe(true)
  })
})

describe('capBuffer', () => {
  it('keeps the newest entries and counts the rest', () => {
    const buf = [1, 2, 3, 4, 5]
    expect(capBuffer(buf, 3)).toBe(2)
    expect(buf).toEqual([3, 4, 5])
    expect(capBuffer(buf, 3)).toBe(0)
  })
})

describe('batched', () => {
  it('flushes once per burst, at most every FLUSH_MS', () => {
    vi.useFakeTimers()
    const flush = vi.fn()
    const b = batched(flush)
    b.schedule()
    b.schedule()
    vi.advanceTimersByTime(FLUSH_MS - 1)
    expect(flush).not.toHaveBeenCalled()
    vi.advanceTimersByTime(1)
    expect(flush).toHaveBeenCalledOnce()
    b.schedule()
    b.cancel()
    vi.advanceTimersByTime(FLUSH_MS * 2)
    expect(flush).toHaveBeenCalledOnce()
    vi.useRealTimers()
  })
})

describe('log rows', () => {
  it('numbers lines in arrival order and formats the time as toLocaleTimeString did', () => {
    const [a, b] = [numbered(line('2026-10-26T03:04:05Z', 'x')), numbered(line('2026-10-26T03:04:05Z', 'x'))]
    expect(b.id).toBeGreaterThan(a.id)
    const opts = { hour12: false, hour: '2-digit', minute: '2-digit', second: '2-digit' } as const
    for (const [lang, locale] of [['zh', 'zh-CN'], ['en', 'en-GB'], ['ja', 'ja-JP'], ['es', 'es-ES']] as const) {
      expect(logTime(lang, a.at, '-')).toBe(new Date(a.at).toLocaleTimeString(locale, opts))
    }
    expect(logTime('en', 'nonsense', '-')).toBe('-')
  })
})
