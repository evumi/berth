import * as React from 'react'
import { Compartment, EditorState, StateEffect, StateField } from '@codemirror/state'
import { EditorView, drawSelection, highlightActiveLine, highlightActiveLineGutter, keymap, lineNumbers } from '@codemirror/view'
import { defaultKeymap, history, historyKeymap, indentWithTab, invertedEffects, isolateHistory } from '@codemirror/commands'
import { bracketMatching, foldGutter, indentOnInput } from '@codemirror/language'
import { autocompletion, closeBrackets, closeBracketsKeymap, completionKeymap } from '@codemirror/autocomplete'
import { searchKeymap, highlightSelectionMatches } from '@codemirror/search'
import { javascript } from '@codemirror/lang-javascript'
import { json } from '@codemirror/lang-json'
import { getNonce } from 'get-nonce'
import { forceLinting } from '@codemirror/lint'
import { useResolvedTheme } from '@/lib/theme'
import { createWorkerLanguageClient, type LanguageStatus, type WorkerLanguageClient } from '@/lib/worker-language/client'
import type { LanguageDeclaration, LanguageDefinition, LanguageProject } from '@/lib/worker-language/protocol'
import type { SourceProvenance } from '@/lib/worker-format'
import { fileLanguage } from '@/lib/worker'
import { languageExtensions } from './language'
import { useWorkerText } from './text'
import { workerHighlights } from './highlights'

export const setSourceProvenance = StateEffect.define<SourceProvenance | undefined>()
export const sourceProvenanceField = StateField.define<SourceProvenance | undefined>({
  create: () => undefined,
  update: (value, transaction) => {
    for (const effect of transaction.effects) if (effect.is(setSourceProvenance)) value = effect.value
    return value
  },
})
export const sourceProvenanceHistory = invertedEffects.of(transaction =>
  transaction.effects.some(effect => effect.is(setSourceProvenance))
    ? [setSourceProvenance.of(transaction.startState.field(sourceProvenanceField))] : [])

const theme = EditorView.theme({
  '&': { height: '100%', fontSize: '13px', backgroundColor: 'var(--color-surface)', color: 'var(--color-body)' },
  '.cm-scroller': { overflow: 'auto', fontFamily: 'var(--font-mono)', lineHeight: '1.75' },
  '.cm-content': { padding: '12px 0', caretColor: 'var(--color-title)' },
  '.cm-line': { padding: '0 16px 0 8px' },
  '.cm-gutters': { backgroundColor: 'var(--color-surface)', color: 'var(--color-helper)', border: 'none', paddingLeft: '8px' },
  '.cm-activeLine, .cm-activeLineGutter': { backgroundColor: 'var(--color-fill-weak)' },
  '&.cm-focused': { outline: 'none' },
  '&.cm-focused .cm-selectionBackground, .cm-selectionBackground, .cm-content ::selection': { backgroundColor: 'color-mix(in srgb, var(--color-info) 22%, transparent)' },
  '.cm-cursor': { borderLeftColor: 'var(--color-title)' },
  '.cm-panels, .cm-tooltip': { backgroundColor: 'var(--color-surface)', color: 'var(--color-body)', borderColor: 'var(--color-border)' },
  '.cm-tooltip-autocomplete > ul > li[aria-selected]': { backgroundColor: 'var(--color-fill-weak)', color: 'var(--color-title)' },
  '.cm-tooltip-hover, .cm-completionInfo': { borderRadius: '6px', border: '1px solid var(--color-border)', boxShadow: '0 4px 16px color-mix(in srgb, var(--color-title) 12%, transparent)', overflow: 'hidden' },
  '.cm-completionInfo': { padding: '0', maxWidth: 'min(600px, 85vw)', whiteSpace: 'normal' },
  '.worker-language-info': { maxWidth: 'min(600px, 85vw)', maxHeight: 'min(420px, 50vh)', overflow: 'auto', fontSize: '12px', color: 'var(--hl-fg)' },
  '.worker-language-signature': { margin: '0', padding: '10px 12px', fontFamily: 'var(--font-mono)', fontSize: '12px', lineHeight: '1.65', whiteSpace: 'pre', tabSize: '4' },
  '.worker-language-documentation': { padding: '10px 12px', borderTop: '1px solid var(--color-border-light)', fontFamily: 'var(--font-desc)', color: 'var(--color-description)', lineHeight: '1.6', whiteSpace: 'pre-wrap', overflowWrap: 'anywhere' },
  '.worker-language-open-source': { display: 'block', margin: '0 12px 8px', padding: '2px 4px', borderRadius: '4px', color: 'var(--color-info-fg)', textDecoration: 'underline', textUnderlineOffset: '2px', cursor: 'pointer' },
  '.worker-language-open-source:hover': { backgroundColor: 'var(--color-fill-weak)' },
})

// An app's packages are not installed in the browser, so the platform's type service would flag
// every import. Apps get highlighting only; the build is their type check.
const emptySource: LanguageProject = { files: [], dependencies: {} }
export function WorkerEditor({ projectKey, plain = false, hideLanguageStatus = false, suspended = false, availablePaths, source = emptySource, target, onNavigate, path, value, provenance, onChange, onSave, readOnly, label, onCursor }: {
  projectKey: string; plain?: boolean; hideLanguageStatus?: boolean; suspended?: boolean; availablePaths?: ReadonlySet<string>; source?: LanguageProject; target?: LanguageDefinition; onNavigate: (target: LanguageDefinition, declaration?: LanguageDeclaration) => void
  path: string; value: string; provenance?: SourceProvenance; onChange: (value: string, provenance: SourceProvenance | undefined) => void; onSave: () => void; readOnly: boolean; label: string
  onCursor?: (line: number, column: number) => void
}) {
  const host = React.useRef<HTMLDivElement>(null)
  const view = React.useRef<EditorView | null>(null)
  const states = React.useRef(new Map<string, EditorState>())
  const access = React.useRef(new Compartment())
  const appearance = React.useRef(new Compartment())
  const scheme = useResolvedTheme()
  const w = useWorkerText()
  const client = React.useRef<WorkerLanguageClient | null>(null)
  const [status, setStatus] = React.useState<LanguageStatus>('loading')
  const [attempt, setAttempt] = React.useState(0)
  const latest = React.useRef({ onChange, onSave, onCursor, onNavigate, value, provenance, readOnly, label, scheme, source, text: w })
  latest.current = { onChange, onSave, onCursor, onNavigate, value, provenance, readOnly, label, scheme, source, text: w }
  const stateKey = `${projectKey}/${path}`
  const previousSource = React.useRef(source)
  const files = React.useRef(availablePaths)
  files.current = availablePaths
  const hasFile = (name: string) => files.current?.has(name) ?? latest.current.source.files.some(file => file.path === name)

  React.useEffect(() => {
    if (plain) return
    setStatus('loading')
    try {
      const language = createWorkerLanguageClient(setStatus)
      client.current = language
      language.update(latest.current.source)
      return () => { language.dispose(); if (client.current === language) client.current = null }
    } catch { setStatus('failed') }
  }, [projectKey, attempt, plain])

  React.useEffect(() => {
    client.current?.update(source)
    for (const key of states.current.keys()) if (!hasFile(key.slice(projectKey.length + 1))) states.current.delete(key)
    const previous = previousSource.current
    previousSource.current = source
    // CodeMirror debounces active typing itself. Recheck immediately when another file/dependency changes.
    if (view.current && previous.files.find((file) => file.path === path)?.content === source.files.find((file) => file.path === path)?.content) forceLinting(view.current)
  }, [source.files, source.dependencies, projectKey, availablePaths])

  React.useEffect(() => { if (status === 'ready' && view.current) forceLinting(view.current) }, [status])

  React.useEffect(() => {
    if (!host.current || suspended) return
    const current = latest.current
    const lang = fileLanguage(path)
    const typed = !plain && (lang === 'typescript' || lang === 'javascript')
    const state = states.current.get(stateKey) ?? EditorState.create({
      doc: current.value,
      extensions: [
        sourceProvenanceField.init(() => current.provenance), sourceProvenanceHistory,
        lineNumbers(), highlightActiveLineGutter(), foldGutter(), history(), drawSelection(), indentOnInput(), bracketMatching(),
        closeBrackets(), ...(!typed ? [autocompletion()] : [languageExtensions(path, () => client.current, (target) => {
          if (!target.readOnly) { latest.current.onNavigate(target); return }
          const language = client.current
          const editor = view.current
          void language?.request('declaration', target.path).then((declaration) => {
            if (declaration && language === client.current && editor === view.current) latest.current.onNavigate(target, declaration)
          })
        }, () => latest.current.text)]), highlightActiveLine(), highlightSelectionMatches(),
        keymap.of([{ key: 'Mod-s', run: () => { latest.current.onSave(); return true } }, ...completionKeymap, ...closeBracketsKeymap, ...defaultKeymap, ...historyKeymap, ...searchKeymap, indentWithTab]),
        lang === 'json' ? json() : lang === 'typescript' || lang === 'javascript' ? javascript({ typescript: lang === 'typescript', jsx: /\.[jt]sx$/.test(path) }) : [],
        lang === 'text' ? [] : workerHighlights(lang), theme,
        access.current.of([EditorState.readOnly.of(current.readOnly), EditorView.editable.of(!current.readOnly)]),
        appearance.current.of(EditorView.theme({}, { dark: current.scheme === 'dark' })),
        EditorView.contentAttributes.of({ 'aria-label': current.label, 'data-testid': 'worker-code-editor', 'aria-multiline': 'true' }),
        EditorView.cspNonce.of(getNonce() ?? ''),
        EditorView.updateListener.of((update) => {
          if (update.docChanged || update.startState.field(sourceProvenanceField) !== update.state.field(sourceProvenanceField)) latest.current.onChange(update.state.doc.toString(), update.state.field(sourceProvenanceField))
          if (update.docChanged || update.selectionSet) {
            const pos = update.state.selection.main.head
            const line = update.state.doc.lineAt(pos)
            latest.current.onCursor?.(line.number, pos - line.from + 1)
          }
        }),
      ],
    })
    const editor = new EditorView({ state, parent: host.current })
    view.current = editor
    syncSource(editor, current.value, current.provenance)
    const pos = editor.state.selection.main.head
    const line = editor.state.doc.lineAt(pos)
    current.onCursor?.(line.number, pos - line.from + 1)
    return () => { if (hasFile(path)) states.current.set(stateKey, editor.state); editor.destroy(); view.current = null }
  }, [path, stateKey, suspended])

  React.useEffect(() => {
    const editor = view.current
    if (editor) syncSource(editor, value, provenance)
  }, [value, provenance, path])
  React.useEffect(() => {
    view.current?.dispatch({ effects: [access.current.reconfigure([EditorState.readOnly.of(readOnly), EditorView.editable.of(!readOnly)]), appearance.current.reconfigure(EditorView.theme({}, { dark: scheme === 'dark' }))] })
  }, [readOnly, scheme, path])
  React.useEffect(() => { if (view.current) forceLinting(view.current) }, [path])
  React.useEffect(() => {
    const editor = view.current
    if (!editor || target?.path !== path) return
    const from = Math.min(target.from, editor.state.doc.length)
    const to = Math.min(target.to, editor.state.doc.length)
    editor.dispatch({ selection: { anchor: from, head: to }, effects: EditorView.scrollIntoView(from, { y: 'center' }) })
    editor.focus()
  }, [target, path])
  return <div className="flex h-full min-h-0 min-w-0 flex-col overflow-hidden"><div ref={host} className="min-h-0 min-w-0 flex-1 overflow-hidden" />{!hideLanguageStatus && <div className="flex h-6 shrink-0 items-center gap-2 border-t border-border-light px-3 text-[10px] text-helper" data-testid="worker-language-status" role="status">{plain ? <span className="truncate" title={w.appTypes}>{w.appTypes}</span> : <><span>{status === 'loading' ? w.typesLoading : status === 'failed' ? w.typesFailed : w.typesReady}</span>{status === 'failed' ? <button className="text-info-fg hover:underline" onClick={() => setAttempt((attempt) => attempt + 1)}>{w.retry}</button> : <><span className="hidden truncate sm:inline" title={w.importNavigation}>{w.importNavigation}</span><span className="ml-auto truncate" title={w.typesBoundary}>{w.typesScope}</span></>}</>}</div>}</div>
}

function syncSource(editor: EditorView, value: string, provenance: SourceProvenance | undefined) {
  const changed = editor.state.doc.toString() !== value
  const provenanceChanged = editor.state.field(sourceProvenanceField) !== provenance
  if (changed || provenanceChanged) editor.dispatch({
    changes: changed ? { from: 0, to: editor.state.doc.length, insert: value } : undefined,
    effects: provenanceChanged ? setSourceProvenance.of(provenance) : undefined,
    annotations: isolateHistory.of('full'),
  })
}
