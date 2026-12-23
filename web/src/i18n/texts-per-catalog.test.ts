import { describe, expect, it, vi } from 'vitest'
import { textsPerCatalog } from '../../vite.config'

type ResolveFn = (
  this: { resolve: (source: string, importer?: string, options?: unknown) => Promise<{ id: string; external?: boolean } | null> },
  source: string,
  importer: string | undefined,
  options: Record<string, unknown>,
) => Promise<string | null>

function makeResolver(map: Record<string, { id: string; external?: boolean } | null>) {
  const plugin = textsPerCatalog()
  const hook = typeof plugin.resolveId === 'function' ? plugin.resolveId : plugin.resolveId?.handler
  if (!hook) throw new Error('textsPerCatalog missing resolveId hook')
  const resolve = vi.fn(async (source: string, importer?: string) => map[`${importer ?? ''}::${source}`] ?? null)
  const call = (source: string, importer?: string) => (hook as unknown as ResolveFn).call({ resolve }, source, importer, {})
  return { call, resolve }
}

describe('textsPerCatalog vite plugin', () => {
  it('tags direct catalog imports and propagates ?catalog=<lang> across transitive i18n imports', async () => {
    const { call, resolve } = makeResolver({
      '/repo/web/src/i18n/zh.ts::./extensions': { id: '/repo/web/src/i18n/extensions.ts' },
      '/repo/web/src/i18n/extensions.ts::./waf-rules': { id: '/repo/web/src/i18n/waf-rules.ts' },
      '/repo/web/src/i18n/waf-rules.ts::./nested/rules-copy': { id: '/repo/web/src/i18n/nested/rules-copy.ts' },
    })

    expect(await call('./extensions', '/repo/web/src/i18n/zh.ts')).toBe('/repo/web/src/i18n/extensions.ts?catalog=zh')
    expect(await call('./waf-rules', '/repo/web/src/i18n/extensions.ts?catalog=zh')).toBe('/repo/web/src/i18n/waf-rules.ts?catalog=zh')
    expect(await call('./nested/rules-copy', '/repo/web/src/i18n/waf-rules.ts?catalog=zh')).toBe(
      '/repo/web/src/i18n/nested/rules-copy.ts?catalog=zh',
    )
    // Query string must be stripped before delegating path resolution.
    expect(resolve).toHaveBeenCalledWith('./waf-rules', '/repo/web/src/i18n/extensions.ts', { skipSelf: true })
  })

  it('never duplicates shared i18n runtime, catalog entries, query imports, or non-i18n modules', async () => {
    const { call } = makeResolver({
      '/repo/web/src/i18n/extensions.ts::.': { id: '/repo/web/src/i18n/index.tsx' },
      '/repo/web/src/i18n/extensions.ts::./index': { id: '/repo/web/src/i18n/index.tsx' },
      '/repo/web/src/i18n/extensions.ts::./zh': { id: '/repo/web/src/i18n/zh.ts' },
      '/repo/web/src/i18n/extensions.ts::../lib/utils': { id: '/repo/web/src/lib/utils.ts' },
      '/repo/web/src/i18n/extensions.ts::./waf-rules?raw': { id: '/repo/web/src/i18n/waf-rules.ts?raw' },
    })

    expect(await call('.', '/repo/web/src/i18n/extensions.ts?catalog=en')).toBeNull()
    expect(await call('./index', '/repo/web/src/i18n/extensions.ts?catalog=en')).toBeNull()
    expect(await call('./zh', '/repo/web/src/i18n/extensions.ts?catalog=en')).toBeNull()
    expect(await call('../lib/utils', '/repo/web/src/i18n/extensions.ts?catalog=en')).toBeNull()
    expect(await call('./waf-rules?raw', '/repo/web/src/i18n/extensions.ts?catalog=en')).toBeNull()
    expect(await call('./waf-rules', '/repo/web/src/components/foo.tsx')).toBeNull()
  })
})
