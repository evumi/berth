// The terminal's VT engine: libghostty compiled to WebAssembly (@wterm/ghostty). The module and
// its ~600 KB WASM are imported only when a terminal connects, so no other route pays for them;
// Vite emits the binary as a hashed asset that the panel serves as application/wasm.
import type { GhosttyCore } from '@wterm/ghostty'

/** Scrollback budget in bytes (Ghostty counts pages, not lines): a few thousand 80-column rows. */
const SCROLLBACK_BYTES = 2 << 20

/** A hung WASM request must not hold the session hostage: past this the built-in core stands in. */
export const CORE_LOAD_TIMEOUT_MS = 10_000

type Disposable = { dispose(): void }

async function loadGhostty(): Promise<GhosttyCore> {
  const { GhosttyCore } = await import('@wterm/ghostty')
  return GhosttyCore.load({ scrollbackLimit: SCROLLBACK_BYTES })
}

/**
 * Settles with the loaded core, or rejects once `ms` pass. A core that arrives after the
 * timeout is disposed, since nobody will own it.
 */
export function withLoadTimeout<T extends Disposable>(load: Promise<T>, ms: number): Promise<T> {
  return new Promise<T>((resolve, reject) => {
    let late = false
    const timer = setTimeout(() => {
      late = true
      reject(new Error(`terminal core did not load within ${ms} ms`))
    }, ms)
    load.then(
      (c) => {
        if (late) return c.dispose()
        clearTimeout(timer)
        resolve(c)
      },
      (err: unknown) => {
        if (late) return
        clearTimeout(timer)
        reject(err)
      },
    )
  })
}

/** A fresh core for one terminal; the caller owns it and must dispose() it. */
export function loadTerminalCore(load: () => Promise<GhosttyCore> = loadGhostty, ms = CORE_LOAD_TIMEOUT_MS): Promise<GhosttyCore> {
  return withLoadTimeout(load(), ms)
}
