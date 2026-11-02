// Pure helpers for the self-update page and banner (docs/API.md "Updates").
import type { UpdateErrorCode, UpdateStatus, UpgradeState } from './types'

/** States in which the panel is working on an upgrade: poll fast and lock the buttons. */
export const ACTIVE_STATES: readonly UpgradeState[] = ['downloading', 'verifying', 'backing_up', 'installing', 'restarting', 'agents']

/** The panel steps shown in the progress view, in order (agents is shown with its own x/y). */
export const PANEL_STEPS = ['downloading', 'verifying', 'backing_up', 'installing', 'restarting', 'agents'] as const

export function isActive(state: UpgradeState | undefined): boolean {
  return !!state && ACTIVE_STATES.includes(state)
}

export const FAST_POLL = 2_000
/** While a node is behind the panel: the panel rolls agents as they reconnect after its restart. */
export const NODE_POLL = 10_000
export const SLOW_POLL = 5 * 60_000

/**
 * How often to ask GET /updates. Fast while an upgrade runs, and also while the panel is away
 * (it restarts itself: requests fail until the new binary serves); slow otherwise.
 */
export function pollInterval(data: UpdateStatus | undefined, failing: boolean): number {
  // Never loaded (403, or 503 on a panel without the update service): nothing to follow.
  if (!data) return SLOW_POLL
  if (isActive(data.upgrade.state)) return FAST_POLL
  if (failing && restartPending(data)) return FAST_POLL
  if (!failing && (data.nodes ?? []).some((n) => n.update === 'updating' || n.update === 'pending' || n.update === 'offline')) return NODE_POLL
  return SLOW_POLL
}

/** The last status we saw says the panel is about to restart into a version it does not run yet. */
export function restartPending(data: UpdateStatus | undefined): boolean {
  if (!data) return false
  const target = data.upgrade.target
  return (data.upgrade.state === 'restarting' || data.upgrade.state === 'installing') && !!target && target !== data.current
}

/** Versions arrive as tags (v0.0.2); older agents may report 0.4.2. Show them with one leading v. */
export function fmtVersion(v: string | undefined): string {
  if (!v) return '—'
  if (v === 'dev') return v
  return /^\d/.test(v) ? `v${v}` : v
}

const HHMM = /^([01]\d|2[0-3]):[0-5]\d$/
export function validWindowTime(s: string): boolean {
  return HHMM.test(s.trim())
}

const ERROR_CODES: readonly UpdateErrorCode[] = ['token_missing', 'token_invalid', 'app_unavailable', 'app_ambiguous', 'repo_unavailable', 'not_found', 'rate_limited', 'invalid_manifest', 'network']
/** Known error codes map to friendly text; anything else falls back to the server's message. */
export function updateErrorKey(code: string | undefined): Exclude<UpdateErrorCode, ''> | 'other' {
  return code && (ERROR_CODES as readonly string[]).includes(code) ? (code as Exclude<UpdateErrorCode, ''>) : 'other'
}

/** A discovered npm version does not mean its private release was successfully checked. */
export function updateCheckState(s: UpdateStatus): 'error' | 'available' | 'publishing' | 'current' | 'unknown' {
  if (s.error || s.error_code) return 'error'
  if (s.available) return 'available'
  if (s.publishing) return 'publishing'
  return s.latest ? 'current' : 'unknown'
}

export type NoteBlock =
  | { kind: 'heading'; text: string }
  | { kind: 'item'; text: string }
  | { kind: 'para'; text: string }
  | { kind: 'code'; text: string; language?: string }

/**
 * A tiny, safe reading of release notes: headings, bullet items, fenced code and paragraphs
 * become blocks of plain text (rendered as text nodes, never as HTML). Inline markdown
 * (`**bold**`, `` `code` ``, [label](url)) is reduced to its text; links are not followed.
 */
export function parseNotes(src: string): NoteBlock[] {
  const out: NoteBlock[] = []
  const lines = src.replace(/\r\n?/g, '\n').split('\n')
  let para: string[] = []
  const flush = () => {
    if (para.length) out.push({ kind: 'para', text: inline(para.join(' ')) })
    para = []
  }
  for (let i = 0; i < lines.length; i++) {
    const raw = lines[i]!
    const line = raw.trim()
    if (line.startsWith('```')) {
      flush()
      const code: string[] = []
      for (i++; i < lines.length && !lines[i]!.trim().startsWith('```'); i++) code.push(lines[i]!)
      const language = line.slice(3).trim().split(/\s/)[0]
      out.push({ kind: 'code', text: code.join('\n'), ...(language ? { language } : {}) })
      continue
    }
    if (!line) {
      flush()
      continue
    }
    const h = /^#{1,6}\s+(.*)$/.exec(line)
    if (h) {
      flush()
      out.push({ kind: 'heading', text: inline(h[1]!) })
      continue
    }
    const li = /^(?:[-*+]|\d+[.)])\s+(.*)$/.exec(line)
    if (li) {
      flush()
      out.push({ kind: 'item', text: inline(li[1]!) })
      continue
    }
    if (/^(<!--.*-->|---+|\*\*\*+)$/.test(line)) {
      flush()
      continue
    }
    para.push(line)
  }
  flush()
  return out
}

function inline(s: string): string {
  return s
    .replace(/<!--.*?-->/g, '')
    .replace(/!\[([^\]]*)\]\([^)]*\)/g, '$1')
    .replace(/\[([^\]]+)\]\(([^)\s]+)\)/g, (_m, label: string, url: string) => (label === url ? url : `${label} (${url})`))
    .replace(/\*\*([^*]+)\*\*|__([^_]+)__/g, (_m, a?: string, b?: string) => a ?? b ?? '')
    .replace(/`([^`]+)`/g, '$1')
    .trim()
}

const DISMISS_KEY = 'berth_update_dismissed'
/** The banner version the admin dismissed; storage may be unavailable (private mode). */
export function dismissedVersion(): string {
  try {
    return localStorage.getItem(DISMISS_KEY) ?? ''
  } catch {
    return ''
  }
}
export function dismissVersion(v: string) {
  try {
    localStorage.setItem(DISMISS_KEY, v)
  } catch {
    /* the banner just comes back on the next load */
  }
}
