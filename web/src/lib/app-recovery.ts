const RELOAD_KEY = 'berth_app_reload'

/** Match module/stylesheet transport failures, never an API's generic "Failed to fetch". */
export function isAssetLoadError(error: unknown): boolean {
  if (!(error instanceof Error)) return false
  return /Failed to fetch dynamically imported module|error loading dynamically imported module|Importing a module script failed|Unable to preload CSS/i.test(error.message)
}

/** One recovery per entry bundle; a later upgrade must still load its new frontend. */
export function reloadAppOnce(targetVersion?: string): boolean {
  if (typeof window === 'undefined') return false
  const entry = document.querySelector<HTMLScriptElement>('script[type="module"][src]')?.src
  // Without durable tab storage, a broken deployment could otherwise reload forever.
  if (!entry) return false
  const key = targetVersion ? 'berth_update_reload' : RELOAD_KEY
  const identity = targetVersion ? `${entry}:${targetVersion}` : entry
  try {
    if (sessionStorage.getItem(key) === identity) return false
    sessionStorage.setItem(key, identity)
  } catch {
    return false
  }
  // Keep the current route, search parameters and fragment.
  window.location.reload()
  return true
}

let installed = false
export function installAssetRecovery(isNavigating: () => boolean): void {
  if (typeof window === 'undefined' || installed) return
  installed = true
  window.addEventListener('vite:preloadError', (event) => {
    const error = (event as Event & { payload?: unknown }).payload
    // Intent preloads (hovering a link) must not discard a form the user is still editing.
    if (isNavigating() && isAssetLoadError(error) && reloadAppOnce()) event.preventDefault()
  })
}
