// Lazy chunk: the Highlights WebAssembly engine plus thin wrappers that turn its tokens into the
// editor's line tokens. Loaded through `loadEngine()` only by pages that show code.
import { LiveTokenizer, codeToTokens, initEngine, type ThemedToken } from './pierre'
import { berthTheme } from './theme'
import type { EngineLang, Tok } from './types'

/** Resolves once the WebAssembly module is compiled and initialised. */
export const ready = initEngine

// Lines this long render unstyled: keeps a pasted minified blob from producing 100k spans.
const MAX_LINE = 4000

const conv = (t: ThemedToken): Tok => ({
  text: t.content,
  color: t.color,
  italic: !!((t.fontStyle ?? 0) & 1) || undefined,
  bold: !!((t.fontStyle ?? 0) & 2) || undefined,
})

function position(text: string, offset: number) {
  let line = 0
  let start = 0
  for (let i = text.indexOf('\n'); i >= 0 && i < offset; i = text.indexOf('\n', i + 1)) {
    line++
    start = i + 1
  }
  return { line, character: offset - start }
}

/**
 * An editable document that re-tokenizes only what an edit touched: each new text becomes one
 * replacement (the span between the common prefix and suffix) for Highlights' LiveTokenizer.
 */
export class Live {
  #tk: LiveTokenizer
  #text: string

  constructor(lang: EngineLang, text: string) {
    this.#tk = new LiveTokenizer({ lang, theme: berthTheme, code: text, tokenizeMaxLineLength: MAX_LINE })
    this.#text = text
  }

  sync(text: string) {
    const old = this.#text
    if (text === old) return
    const max = Math.min(old.length, text.length)
    let p = 0
    while (p < max && old.charCodeAt(p) === text.charCodeAt(p)) p++
    let s = 0
    while (s < max - p && old.charCodeAt(old.length - 1 - s) === text.charCodeAt(text.length - 1 - s)) s++
    try {
      this.#tk.applyEdits([{ range: { start: position(old, p), end: position(old, old.length - s) }, newText: text.slice(p, text.length - s) }])
    } catch {
      this.#tk.reset(text)
    }
    this.#text = text
  }

  line(i: number): Tok[] {
    if (i >= this.#tk.lineCount) return []
    return this.#tk.getLineTokens(i).tokens.map(conv)
  }

  dispose() {
    this.#tk.dispose()
  }
}

/** Whole-text tokens, one array per line (read-only views and diffs). */
export function tokenize(lang: EngineLang, text: string): Tok[][] {
  return codeToTokens(text, { lang, theme: berthTheme, tokenizeMaxLineLength: MAX_LINE }).tokens.map((l) => l.map(conv))
}
