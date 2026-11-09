import { ApiError } from '@/lib/api'
import type { Variable } from '@/lib/types'

// Prefill for the variable editor (AGENTS.md rule 3). Opening the editor is the explicit user
// action behind exactly one scoped POST reveal of that variable. The value lives only in the
// editor's component state: this module keeps nothing, and nothing goes to a query cache or to
// browser storage.

/** Why the editor opens without the current value. */
export type PrefillSkip =
  /** Viewers never reveal (they get no editor at all; kept for completeness). */
  | 'viewer'
  /** A database service's own credentials: they keep their dedicated Connection reveal. */
  | 'database'

export type PrefillState =
  | { status: 'loading' }
  | { status: 'ready'; value: string }
  | { status: 'failed'; reason: 'rate_limited' | 'error'; retryAfter?: number }
  | { status: 'skipped'; reason: PrefillSkip }

/** What the editor may do for this variable; the same rule as the list's Reveal button. */
export function prefillPolicy(input: {
  canWrite: boolean
  service: { id: string; source: { type: string } }
  variable: Pick<Variable, 'service_id'>
}): 'reveal' | PrefillSkip {
  if (!input.canWrite) return 'viewer'
  if (input.service.source.type === 'database' && input.variable.service_id === input.service.id) return 'database'
  return 'reveal'
}

export type Reveal = (signal: AbortSignal) => Promise<{ id: string; value: string }>

/**
 * Starts the one reveal for an editor that just opened. `onChange` gets every state; after
 * `dispose()` (editor closed or unmounted) the request is aborted and a late answer is dropped.
 */
export function startPrefill(opts: {
  policy: 'reveal' | PrefillSkip
  variableId: string
  reveal: Reveal
  onChange: (s: PrefillState) => void
}): { dispose: () => void } {
  if (opts.policy !== 'reveal') {
    opts.onChange({ status: 'skipped', reason: opts.policy })
    return { dispose: () => {} }
  }
  const ctl = new AbortController()
  opts.onChange({ status: 'loading' })
  opts
    .reveal(ctl.signal)
    .then((r) => {
      if (ctl.signal.aborted) return
      // Only ever the variable that was opened.
      if (r.id !== opts.variableId || typeof r.value !== 'string') opts.onChange({ status: 'failed', reason: 'error' })
      else opts.onChange({ status: 'ready', value: r.value })
    })
    .catch((e: unknown) => {
      if (ctl.signal.aborted) return
      if (e instanceof ApiError && e.code === 'rate_limited') opts.onChange({ status: 'failed', reason: 'rate_limited', retryAfter: e.retryAfter })
      else opts.onChange({ status: 'failed', reason: 'error' })
    })
  return { dispose: () => ctl.abort() }
}
