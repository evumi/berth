import { afterEach, describe, expect, it, vi } from 'vitest'
import { ApiError } from '@/lib/api'
import { prefillPolicy, startPrefill, type PrefillState, type Reveal } from './variable-prefill'

const web = { id: 'svc_web', source: { type: 'git' } }
const db = { id: 'svc_db', source: { type: 'database' } }

function run(policy: Parameters<typeof startPrefill>[0]['policy'], reveal: Reveal) {
  const states: PrefillState[] = []
  const p = startPrefill({ policy, variableId: 'var_1', reveal, onChange: (s) => states.push(s) })
  return { states, ...p }
}
const flush = () => new Promise((r) => setTimeout(r, 0))

afterEach(() => vi.unstubAllGlobals())

describe('prefillPolicy', () => {
  it.each([
    ['member, own service variable', true, web, { service_id: 'svc_web' }, 'reveal'],
    ['member, shared variable', true, web, { service_id: '' }, 'reveal'],
    ['viewer never reveals', false, web, { service_id: 'svc_web' }, 'viewer'],
    ['database credentials keep their own reveal', true, db, { service_id: 'svc_db' }, 'database'],
    ['shared variable on a database page', true, db, { service_id: undefined }, 'reveal'],
  ] as const)('%s', (_n, canWrite, service, variable, want) => {
    expect(prefillPolicy({ canWrite, service, variable })).toBe(want)
  })
})

describe('startPrefill', () => {
  it('reveals that one variable exactly once and prefills it', async () => {
    const reveal = vi.fn<Reveal>(async () => ({ id: 'var_1', value: '-----BEGIN KEY-----\nabc\n-----END KEY-----' }))
    const r = run('reveal', reveal)
    expect(r.states).toEqual([{ status: 'loading' }])
    await flush()
    expect(reveal).toHaveBeenCalledTimes(1)
    expect(r.states.at(-1)).toEqual({ status: 'ready', value: '-----BEGIN KEY-----\nabc\n-----END KEY-----' })
  })

  it('falls back to an empty editor when rate limited', async () => {
    const r = run('reveal', async () => {
      throw new ApiError(429, 'rate_limited', 'too many reveals', undefined, 42)
    })
    await flush()
    expect(r.states.at(-1)).toEqual({ status: 'failed', reason: 'rate_limited', retryAfter: 42 })
  })

  it('falls back to an empty editor on any other failure, without the value', async () => {
    const r = run('reveal', async () => {
      throw new ApiError(404, 'not_found', 'variable not found')
    })
    await flush()
    expect(r.states.at(-1)).toEqual({ status: 'failed', reason: 'error' })
  })

  it('refuses an answer for a different variable', async () => {
    const r = run('reveal', async () => ({ id: 'var_other', value: 'leak' }))
    await flush()
    expect(r.states.at(-1)).toEqual({ status: 'failed', reason: 'error' })
    expect(JSON.stringify(r.states)).not.toContain('leak')
  })

  it.each(['viewer', 'database'] as const)('does not reveal for %s', async (policy) => {
    const reveal = vi.fn<Reveal>()
    const r = run(policy, reveal)
    await flush()
    expect(reveal).not.toHaveBeenCalled()
    expect(r.states).toEqual([{ status: 'skipped', reason: policy }])
  })

  it('closing aborts the request and drops a late value', async () => {
    let signal!: AbortSignal
    let resolve!: (v: { id: string; value: string }) => void
    const r = run('reveal', (s) => {
      signal = s
      return new Promise((res) => (resolve = res))
    })
    r.dispose()
    expect(signal.aborted).toBe(true)
    resolve({ id: 'var_1', value: 'late-secret' })
    await flush()
    expect(r.states).toEqual([{ status: 'loading' }])
  })

  it('caches nothing: every opening is its own reveal, and no browser storage is touched', async () => {
    const storage = { getItem: vi.fn(), setItem: vi.fn(), removeItem: vi.fn(), clear: vi.fn(), key: vi.fn(), length: 0 }
    vi.stubGlobal('localStorage', storage)
    vi.stubGlobal('sessionStorage', storage)
    const reveal = vi.fn<Reveal>(async () => ({ id: 'var_1', value: 'v' }))
    run('reveal', reveal).dispose()
    run('reveal', reveal)
    await flush()
    expect(reveal).toHaveBeenCalledTimes(2)
    expect(storage.setItem).not.toHaveBeenCalled()
    expect(storage.getItem).not.toHaveBeenCalled()
  })
})
