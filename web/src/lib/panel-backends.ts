export const MAX_PANEL_BACKENDS = 8

/** Mirrors the API's HTTP origin validation; the API normalizes the saved list. */
export function isValidPanelBackend(value: string): boolean {
  if (!/^https?:\/\//.test(value) || /[?#\s]/.test(value)) return false
  try {
    const url = new URL(value)
    if (url.username || url.password || !url.hostname || (url.pathname !== '' && url.pathname !== '/')) return false
    return /^(\[[0-9a-fA-F:.]+\]|[A-Za-z0-9._-]+)$/.test(url.hostname) && (!url.port || Number(url.port) > 0)
  } catch {
    return false
  }
}
