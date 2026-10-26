// Pure helpers for the project config editor (docs/API.md "Config"). The server is the
// authority; these mirror its rules so the editor can say what is wrong before saving.

export type Json = null | boolean | number | string | Json[] | { [k: string]: Json }
export type JsonObject = { [k: string]: Json }

export const CONFIG_MAX_BYTES = 524_288
export const CONFIG_ORG_MAX_BYTES = 5_242_880
export const CONFIG_KEY_RE = /^[A-Za-z0-9_.-]{1,256}$/

function sortDeep(v: Json): Json {
  if (Array.isArray(v)) return v.map(sortDeep)
  if (v && typeof v === 'object') {
    const out: JsonObject = {}
    for (const k of Object.keys(v).sort(byCodePoint)) out[k] = sortDeep(v[k]!)
    return out
  }
  return v
}

// The server (Go) sorts keys by bytes; for the keys config allows that is code point order.
function byCodePoint(a: string, b: string): number {
  return a < b ? -1 : a > b ? 1 : 0
}

/** Canonical form: keys sorted at every level, no whitespace. */
export function canonical(v: Json): string {
  return JSON.stringify(sortDeep(v))
}

/** What the editor shows: sorted keys, 2-space indent. */
export function pretty(v: Json): string {
  return JSON.stringify(sortDeep(v), null, 2)
}

export function byteLength(s: string): number {
  return new TextEncoder().encode(s).length
}

export type ConfigProblem =
  | { kind: 'parse'; message: string }
  | { kind: 'notObject' }
  | { kind: 'badKey'; key: string }
  | { kind: 'tooLarge'; size: number }

export type Validated = { ok: true; value: JsonObject; size: number } | { ok: false; problem: ConfigProblem }

/** Parses and checks the editor text the way PUT .../config does. */
export function validateConfig(text: string): Validated {
  let v: unknown
  try {
    v = JSON.parse(text)
  } catch (e) {
    return { ok: false, problem: { kind: 'parse', message: e instanceof Error ? e.message : String(e) } }
  }
  if (!v || typeof v !== 'object' || Array.isArray(v)) return { ok: false, problem: { kind: 'notObject' } }
  const obj = v as JsonObject
  for (const k of Object.keys(obj)) if (!CONFIG_KEY_RE.test(k)) return { ok: false, problem: { kind: 'badKey', key: k } }
  const size = byteLength(canonical(obj))
  if (size > CONFIG_MAX_BYTES) return { ok: false, problem: { kind: 'tooLarge', size } }
  return { ok: true, value: obj, size }
}

export type KeyDiff = { added: string[]; removed: string[]; changed: string[] }

/** Top-level key changes, like the server's audit summary. */
export function keyDiff(before: JsonObject, after: JsonObject): KeyDiff {
  const added: string[] = []
  const removed: string[] = []
  const changed: string[] = []
  for (const k of Object.keys(after).sort(byCodePoint)) {
    if (!(k in before)) added.push(k)
    else if (canonical(before[k]!) !== canonical(after[k]!)) changed.push(k)
  }
  for (const k of Object.keys(before).sort(byCodePoint)) if (!(k in after)) removed.push(k)
  return { added, removed, changed }
}

export function sameDocument(a: JsonObject, b: JsonObject): boolean {
  return canonical(a) === canonical(b)
}

export type DiffLine = { op: ' ' | '+' | '-'; text: string; a?: number; b?: number }

// Above this many LCS cells the middle part is shown as removed + added (no alignment).
const LCS_CELLS = 4_000_000

/** Line diff of two texts (LCS after trimming the common prefix and suffix). */
export function lineDiff(before: string, after: string): DiffLine[] {
  const a = before === '' ? [] : before.split('\n')
  const b = after === '' ? [] : after.split('\n')
  let pre = 0
  while (pre < a.length && pre < b.length && a[pre] === b[pre]) pre++
  let suf = 0
  while (suf < a.length - pre && suf < b.length - pre && a[a.length - 1 - suf] === b[b.length - 1 - suf]) suf++
  const out: DiffLine[] = []
  for (let i = 0; i < pre; i++) out.push({ op: ' ', text: a[i]!, a: i + 1, b: i + 1 })
  const am = a.slice(pre, a.length - suf)
  const bm = b.slice(pre, b.length - suf)
  const n = am.length
  const m = bm.length
  if (n * m > LCS_CELLS) {
    am.forEach((text, i) => out.push({ op: '-', text, a: pre + i + 1 }))
    bm.forEach((text, j) => out.push({ op: '+', text, b: pre + j + 1 }))
  } else {
    // dp[i][j] = LCS length of am[i:], bm[j:]
    const w = m + 1
    const dp = new Uint32Array((n + 1) * w)
    for (let i = n - 1; i >= 0; i--)
      for (let j = m - 1; j >= 0; j--)
        dp[i * w + j] = am[i] === bm[j] ? dp[(i + 1) * w + j + 1]! + 1 : Math.max(dp[(i + 1) * w + j]!, dp[i * w + j + 1]!)
    let i = 0
    let j = 0
    while (i < n || j < m) {
      if (i < n && j < m && am[i] === bm[j]) {
        out.push({ op: ' ', text: am[i]!, a: pre + i + 1, b: pre + j + 1 })
        i++
        j++
      } else if (i < n && (j >= m || dp[(i + 1) * w + j]! >= dp[i * w + j + 1]!)) {
        // removals before additions, like unified diffs
        out.push({ op: '-', text: am[i]!, a: pre + i + 1 })
        i++
      } else {
        out.push({ op: '+', text: bm[j]!, b: pre + j + 1 })
        j++
      }
    }
  }
  const offA = a.length - suf
  const offB = b.length - suf
  for (let k = 0; k < suf; k++) out.push({ op: ' ', text: a[offA + k]!, a: offA + k + 1, b: offB + k + 1 })
  return out
}

export type DiffRow = DiffLine | { op: 'skip'; count: number }

/** Keeps `context` unchanged lines around each change and folds the rest. */
export function foldDiff(lines: DiffLine[], context = 3): DiffRow[] {
  const keep = new Array<boolean>(lines.length).fill(false)
  lines.forEach((l, i) => {
    if (l.op === ' ') return
    for (let k = Math.max(0, i - context); k <= Math.min(lines.length - 1, i + context); k++) keep[k] = true
  })
  const out: DiffRow[] = []
  let skipped = 0
  lines.forEach((l, i) => {
    if (keep[i]) {
      if (skipped) out.push({ op: 'skip', count: skipped })
      skipped = 0
      out.push(l)
    } else skipped++
  })
  if (skipped) out.push({ op: 'skip', count: skipped })
  return out
}

/** The env snippet the empty state shows. */
export const CONFIG_SNIPPET = `const res = await fetch(process.env.BERTH_CONFIG_URL + "/v1/config", {
  headers: { Authorization: "Bearer " + process.env.BERTH_CONFIG_TOKEN },
})
const config = await res.json()
const etag = res.headers.get("ETag")

// Wait up to 30 s for the next change (304 when nothing changed)
const next = await fetch(process.env.BERTH_CONFIG_URL + "/v1/config?wait=30", {
  headers: { Authorization: "Bearer " + process.env.BERTH_CONFIG_TOKEN, "If-None-Match": etag },
})`
