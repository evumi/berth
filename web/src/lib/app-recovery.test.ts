import { afterEach, describe, expect, it, vi } from 'vitest'
import { isAssetLoadError, reloadAppOnce } from './app-recovery'

afterEach(() => vi.unstubAllGlobals())

describe('asset load recovery', () => {
  it.each([
    'Failed to fetch dynamically imported module: https://panel.test/assets/settings-old.js',
    'error loading dynamically imported module: https://panel.test/assets/settings-old.js',
    'Importing a module script failed.',
    'Unable to preload CSS for /assets/settings-old.css',
  ])('recognizes module transport failures: %s', (message) => {
    expect(isAssetLoadError(new TypeError(message))).toBe(true)
  })

  it.each([new TypeError('Failed to fetch'), new Error('HTTP 500'), new Error('Cannot read properties of undefined'), null])(
    'does not treat API or application errors as an old bundle: %s', (error) => {
      expect(isAssetLoadError(error)).toBe(false)
    },
  )

  function browser() {
    const reload = vi.fn()
    const storage = new Map<string, string>()
    const script = { src: 'https://panel.test/assets/index-first.js' }
    vi.stubGlobal('window', { location: { reload } })
    vi.stubGlobal('document', { querySelector: () => script })
    vi.stubGlobal('sessionStorage', {
      getItem: (key: string) => storage.get(key) ?? null,
      setItem: (key: string, value: string) => storage.set(key, value),
    })
    return { reload, script }
  }

  it('shares a durable reload limit across callbacks and document lifetimes', async () => {
    const { reload, script } = browser()
    expect(reloadAppOnce()).toBe(true)
    expect(reloadAppOnce()).toBe(false)
    // A full document load resets module state but retains the tab storage.
    vi.resetModules()
    const nextDocument = await import('./app-recovery')
    expect(nextDocument.reloadAppOnce()).toBe(false)
    expect(reload).toHaveBeenCalledTimes(1)
    script.src = 'https://panel.test/assets/index-second.js'
    expect(nextDocument.reloadAppOnce()).toBe(true)
    expect(reload).toHaveBeenCalledTimes(2)
  })

  it('does not auto reload when storage is unavailable', () => {
    const { reload } = browser()
    vi.stubGlobal('sessionStorage', {
      getItem: () => null,
      setItem: () => { throw new Error('storage blocked') },
    })
    expect(reloadAppOnce()).toBe(false)
    expect(reload).not.toHaveBeenCalled()
  })

  it('a previous resource recovery does not suppress a later upgrade', () => {
    const { reload } = browser()
    expect(reloadAppOnce()).toBe(true)
    expect(reloadAppOnce('v0.0.10')).toBe(true)
    expect(reloadAppOnce('v0.0.10')).toBe(false)
    expect(reloadAppOnce()).toBe(false)
    expect(reloadAppOnce('v0.0.11')).toBe(true)
    expect(reload).toHaveBeenCalledTimes(3)
  })

  it('does not auto reload without a known app entry or on the server', () => {
    const { reload } = browser()
    vi.stubGlobal('document', { querySelector: () => null })
    expect(reloadAppOnce()).toBe(false)
    vi.stubGlobal('window', undefined)
    expect(reloadAppOnce()).toBe(false)
    expect(reload).not.toHaveBeenCalled()
  })

  it('leaves intent preloads alone and only suppresses errors when recovery starts', async () => {
    browser()
    const target = new EventTarget()
    vi.stubGlobal('window', Object.assign(target, { location: { reload: vi.fn() } }))
    vi.resetModules()
    const { installAssetRecovery } = await import('./app-recovery')
    let navigating = false
    installAssetRecovery(() => navigating)
    const fail = (message: string) => {
      const event = Object.assign(new Event('vite:preloadError', { cancelable: true }), { payload: new TypeError(message) })
      target.dispatchEvent(event)
      return event.defaultPrevented
    }
    const missing = 'Failed to fetch dynamically imported module: /assets/old.js'
    expect(fail(missing)).toBe(false)
    expect(window.location.reload).not.toHaveBeenCalled()
    navigating = true
    expect(fail('Failed to fetch')).toBe(false)
    expect(fail(missing)).toBe(true)
    expect(fail(missing)).toBe(false)
    expect(window.location.reload).toHaveBeenCalledTimes(1)
  })
})
