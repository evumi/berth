import * as React from 'react'
import { Compartment, EditorState } from '@codemirror/state'
import { EditorView, drawSelection, keymap, lineNumbers } from '@codemirror/view'
import { defaultKeymap, history, historyKeymap, indentWithTab } from '@codemirror/commands'
import { searchKeymap } from '@codemirror/search'
import { getNonce } from 'get-nonce'
import { workerHighlights } from '@/components/worker/highlights'
import { useResolvedTheme } from '@/lib/theme'

const theme = EditorView.theme({
  '&': { height: '100%', fontSize: '13px', backgroundColor: 'var(--color-surface)', color: 'var(--color-body)' },
  '.cm-scroller': { overflow: 'auto', fontFamily: 'var(--font-mono)', lineHeight: '1.75' },
  '.cm-content': { padding: '16px 0', caretColor: 'var(--color-title)' },
  '.cm-line': { padding: '0 16px' },
  '.cm-gutters': { backgroundColor: 'var(--color-surface)', color: 'var(--color-helper)', border: 'none', paddingLeft: '12px' },
  '&.cm-focused': { outline: 'none' },
  '.cm-selectionBackground, &.cm-focused .cm-selectionBackground': { backgroundColor: 'color-mix(in srgb, var(--color-info) 22%, transparent)' },
  '.cm-cursor': { borderLeftColor: 'var(--color-title)' },
})

// SQL colouring uses the shared Highlights lexer; no SQL parser or language server is installed.
export function SqlEditor({ value, onChange, onRun, disabled, label }: {
  value: string; onChange: (value: string) => void; onRun: () => void; disabled: boolean; label: string
}) {
  const host = React.useRef<HTMLDivElement>(null)
  const view = React.useRef<EditorView | null>(null)
  const access = React.useRef(new Compartment())
  const appearance = React.useRef(new Compartment())
  const scheme = useResolvedTheme()
  const latest = React.useRef({ value, onChange, onRun, disabled, label, scheme })
  latest.current = { value, onChange, onRun, disabled, label, scheme }
  React.useEffect(() => {
    if (!host.current) return
    const current = latest.current
    const editor = new EditorView({ parent: host.current, state: EditorState.create({ doc: current.value, extensions: [
      lineNumbers(), history(), drawSelection(), workerHighlights('sql'), theme,
      access.current.of([EditorState.readOnly.of(current.disabled), EditorView.editable.of(!current.disabled)]),
      appearance.current.of(EditorView.theme({}, { dark: current.scheme === 'dark' })),
      keymap.of([{ key: 'Mod-Enter', run: () => { if (!latest.current.disabled) latest.current.onRun(); return true } }, ...defaultKeymap, ...historyKeymap, ...searchKeymap, indentWithTab]),
      EditorView.contentAttributes.of({ 'aria-label': current.label, 'data-testid': 'database-sql-editor', 'aria-multiline': 'true' }),
      EditorView.cspNonce.of(getNonce() ?? ''),
      EditorView.updateListener.of((update) => { if (update.docChanged) latest.current.onChange(update.state.doc.toString()) }),
    ] }) })
    view.current = editor
    return () => { editor.destroy(); view.current = null }
  }, [])
  React.useEffect(() => { const editor = view.current; if (editor && editor.state.doc.toString() !== value) editor.dispatch({ changes: { from: 0, to: editor.state.doc.length, insert: value } }) }, [value])
  React.useEffect(() => { view.current?.dispatch({ effects: [access.current.reconfigure([EditorState.readOnly.of(disabled), EditorView.editable.of(!disabled)]), appearance.current.reconfigure(EditorView.theme({}, { dark: scheme === 'dark' }))] }) }, [disabled, scheme])
  return <div ref={host} className="h-full min-w-0 overflow-hidden" />
}
