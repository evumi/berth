import { loadEngine } from '@/lib/highlight'
import type { LanguageDetails } from '@/lib/worker-language/protocol'

// Share CodeBlock's Highlights engine/theme. Text nodes keep signatures and JSDoc inert.
export function languageInfo(info: LanguageDetails) {
  const dom = document.createElement('div'); dom.className = 'worker-language-info'
  const signature = document.createElement('pre'); signature.className = 'worker-language-signature'
  const code = info.displayParts?.map((part) => part.text).join('') || info.display
  signature.textContent = code
  dom.append(signature)
  if (info.documentation.trim()) {
    const documentation = document.createElement('div'); documentation.className = 'worker-language-documentation'; documentation.textContent = info.documentation; dom.append(documentation)
  }
  let destroyed = false
  void loadEngine().then((engine) => {
    if (destroyed) return
    const fragment = document.createDocumentFragment()
    engine.tokenize('typescript', code).forEach((line, index) => {
      if (index) fragment.append(document.createTextNode('\n'))
      for (const token of line) {
        const span = document.createElement('span'); span.textContent = token.text
        if (token.color) span.style.color = token.color
        if (token.italic) span.style.fontStyle = 'italic'
        if (token.bold) span.style.fontWeight = '600'
        fragment.append(span)
      }
    })
    if (destroyed) return
    signature.replaceChildren(fragment)
    signature.dataset.highlighter = 'highlights'
  }).catch(() => { /* Plain signatures remain useful if the existing WASM engine is unavailable. */ })
  return { dom, destroy: () => { destroyed = true } }
}
