import { describe, expect, it } from 'vitest'
import { docsText } from './docs'

describe('docs text', () => {
  it('has the same keys in zh and en, with no empty strings', () => {
    expect(Object.keys(docsText.en).sort()).toEqual(Object.keys(docsText.zh).sort())
    for (const lang of ['zh', 'en'] as const)
      for (const [k, v] of Object.entries(docsText[lang])) {
        if (typeof v === 'string') expect(v.trim(), `${lang}.${k}`).not.toBe('')
        else expect(v(2).trim(), `${lang}.${k}`).not.toBe('')
      }
  })
  it('keeps the same placeholders in both prompts', () => {
    for (const lang of ['zh', 'en'] as const) {
      expect(docsText[lang].prompt).toContain('{url}')
      expect(docsText[lang].prompt).toContain('{panel}')
    }
  })
  it('labels the machine-readable entry llms.txt and avoids the banned wording', () => {
    for (const lang of ['zh', 'en'] as const) {
      expect(docsText[lang].llms).toBe('llms.txt')
      const all = JSON.stringify(Object.values(docsText[lang]).map((v) => (typeof v === 'string' ? v : v(2)))).toLowerCase()
      for (const banned of ['for ai', 'ai-friendly', '给 ai', '给ai', 'ai 友好']) expect(all).not.toContain(banned)
    }
  })
})
