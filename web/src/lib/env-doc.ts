import { MASK, parseEnv, type EnvError } from './dotenv'

// The variables page's raw editor shows an environment's variables as a .env document. Stored
// values are write-only (AGENTS.md rule 3), so each existing key appears with a masked
// placeholder built from its last4 hint; leaving the placeholder alone means "unchanged".

export interface StoredVar {
  id: string
  key: string
  last4: string
  build_time: boolean
}

export const masked = (last4: string) => MASK + last4

/** The document for a set of stored variables: one `KEY=••••last4` line each, sorted by key. */
export function envDocument(vars: StoredVar[]): string {
  const lines = [...vars].sort((a, b) => a.key.localeCompare(b.key)).map((v) => `${v.key}=${masked(v.last4)}`)
  return lines.length ? lines.join('\n') + '\n' : ''
}

export type DocErrorCode = EnvError['code'] | 'maskEdited' | 'maskNew'
export interface DocError {
  line: number
  code: DocErrorCode
  key?: string
  other?: number
}

export interface EnvPlan {
  added: { key: string; value: string; line: number }[]
  changed: { key: string; value: string; line: number; prev: StoredVar }[]
  removed: StoredVar[]
  unchanged: string[]
  errors: DocError[]
}

export function planEnv(text: string, stored: StoredVar[]): EnvPlan {
  const { entries, errors } = parseEnv(text)
  const byKey = new Map(stored.map((v) => [v.key, v]))
  const plan: EnvPlan = { added: [], changed: [], removed: [], unchanged: [], errors: [...errors] }
  const present = new Set<string>()
  for (const e of entries) {
    const prev = byKey.get(e.key)
    present.add(e.key)
    if (!e.quoted && e.value.startsWith(MASK)) {
      // A placeholder: only the exact one for this key keeps the stored value.
      if (prev && e.value === masked(prev.last4)) plan.unchanged.push(e.key)
      else plan.errors.push({ line: e.line, code: prev ? 'maskEdited' : 'maskNew', key: e.key })
      continue
    }
    if (prev) plan.changed.push({ key: e.key, value: e.value, line: e.line, prev })
    else plan.added.push({ key: e.key, value: e.value, line: e.line })
  }
  // A key whose line has an error is not "removed": the user is still working on it.
  for (const er of errors) if (er.key) present.add(er.key)
  plan.removed = stored.filter((v) => !present.has(v.key)).sort((a, b) => a.key.localeCompare(b.key))
  plan.errors.sort((a, b) => a.line - b.line)
  return plan
}

export const hasChanges = (p: EnvPlan) => p.added.length + p.changed.length + p.removed.length > 0

/**
 * What "copy" puts on the clipboard: the keys with masked values only, never a value, not even
 * one the user just typed (it may be a secret pasted from elsewhere).
 */
export function maskedCopy(text: string, stored: StoredVar[]): string {
  const byKey = new Map(stored.map((v) => [v.key, v]))
  const { entries } = parseEnv(text)
  const lines = entries.map((e) => {
    const prev = byKey.get(e.key)
    const keep = prev && !e.quoted && e.value === masked(prev.last4)
    return `${e.key}=${keep ? masked(prev.last4) : MASK}`
  })
  return lines.length ? lines.join('\n') + '\n' : ''
}
