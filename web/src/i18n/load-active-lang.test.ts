import { afterEach, describe, expect, it, vi } from 'vitest'

afterEach(() => {
  vi.doUnmock('./zh')
  vi.doUnmock('./en')
  vi.doUnmock('./ja')
  vi.doUnmock('./es')
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  vi.resetModules()
})

function stubBrowser(storedLang?: string) {
  const storage = new Map<string, string>()
  if (storedLang !== undefined) storage.set('berth_lang', storedLang)
  const docEl = { lang: '' }
  vi.stubGlobal('window', { location: { reload: vi.fn() } })
  vi.stubGlobal('document', {
    documentElement: docEl,
    querySelector: () => null,
  })
  vi.stubGlobal('localStorage', {
    getItem: (k: string) => storage.get(k) ?? null,
    setItem: (k: string, v: string) => storage.set(k, v),
  })
  return { storage, docEl }
}

describe('loadActiveLang fallback recovery', () => {
  it('falls back to English and logs a warning when the active non-English catalog rejects', async () => {
    const { storage, docEl } = stubBrowser('ja')
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {})
    vi.resetModules()
    vi.doMock('./ja', () => {
      throw new TypeError('Failed to fetch dynamically imported module: /assets/ja-oldhash.js')
    })

    const i18n = await import('./index')
    await expect(i18n.loadActiveLang()).resolves.toBeUndefined()

    expect(warn).toHaveBeenCalled()
    expect(docEl.lang).toBe('en')
    expect(i18n.getLangBootError()).toBeNull()
    expect(i18n.getT().common.save).toBe('Save')
    // Preserve the user's saved language choice so a later reload retries it.
    expect(storage.get('berth_lang')).toBe('ja')
  })

  it('falls back to built-in English copy without throwing when all catalog imports reject', async () => {
    const { docEl } = stubBrowser('ja')
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {})
    vi.resetModules()
    const fail = (lang: string) => () => {
      throw new TypeError(`Failed to fetch dynamically imported module: /assets/${lang}-oldhash.js`)
    }
    vi.doMock('./zh', fail('zh'))
    vi.doMock('./en', fail('en'))
    vi.doMock('./ja', fail('ja'))
    vi.doMock('./es', fail('es'))

    const i18n = await import('./index')
    await expect(i18n.loadActiveLang()).resolves.toBeUndefined()

    expect(warn).toHaveBeenCalled()
    expect(docEl.lang).toBe('en')
    expect(i18n.getLangBootError()).toBeInstanceOf(Error)
    // Root shell and error recovery copy remain available in English instead of crashing.
    const t = i18n.getT()
    expect(t.common.loading).toBe('Loading…')
    expect(t.common.assetLoadFailed).toContain('Reload')
    expect(t.notFound.errorTitle).toBe('Something went wrong')
    expect(t.notFound.reload).toBe('Reload')

    // Once imports recover, retrying loadActiveLang clears the boot error and restores full copy.
    vi.doUnmock('./en')
    await expect(i18n.loadActiveLang()).resolves.toBeUndefined()
    expect(i18n.getLangBootError()).toBeNull()
    expect(i18n.getT().common.save).toBe('Save')
  })
})
