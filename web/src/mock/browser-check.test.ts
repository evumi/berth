import { describe, expect, it } from 'vitest'
import type { BrowserCheckRecords } from '@/lib/browser-check'
import type { WAFSettings } from '@/lib/waf'
import { browserCheckRecords, mergeAttackMode } from './browser-check'

const fail = (status: number) => new Response(null, { status })
const settings = (adaptive?: 'observe' | 'on', detection: 'off' | 'observe' = 'observe') => ({
  production: { attack_mode: { enabled: false, adaptive, difficulty: 20 }, detection: { mode: detection } },
  previews: {},
}) as unknown as WAFSettings

describe('browser check mock', () => {
  it.each([['24h', 24], ['7d', 7], ['30d', 30]] as const)('%s has %d buckets that add up to the total', async (range, n) => {
    const res = browserCheckRecords(settings('observe'), new URL(`http://x/?range=${range}`), 'seeded', fail)
    const body = (await res.json()) as BrowserCheckRecords
    expect(body.items).toHaveLength(n)
    expect(body.items.reduce((sum, i) => sum + (i.counts.pages ?? 0), 0)).toBe(body.total.pages)
    expect(body.total.would_light).toBeGreaterThan(0)
    expect(body.total.light).toBe(0)
  })

  it.each([
    ['keeps absent fields', settings('observe'), { adaptive: 'on' }, 200, { adaptive: 'on', difficulty: 20 }],
    ['clears with off', settings('observe'), { adaptive: 'off' }, 200, { difficulty: 20 }],
    ['refuses on without detection', settings(undefined, 'off'), { adaptive: 'on' }, 422, {}],
    ['keeps an on that detection was turned off under', settings('on', 'off'), { adaptive: 'on' }, 200, { adaptive: 'on' }],
  ])('%s', (_name, old, patch, status, want) => {
    const next = structuredClone(old)
    const res = mergeAttackMode(old, { production: { attack_mode: patch } } as unknown as Partial<WAFSettings>, next, fail)
    expect(res?.status ?? 200).toBe(status)
    if (status === 200) expect(next.production.attack_mode).toMatchObject(want)
    if (patch.adaptive === 'off') expect(next.production.attack_mode).not.toHaveProperty('adaptive')
  })
})
