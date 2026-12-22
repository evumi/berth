import { describe, expect, it } from 'vitest'
import { langBootScript } from './lang-boot'

const CHUNKS = {
  zh: '/assets/zh-11111111.js',
  en: '/assets/en-22222222.js',
  ja: '/assets/ja-33333333.js',
  es: '/assets/es-44444444.js',
}

function runBootScript(script: string, stored: string | null | (() => never)) {
  const appended: Array<{ rel: string; href: string }> = []
  const localStorage = {
    getItem: () => {
      if (typeof stored === 'function') return stored()
      return stored
    },
  }
  const document = {
    createElement: (tag: string) => {
      expect(tag).toBe('link')
      return { rel: '', href: '' }
    },
    head: {
      appendChild: (node: { rel: string; href: string }) => {
        appended.push(node)
      },
    },
  }
  new Function('localStorage', 'document', script)(localStorage, document)
  return appended
}

const builtScript = langBootScript.replace('"__BERTH_LANG_CHUNKS__"', () => JSON.stringify(CHUNKS))

describe('langBootScript', () => {
  it('does nothing when the build placeholder has not been replaced (vite dev)', () => {
    expect(runBootScript(langBootScript, 'en')).toEqual([])
  })

  it.each(['zh', 'en', 'ja', 'es'] as const)('preloads the matching catalog chunk for %s', (lang) => {
    expect(runBootScript(builtScript, lang)).toEqual([{ rel: 'modulepreload', href: CHUNKS[lang] }])
  })

  it('falls back to zh when storage is empty, unknown, or throws', () => {
    expect(runBootScript(builtScript, null)).toEqual([{ rel: 'modulepreload', href: CHUNKS.zh }])
    expect(runBootScript(builtScript, 'fr')).toEqual([{ rel: 'modulepreload', href: CHUNKS.zh }])
    expect(
      runBootScript(builtScript, () => {
        throw new Error('storage blocked')
      }),
    ).toEqual([{ rel: 'modulepreload', href: CHUNKS.zh }])
  })

  it.each(['constructor', '__proto__', 'toString', 'valueOf', 'hasOwnProperty'])(
    'does not match prototype property %s and falls back to zh',
    (prop) => {
      expect(runBootScript(builtScript, prop)).toEqual([{ rel: 'modulepreload', href: CHUNKS.zh }])
    },
  )
})
