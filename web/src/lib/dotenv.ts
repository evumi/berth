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

/** Masked placeholders (`••••1234`) stand for stored values the browser never sees. */
export const MASK = '••••'
