import { RE } from './form'

// .env documents, read the way dotenv reads them: `KEY=VALUE` per line, an optional `export `,
// `#` comments (whole lines, or after whitespace in an unquoted value), single, double and
// backtick quotes that may span lines, and `\n` `\r` `\t` `\"` `\\` escapes in double quotes.

export const MAX_VALUE_BYTES = 64 * 1024

export interface EnvEntry {
  key: string
  value: string
  /** 1-based line the entry starts on, and the last line it spans (multi-line quoted values). */
  line: number
  endLine: number
  quoted: boolean
}

export type EnvErrorCode = 'syntax' | 'badKey' | 'reserved' | 'duplicate' | 'empty' | 'tooLong' | 'unterminated' | 'trailing'

export interface EnvError {
  line: number
  code: EnvErrorCode
  key?: string
  /** For duplicates: the line that defined the key first. */
  other?: number
}

export interface ParsedEnv {
  entries: EnvEntry[]
  errors: EnvError[]
}

const LINE = /^\s*(export\s+)?([^=\s#]*)\s*=\s?(.*)$/

export const utf8Length = (s: string) => new TextEncoder().encode(s).length

function unescapeDouble(s: string): string {
  return s.replace(/\\([nrt"\\])/g, (_, c: string) => ({ n: '\n', r: '\r', t: '\t', '"': '"', '\\': '\\' })[c]!)
}

/** Index of the closing quote in `s` from `from`, honouring backslash escapes in double quotes. */
function closingQuote(s: string, q: string, from: number): number {
  for (let i = from; i < s.length; i++) {
    if (q === '"' && s[i] === '\\') {
      i++
      continue
    }
    if (s[i] === q) return i
  }
  return -1
}

export function keyProblem(key: string): EnvErrorCode | undefined {
  if (key.toUpperCase().startsWith('BERTH_')) return 'reserved'
  if (!RE.varKey.test(key)) return 'badKey'
  return undefined
}

export function parseEnv(text: string): ParsedEnv {
  const lines = text.split(/\r?\n/)
  const entries: EnvEntry[] = []
  const errors: EnvError[] = []
  const seen = new Map<string, number>()
  for (let i = 0; i < lines.length; i++) {
    const raw = lines[i]!
    const trimmed = raw.trim()
    if (!trimmed || trimmed.startsWith('#')) continue
    const m = raw.match(LINE)
    const line = i + 1
    if (!m || !m[2]) {
      errors.push({ line, code: 'syntax' })
      continue
    }
    const key = m[2]
    let rest = m[3]!.trimStart()
    let value: string
    let quoted = false
    let endLine = line
    const q = rest[0]
    if (q === '"' || q === "'" || q === '`') {
      quoted = true
      let close = closingQuote(rest, q, 1)
      let body = rest
      // An open quote continues on the following lines until it closes.
      while (close < 0 && i + 1 < lines.length) {
        i++
        body += '\n' + lines[i]!
        close = closingQuote(body, q, 1)
      }
      endLine = i + 1
      if (close < 0) {
        errors.push({ line, code: 'unterminated', key })
        continue
      }
      const after = body.slice(close + 1).trim()
      if (after && !after.startsWith('#')) {
        errors.push({ line: endLine, code: 'trailing', key })
        continue
      }
      const inner = body.slice(1, close)
      value = q === '"' ? unescapeDouble(inner) : inner
    } else {
      const hash = rest.search(/\s#/)
      if (hash >= 0) rest = rest.slice(0, hash)
      if (rest.startsWith('#')) rest = ''
      value = rest.trimEnd()
    }
    const kp = keyProblem(key)
    if (kp) {
      errors.push({ line, code: kp, key })
      continue
    }
    if (seen.has(key)) {
      errors.push({ line, code: 'duplicate', key, other: seen.get(key) })
      continue
    }
    seen.set(key, line)
    if (value === '') {
      errors.push({ line, code: 'empty', key })
      continue
    }
    if (utf8Length(value) > MAX_VALUE_BYTES) {
      errors.push({ line, code: 'tooLong', key })
      continue
    }
    entries.push({ key, value, line, endLine, quoted })
  }
  return { entries, errors }
}

// ---- highlighting ----

export type EnvTokenKind = 'comment' | 'keyword' | 'key' | 'punct' | 'string' | 'escape' | 'value' | 'masked'
export interface EnvToken {
  text: string
  kind?: EnvTokenKind
}

/** Masked placeholders (`••••1234`) stand for stored values the browser never sees. */
export const MASK = '••••'

/** Tokens per line for the editor's .env highlighting (multi-line quotes carry over). */
export function tokenizeEnv(text: string): EnvToken[][] {
  const out: EnvToken[][] = []
  let open: string | null = null
  const quoted = (s: string, q: string, toks: EnvToken[]): boolean => {
    // Appends a quoted run (up to and including its closing quote); true when it closed.
    const close = closingQuote(q + s, q, 1) - 1
    const body = close < 0 ? s : s.slice(0, close + 1)
    if (q === '"') {
      let last = 0
      body.replace(/\\[nrt"\\]/g, (m, at: number) => {
        if (at > last) toks.push({ text: body.slice(last, at), kind: 'string' })
        toks.push({ text: m, kind: 'escape' })
        last = at + m.length
        return m
      })
      if (last < body.length) toks.push({ text: body.slice(last), kind: 'string' })
    } else if (body) toks.push({ text: body, kind: 'string' })
    if (close < 0) return false
    tail(s.slice(close + 1), toks)
    return true
  }
  const tail = (s: string, toks: EnvToken[]) => {
    if (!s) return
    const hash = s.indexOf('#')
    if (hash < 0) toks.push({ text: s })
    else {
      if (hash > 0) toks.push({ text: s.slice(0, hash) })
      toks.push({ text: s.slice(hash), kind: 'comment' })
    }
  }
  for (const line of text.split('\n')) {
    const toks: EnvToken[] = []
    if (open) {
      if (quoted(line, open, toks)) open = null
      out.push(toks)
      continue
    }
    const trimmed = line.trimStart()
    if (trimmed.startsWith('#')) {
      out.push([{ text: line, kind: 'comment' }])
      continue
    }
    const m = line.match(/^(\s*)(export\s+)?([^=\s#]*)(\s*=\s?)(.*)$/)
    if (!m) {
      out.push(line ? [{ text: line }] : [])
      continue
    }
    if (m[1]) toks.push({ text: m[1] })
    if (m[2]) toks.push({ text: m[2], kind: 'keyword' })
    if (m[3]) toks.push({ text: m[3], kind: 'key' })
    toks.push({ text: m[4]!, kind: 'punct' })
    const v = m[5]!
    const lead = v.match(/^\s*/)![0]
    if (lead) toks.push({ text: lead })
    const rest = v.slice(lead.length)
    const q = rest[0]
    if (q === '"' || q === "'" || q === '`') {
      toks.push({ text: q, kind: 'string' })
      if (!quoted(rest.slice(1), q, toks)) open = q
    } else if (rest.startsWith(MASK)) {
      const end = rest.search(/\s/)
      toks.push({ text: end < 0 ? rest : rest.slice(0, end), kind: 'masked' })
      if (end >= 0) tail(rest.slice(end), toks)
    } else {
      const hash = rest.search(/(^|\s)#/)
      if (hash < 0) {
        if (rest) toks.push({ text: rest, kind: 'value' })
      } else {
        if (hash > 0) toks.push({ text: rest.slice(0, hash), kind: 'value' })
        toks.push({ text: rest.slice(hash), kind: 'comment' })
      }
    }
    out.push(toks)
  }
  return out
}
