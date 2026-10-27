import { autocompletion, insertCompletionText } from '@codemirror/autocomplete'
import { hoverTooltip, EditorView, keymap } from '@codemirror/view'
import { linter, lintGutter } from '@codemirror/lint'
import type { Extension } from '@codemirror/state'
import type { WorkerLanguageClient } from '@/lib/worker-language/client'
import type { LanguageDefinition } from '@/lib/worker-language/protocol'
import { languageInfo } from './language-info'

export function languageExtensions(path: string, client: () => WorkerLanguageClient | null, navigate: (target: LanguageDefinition) => void, text: () => { openSource: string; importNavigation: string }): Extension {
  let navigation = 0
  const goToDefinition = (view: EditorView, position = view.state.selection.main.head) => {
    const doc = view.state.doc
    const request = ++navigation
    // Mouse focus, caret movement and lint results can change the state without changing its source.
    void client()?.request('definition', path, position).then((target) => { if (target && request === navigation && view.dom.isConnected && view.state.doc === doc) navigate(target) })
    return true
  }
  return [
    lintGutter(),
    linter(async (view) => {
      const doc = view.state.doc
      const diagnostics = await client()?.request('diagnostics', path)
      return view.state.doc === doc ? diagnostics ?? [] : []
    }, { delay: 450 }),
    autocompletion({ override: [async (context) => {
      const word = context.matchBefore(/[\w$]*/)
      if (!context.explicit && !word?.text && context.state.sliceDoc(Math.max(0, context.pos - 1), context.pos) !== '.') return null
      const entries = await client()?.request('completions', path, context.pos)
      if (!entries || context.aborted) return null
      const from = entries[0]?.from ?? word?.from ?? context.pos
      const suffix = context.state.sliceDoc(context.pos, context.state.doc.lineAt(context.pos).to).match(/^[\w$]*/)?.[0].length ?? 0
      return { from, to: context.pos + suffix, options: entries.map((entry) => ({
        label: entry.label, type: entry.type, detail: entry.detail,
        apply: (view, _completion, from, to) => view.dispatch(insertCompletionText(view.state, entry.insertText ?? entry.label, entry.from ?? from, entry.to ?? to)),
        info: async () => {
          const details = await client()?.request('details', path, context.pos, entry.label)
          return details ? languageInfo(details) : null
        },
      })) }
    }] }),
    hoverTooltip(async (view, position) => {
      const doc = view.state.doc
      const info = await client()?.request('hover', path, position)
      if (!info || !view.dom.isConnected || view.state.doc !== doc) return null
      return { pos: info.from, end: info.to, above: true, create: () => {
        const rendered = languageInfo(info)
        const { dom } = rendered
        if (info.target) {
          const open = document.createElement('button'); open.type = 'button'; open.className = 'worker-language-open-source'; open.textContent = text().openSource; open.title = text().importNavigation
          open.addEventListener('mousedown', (event) => event.preventDefault())
          // Resolve again on activation so a deleted/renamed target can never be reopened from an old tooltip.
          open.addEventListener('click', (event) => { event.preventDefault(); event.stopPropagation(); goToDefinition(view, info.from) })
          dom.append(open)
        }
        return rendered
      } }
    }, { hoverTime: 350 }),
    keymap.of([{ key: 'F12', run: goToDefinition }]),
    EditorView.domEventHandlers({ mousedown(event, view) {
      if (!(event.metaKey || event.ctrlKey) || event.button !== 0) return false
      const position = view.posAtCoords({ x: event.clientX, y: event.clientY })
      if (position === null) return false
      event.preventDefault(); return goToDefinition(view, position)
    }, click(event) {
      if (!(event.metaKey || event.ctrlKey) || event.button !== 0) return false
      event.preventDefault(); return true
    } }),
  ]
}
