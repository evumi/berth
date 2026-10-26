import { setNonce } from 'get-nonce'

// The panel's CSP allows no inline <style> except with a per-response nonce. Radix dialogs
// (react-remove-scroll via react-style-singleton) inject one <style> to lock page scrolling; they
// take the nonce from get-nonce. The panel replaces this placeholder in the served shell
// (internal/panel/webui); in `vite dev` it stays as is and nothing is set.
export const CSP_NONCE_META = 'berth-csp-nonce'
export const CSP_NONCE_PLACEHOLDER = '__BERTH_CSP_NONCE__'

export function applyCspNonce() {
  if (typeof document === 'undefined') return
  const n = document.querySelector(`meta[name="${CSP_NONCE_META}"]`)?.getAttribute('content')
  if (n && n !== CSP_NONCE_PLACEHOLDER) setNonce(n)
}
