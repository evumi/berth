// Stands in for @pierre/diffs' utils/hostTheme.js and utils/createUnsafeCSSStyleNode.js (see the
// resolver in vite.config.ts). The diff view keeps its theme CSS in <style> elements inside its
// shadow root; the panel's CSP admits only <style> elements carrying the response's nonce, so
// these copies add it. Same behaviour otherwise.
//
// The nonce is read from the meta tag the panel fills in (lib/csp.ts names it) rather than
// through get-nonce: sharing that module with this lazy chunk regroups the entry chunks.
const NONCE_META = 'berth-csp-nonce'
const PLACEHOLDER = '__BERTH_CSP_NONCE__'

function nonce(): string | undefined {
  const n = document.querySelector(`meta[name="${NONCE_META}"]`)?.getAttribute('content')
  return n && n !== PLACEHOLDER ? n : undefined
}

function styleNode(attr: string): HTMLStyleElement {
  const node = document.createElement('style')
  node.setAttribute(attr, '')
  const n = nonce()
  if (n) node.nonce = n
  return node
}

export function createHostThemeStyleNode(): HTMLStyleElement {
  return styleNode('data-theme-css')
}

export function upsertHostThemeStyle({
  shadowRoot,
  currentNode,
  themeCSS,
}: {
  shadowRoot: ShadowRoot
  currentNode?: HTMLStyleElement
  themeCSS: string
}): HTMLStyleElement | undefined {
  if (themeCSS.trim() === '') {
    currentNode?.remove()
    return undefined
  }
  currentNode ??= createHostThemeStyleNode()
  currentNode.textContent = themeCSS
  if (currentNode.parentNode !== shadowRoot) shadowRoot.appendChild(currentNode)
  return currentNode
}

export function createUnsafeCSSStyleNode(): HTMLStyleElement {
  return styleNode('data-unsafe-css')
}
