import { afterEach, describe, expect, it, vi } from 'vitest'
import { withLoadTimeout } from './terminal-core'

const core = () => ({ dispose: vi.fn() })

describe('withLoadTimeout', () => {
  afterEach(() => vi.useRealTimers())

  it('resolves with a core that loads in time', async () => {
    const c = core()
    await expect(withLoadTimeout(Promise.resolve(c), 1000)).resolves.toBe(c)
    expect(c.dispose).not.toHaveBeenCalled()
  })

  it('passes a load failure through', async () => {
    await expect(withLoadTimeout(Promise.reject(new Error('404')), 1000)).rejects.toThrow('404')
  })

  it('rejects a hung load and disposes the core if it arrives later', async () => {
    vi.useFakeTimers()
    const c = core()
    let finish!: (v: typeof c) => void
    const p = withLoadTimeout(new Promise<typeof c>((r) => (finish = r)), 10_000)
    const settled = expect(p).rejects.toThrow('did not load within 10000 ms')
    await vi.advanceTimersByTimeAsync(10_000)
    await settled
    finish(c)
    await vi.advanceTimersByTimeAsync(0)
    expect(c.dispose).toHaveBeenCalledOnce()
  })
})
