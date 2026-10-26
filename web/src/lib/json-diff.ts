// Structural diff of two JSON values as JSON Pointer paths (RFC 6901): what the config review
// lists beside the line diff. Objects compare key by key, arrays index by index; a value whose
// type changed, or a primitive that differs, is one "changed" path.

import type { Json } from './config'

export type PathChangeKind = 'added' | 'removed' | 'changed'

export interface PathChange {
  kind: PathChangeKind
  /** Unescaped segments, root first. Empty for the root itself. */
  segments: string[]
  /** The JSON Pointer ("" for the root). */
  pointer: string
  before?: Json
  after?: Json
}

const isObject = (v: Json | undefined): v is { [k: string]: Json } => !!v && typeof v === 'object' && !Array.isArray(v)

// Same order the editor's pretty() prints keys in (code points), so the list follows the text.
const byCodePoint = (a: string, b: string) => (a < b ? -1 : a > b ? 1 : 0)

/** One pointer segment, escaped (`~` → `~0`, `/` → `~1`). */
export function escapeSegment(s: string): string {
  return s.replace(/~/g, '~0').replace(/\//g, '~1')
}

export function toPointer(segments: string[]): string {
  return segments.map((s) => '/' + escapeSegment(s)).join('')
}

function same(a: Json, b: Json): boolean {
  if (a === b) return true
  if (Array.isArray(a)) return Array.isArray(b) && a.length === b.length && a.every((v, i) => same(v, b[i]!))
  if (isObject(a)) {
    if (!isObject(b)) return false
    const ka = Object.keys(a)
    if (ka.length !== Object.keys(b).length) return false
    return ka.every((k) => k in b && same(a[k]!, b[k]!))
  }
  return false
}

/**
 * The paths where `after` differs from `before`. A key or index present on one side only is one
 * added or removed path (its children are not listed). Stops after `limit` entries.
 */
export function jsonPathDiff(before: Json, after: Json, limit = 1000): PathChange[] {
  const out: PathChange[] = []
  const walk = (a: Json, b: Json, path: string[]) => {
    if (out.length >= limit) return
    if (isObject(a) && isObject(b)) {
      const keys = [...new Set([...Object.keys(a), ...Object.keys(b)])].sort(byCodePoint)
      for (const k of keys) {
        if (out.length >= limit) return
        const p = [...path, k]
        if (!(k in a)) out.push({ kind: 'added', segments: p, pointer: toPointer(p), after: b[k]! })
        else if (!(k in b)) out.push({ kind: 'removed', segments: p, pointer: toPointer(p), before: a[k]! })
        else walk(a[k]!, b[k]!, p)
      }
      return
    }
    if (Array.isArray(a) && Array.isArray(b)) {
      const n = Math.max(a.length, b.length)
      for (let i = 0; i < n; i++) {
        if (out.length >= limit) return
        const p = [...path, String(i)]
        if (i >= a.length) out.push({ kind: 'added', segments: p, pointer: toPointer(p), after: b[i]! })
        else if (i >= b.length) out.push({ kind: 'removed', segments: p, pointer: toPointer(p), before: a[i]! })
        else walk(a[i]!, b[i]!, p)
      }
      return
    }
    if (!same(a, b)) out.push({ kind: 'changed', segments: path, pointer: toPointer(path), before: a, after: b })
  }
  walk(before, after, [])
  return out
}

export function countChanges(changes: PathChange[]): Record<PathChangeKind, number> {
  const c = { added: 0, removed: 0, changed: 0 }
  for (const ch of changes) c[ch.kind]++
  return c
}

/** A value on one line, cut to `max` characters: `"Ada"`, `{"a":1,…`. */
export function compactValue(v: Json | undefined, max = 60): string {
  if (v === undefined) return ''
  const s = JSON.stringify(v)
  return s.length > max ? s.slice(0, Math.max(1, max - 1)) + '…' : s
}
