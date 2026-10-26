import * as React from 'react'

export type { EngineLang, Tok } from './types'

type Engine = typeof import('./engine')

let pending: Promise<Engine> | null = null
let loaded: Engine | null = null

/** Loads the highlighter chunk and its WebAssembly once; later calls share the promise. */
export function loadEngine(): Promise<Engine> {
  pending ??= import('./engine')
    .then(async (m) => {
      await m.ready()
      return (loaded = m)
    })
    .catch((e: unknown) => {
      // Plain text is a fine fallback; allow a later page to try again.
      pending = null
      throw e
    })
  return pending
}

/** The engine once loaded (null until then, or when `enabled` is false): editors render plain text meanwhile. */
export function useEngine(enabled = true): Engine | null {
  const [engine, setEngine] = React.useState<Engine | null>(loaded)
  React.useEffect(() => {
    if (!enabled || engine) return
    let live = true
    loadEngine().then(
      (m) => live && setEngine(m),
      (e: unknown) => console.warn('code highlighting unavailable', e),
    )
    return () => {
      live = false
    }
  }, [enabled, engine])
  return enabled ? engine : null
}
