import * as React from 'react'
import { CircleX, TriangleAlert } from 'lucide-react'
import { cn } from '@/lib/utils'
import { useT } from '@/i18n'
import * as edits from '@/lib/code-edit'
import { tokenizeEnv } from '@/lib/dotenv'
import { useEngine, type EngineLang, type Tok } from '@/lib/highlight'

// A small code editor: a transparent <textarea> (the real input: caret, selection, IME, undo,
// mobile keyboards, accessibility) laid exactly over a highlighted copy of its text. Only the
// lines in view are rendered, so long documents stay cheap. Highlighting comes from the
// Highlights WebAssembly engine, loaded on first use; until then the text renders plain.

export type CodeLanguage = 'json' | 'yaml' | 'shell' | 'dotenv' | 'plain'

export interface EditorMarker {
  /** 1-based line. */
  line: number
  message: string
  tone?: 'error' | 'warning'
}

export interface CodeEditorProps {
  value: string
  onChange?: (value: string) => void
  language?: CodeLanguage
  readOnly?: boolean
  id?: string
  'aria-label'?: string
  'aria-labelledby'?: string
  'aria-describedby'?: string
  placeholder?: string
  /** Visible height grows with the text between these line counts, then scrolls inside. */
  minLines?: number
  maxLines?: number
  markers?: EditorMarker[]
  /** Marks the whole field invalid (an error shown elsewhere, e.g. from the server). */
  invalid?: boolean
  /** List the markers' messages under the text (default true). */
  showMarkerList?: boolean
  /** Pair brackets and quotes as you type (default: on for JSON). */
  autoClose?: boolean
  autoFocus?: boolean
  className?: string
  testId?: string
  /** Extra textarea attributes (password-manager opt-outs and the like). */
  inputProps?: React.TextareaHTMLAttributes<HTMLTextAreaElement> & { [k: `data-${string}`]: string | undefined }
  /** Optional header row: a coloured dot, a title, a file name, and actions on the right. */
  title?: React.ReactNode
  filename?: string
  dot?: PanelDot
  headerActions?: React.ReactNode
}

export type PanelDot = 'neutral' | 'added' | 'removed' | 'changed'

const DOT: Record<PanelDot, string> = {
  neutral: 'bg-fill-strong',
  added: 'bg-success',
  removed: 'bg-danger',
  changed: 'bg-warning',
}

/** The header row the editor panel and code blocks share: "● Title  file.json ……… actions". */
export function PanelHeader({
  title,
  filename,
  dot,
  actions,
  className,
}: {
  title?: React.ReactNode
  filename?: string
  dot?: PanelDot
  actions?: React.ReactNode
  className?: string
}) {
  return (
    <div className={cn('flex min-h-10 min-w-0 items-center gap-2 py-1.5 pl-3.5 pr-1.5', className)}>
      <div className="flex min-w-0 flex-1 items-baseline gap-2">
        {dot && <span aria-hidden className={cn('size-2 shrink-0 translate-y-[-1px] self-center rounded-full', DOT[dot])} />}
        {title && <span className="shrink-0 text-sm font-semibold text-title">{title}</span>}
        {filename && <span className="min-w-0 truncate font-mono text-xs text-description">{filename}</span>}
      </div>
      {actions && <div className="flex shrink-0 items-center gap-0.5">{actions}</div>}
    </div>
  )
}

const LH = 22 // line height, px (~1.7 at 13px)
const PAD = 12 // top/bottom and left padding, px
const OVERSCAN = 8
const ENGINE: Partial<Record<CodeLanguage, EngineLang>> = { json: 'json', yaml: 'yaml', shell: 'bash' }
const ENV_COLOR: Record<string, string> = {
  comment: 'var(--hl-comment)',
  keyword: 'var(--hl-keyword)',
  key: 'var(--hl-key)',
  punct: 'var(--hl-punct)',
  string: 'var(--hl-string)',
  escape: 'var(--hl-escape)',
  value: 'var(--hl-value)',
  masked: 'var(--hl-masked)',
}

// Shared by the textarea and the highlighted layer: any difference misaligns the caret.
const textCls = 'font-mono text-[13px] leading-[22px] [font-variant-ligatures:none] [tab-size:2] whitespace-pre'
const INDENT = 2 // columns per indent guide (tab-size 2)

/** Leading whitespace in columns (a tab reaches the next multiple of 2), or -1 for a blank line. */
function indentOf(line: string): number {
  let col = 0
  for (const ch of line) {
    if (ch === ' ') col++
    else if (ch === '\t') col += INDENT - (col % INDENT)
    else return col
  }
  return -1
}

/** Indent guides for line i: a blank line takes the smaller indent of its neighbours (as editors do). */
function guidesAt(lines: string[], i: number): number {
  let ind = indentOf(lines[i] ?? '')
  if (ind < 0) {
    const near = (step: number) => {
      for (let j = i + step, k = 0; j >= 0 && j < lines.length && k < 200; j += step, k++) {
        const v = indentOf(lines[j]!)
        if (v >= 0) return v
      }
      return 0
    }
    ind = Math.min(near(-1), near(1))
  }
  return Math.floor(ind / INDENT)
}

/** Line tokens for the visible range: the engine's incremental tokenizer, the .env tokenizer, or plain. */
function useLineTokens(language: CodeLanguage, value: string, lines: string[]): (i: number) => Tok[] {
  const lang = ENGINE[language]
  const engine = useEngine(!!lang)
  const live = React.useRef<{ lang: EngineLang; doc: InstanceType<NonNullable<typeof engine>['Live']> } | null>(null)
  // Dispose and forget: a remount (StrictMode does one) builds a fresh tokenizer on its next render.
  React.useEffect(
    () => () => {
      live.current?.doc.dispose()
      live.current = null
    },
    [],
  )
  const env = React.useMemo(() => (language === 'dotenv' ? tokenizeEnv(value) : null), [language, value])
  if (env) return (i) => (env[i] ?? []).map((t) => ({ text: t.text, color: t.kind ? ENV_COLOR[t.kind] : undefined, italic: t.kind === 'comment' || t.kind === 'masked' || undefined }))
  if (engine && lang) {
    if (!live.current || live.current.lang !== lang) {
      live.current?.doc.dispose()
      live.current = { lang, doc: new engine.Live(lang, value) }
    }
    // Idempotent: syncing the same text twice is a no-op, so a repeated render is harmless.
    live.current.doc.sync(value)
    const doc = live.current.doc
    return (i) => doc.line(i)
  }
  return (i) => [{ text: lines[i] ?? '' }]
}

export const CodeEditor = React.forwardRef<HTMLTextAreaElement, CodeEditorProps>(function CodeEditor(
  {
    value,
    onChange,
    language = 'plain',
    readOnly = false,
    id,
    placeholder,
    minLines = 6,
    maxLines = 24,
    markers,
    invalid,
    showMarkerList = true,
    autoClose = language === 'json',
    autoFocus,
    className,
    testId,
    inputProps,
    title,
    filename,
    dot,
    headerActions,
    ...aria
  },
  fwd,
) {
  const t = useT()
  const uid = React.useId()
  const ta = React.useRef<HTMLTextAreaElement | null>(null)
  const layer = React.useRef<HTMLDivElement>(null)
  const bands = React.useRef<HTMLDivElement>(null)
  const gutter = React.useRef<HTMLDivElement>(null)
  const released = React.useRef(false)
  const [top, setTop] = React.useState(0)
  const [caretLine, setCaretLine] = React.useState(-1)
  const [focused, setFocused] = React.useState(false)

  const lines = React.useMemo(() => value.split('\n'), [value])
  const n = lines.length
  const tokens = useLineTokens(language, value, lines)
  const shown = Math.min(Math.max(n, minLines), maxLines)
  const height = shown * LH + PAD * 2 + 8 // + room for a horizontal scrollbar
  const first = Math.max(0, Math.floor((top - PAD) / LH) - OVERSCAN)
  const last = Math.min(n, Math.ceil((top + height) / LH) + OVERSCAN)
  const digits = Math.max(2, String(n).length)

  const byLine = React.useMemo(() => {
    const m = new Map<number, EditorMarker>()
    for (const mk of markers ?? []) if (!m.has(mk.line) || mk.tone !== 'warning') m.set(mk.line, mk)
    return m
  }, [markers])
  const hasError = !!invalid || (markers ?? []).some((m) => m.tone !== 'warning')

  const setRef = (el: HTMLTextAreaElement | null) => {
    ta.current = el
    if (typeof fwd === 'function') fwd(el)
    else if (fwd) fwd.current = el
  }

  // Keep the overlay glued to the textarea's scroll position without waiting for a render.
  const sync = (el: HTMLTextAreaElement) => {
    const y = el.scrollTop
    const x = el.scrollLeft
    if (layer.current) layer.current.style.transform = `translate(${-x}px, ${-y}px)`
    if (bands.current) bands.current.style.transform = `translateY(${-y}px)`
    if (gutter.current) gutter.current.style.transform = `translateY(${-y}px)`
    setTop(y)
  }
  React.useLayoutEffect(() => {
    if (ta.current) sync(ta.current)
  }, [value])

  const updateCaret = () => {
    const el = ta.current
    if (!el) return
    setCaretLine(edits.lineAt(el.value, el.selectionStart) - 1)
  }

  function apply(el: HTMLTextAreaElement, ed: edits.TextEdit) {
    el.setSelectionRange(ed.start, ed.end)
    let ok = false
    try {
      // execCommand keeps the edit on the browser's undo stack (Ctrl+Z works).
      if (ed.text) ok = document.execCommand('insertText', false, ed.text)
      else ok = ed.start === ed.end || document.execCommand('delete')
    } catch {
      ok = false
    }
    if (!ok) {
      el.setRangeText(ed.text, ed.start, ed.end)
      onChange?.(el.value)
    }
    el.setSelectionRange(ed.selStart, ed.selEnd)
    updateCaret()
  }

  function onKeyDown(e: React.KeyboardEvent<HTMLTextAreaElement>) {
    inputProps?.onKeyDown?.(e)
    const el = e.currentTarget
    if (e.key === 'Escape') {
      // Esc hands Tab back to the page (WCAG 2.1.2): the next Tab moves focus on. Checked before
      // defaultPrevented: a dialog's Esc guard (ui/dialog.tsx) prevents this very event.
      released.current = true
      el.dataset.codeEditor = 'released'
      return
    }
    if (e.defaultPrevented || readOnly || e.nativeEvent.isComposing) return
    const { selectionStart: s, selectionEnd: end } = el
    const v = el.value
    if (e.key === 'Tab' && !e.ctrlKey && !e.altKey && !e.metaKey) {
      if (released.current) return
      e.preventDefault()
      const ed = e.shiftKey ? edits.outdent(v, s, end) : edits.indent(v, s, end)
      if (ed) apply(el, ed)
      return
    }
    if (released.current) {
      released.current = false
      el.dataset.codeEditor = 'capture'
    }
    if (e.ctrlKey || e.metaKey || e.altKey) return
    let ed: edits.TextEdit | null = null
    if (e.key === 'Enter') ed = edits.newline(v, s, end, language)
    else if (autoClose && e.key === 'Backspace') ed = edits.deletePair(v, s, end)
    else if (autoClose && e.key.length === 1 && '{["}]'.includes(e.key)) ed = edits.autoClose(v, s, end, e.key)
    if (ed) {
      e.preventDefault()
      apply(el, ed)
    }
  }

  const goTo = (line: number) => {
    const el = ta.current
    if (!el) return
    let off = 0
    for (let i = 0; i < line - 1 && i < n; i++) off += lines[i]!.length + 1
    el.focus()
    el.setSelectionRange(off, off)
    el.scrollTop = Math.max(0, (line - 1) * LH - height / 2)
    sync(el)
    updateCaret()
  }

  const hintId = `${uid}-hint`
  const listId = `${uid}-markers`
  const listed = (markers ?? []).slice().sort((a, b) => a.line - b.line)
  const describedBy = [aria['aria-describedby'], readOnly ? undefined : hintId, showMarkerList && listed.length ? listId : undefined]
    .filter(Boolean)
    .join(' ')

  const rows: React.ReactNode[] = []
  const nums: React.ReactNode[] = []
  const marks: React.ReactNode[] = []
  for (let i = first; i < last; i++) {
    const y = PAD + i * LH
    const mk = byLine.get(i + 1)
    const guides: React.ReactNode[] = []
    for (let k = 0, g = guidesAt(lines, i); k < g; k++)
      guides.push(<span key={`g${k}`} className="absolute inset-y-0 w-px bg-[var(--hl-guide)]" style={{ left: `calc(${PAD}px + ${k * INDENT}ch)` }} />)
    rows.push(
      <div key={i} className="absolute left-0" style={{ top: y, height: LH, paddingLeft: PAD }}>
        {guides}
        {tokens(i).map((tk, j) => (
          <span key={j} style={{ color: tk.color ?? 'var(--hl-fg)', fontStyle: tk.italic ? 'italic' : undefined, fontWeight: tk.bold ? 600 : undefined }}>
            {tk.text}
          </span>
        ))}
      </div>,
    )
    nums.push(
      <div
        key={i}
        className={cn(
          'absolute inset-x-0 pr-1 text-right',
          mk && (mk.tone === 'warning' ? 'text-warning-fg' : 'font-semibold text-danger-fg'),
          !mk && focused && i === caretLine && 'text-[var(--hl-gutter-active)]',
        )}
        style={{ top: y }}
        title={mk?.message}
      >
        {mk && <span className={cn('absolute inset-y-0.5 left-0 w-[3px] rounded-r-full', mk.tone === 'warning' ? 'bg-warning' : 'bg-danger')} />}
        {i + 1}
      </div>,
    )
    if (mk) marks.push(<div key={`m${i}`} className={cn('absolute inset-x-0', mk.tone === 'warning' ? 'bg-warning-bg/60' : 'bg-[var(--hl-error-line)]')} style={{ top: y, height: LH }} />)
  }

  return (
    <div
      className={cn(
        // Borderless panel. Focus is a hairline ring (the caret line shows where you are); an
        // error is a quiet danger ring, kept while focused.
        'flex min-w-0 flex-col overflow-hidden rounded-lg bg-[var(--hl-panel)] transition-shadow duration-100',
        hasError
          ? 'shadow-[inset_0_0_0_1px_var(--danger-border)]'
          : 'focus-within:shadow-[inset_0_0_0_1px_var(--border-light)]',
        className,
      )}
      data-code-language={language}
    >
      {(title || filename || headerActions) && <PanelHeader title={title} filename={filename} dot={dot} actions={headerActions} className="-mb-1.5" />}
      <div className="relative flex min-w-0" style={{ height }}>
        <div aria-hidden className={cn('relative shrink-0 select-none overflow-hidden text-[var(--hl-gutter)] tabular-nums', textCls)} style={{ width: `calc(${digits}ch + 20px)` }}>
          <div ref={gutter} className="absolute inset-0 will-change-transform">
            {nums}
          </div>
        </div>
        <div className="relative min-w-0 flex-1">
          <div aria-hidden className="pointer-events-none absolute inset-0 overflow-hidden">
            <div ref={bands} className="absolute inset-0 will-change-transform">
              {focused && caretLine >= 0 && !byLine.has(caretLine + 1) && (
                <div className="absolute inset-x-0 bg-[var(--hl-active-line)]" style={{ top: PAD + caretLine * LH, height: LH }} />
              )}
              {marks}
            </div>
            <div ref={layer} className={cn('absolute inset-0 will-change-transform', textCls)}>
              {value === '' && placeholder ? (
                <div className="absolute left-0 text-helper" style={{ top: PAD, paddingLeft: PAD }}>
                  {placeholder}
                </div>
              ) : (
                rows
              )}
            </div>
          </div>
          <textarea
            {...inputProps}
            ref={setRef}
            id={id}
            aria-label={aria['aria-label']}
            aria-labelledby={aria['aria-labelledby']}
            aria-describedby={describedBy || undefined}
            aria-invalid={hasError || undefined}
            aria-multiline
            data-testid={testId}
            data-code-editor={readOnly ? 'released' : 'capture'}
            value={value}
            readOnly={readOnly}
            autoFocus={autoFocus}
            spellCheck={false}
            autoCapitalize="off"
            autoComplete="off"
            autoCorrect="off"
            wrap="off"
            onChange={(e) => onChange?.(e.target.value)}
            onScroll={(e) => sync(e.currentTarget)}
            onKeyDown={onKeyDown}
            onSelect={updateCaret}
            onFocus={(e) => {
              setFocused(true)
              updateCaret()
              inputProps?.onFocus?.(e)
            }}
            onBlur={(e) => {
              setFocused(false)
              released.current = false
              if (!readOnly) e.currentTarget.dataset.codeEditor = 'capture'
              inputProps?.onBlur?.(e)
            }}
            className={cn(
              'absolute inset-0 block size-full resize-none overflow-auto bg-transparent pb-3 pr-4 text-transparent caret-[var(--hl-fg)] outline-none scrollbar-thin [-webkit-text-fill-color:transparent] selection:bg-[var(--hl-selection)] focus-visible:shadow-none',
              textCls,
            )}
            style={{ paddingTop: PAD, paddingLeft: PAD }}
          />
        </div>
      </div>
      {!readOnly && (
        <p id={hintId} className="sr-only">
          {t.editor.keyboardHint}
        </p>
      )}
      {showMarkerList && listed.length > 0 && (
        <ul id={listId} className="flex flex-col gap-0.5 border-t border-border-light px-2 py-1.5" data-testid={testId ? `${testId}-markers` : undefined}>
          {listed.slice(0, 5).map((m, i) => (
            <li key={i} className="min-w-0">
              <button
                type="button"
                onClick={() => goTo(m.line)}
                className={cn(
                  'flex w-full min-w-0 items-start gap-1.5 rounded-xs px-1 py-0.5 text-left font-desc text-xs hover:bg-fill',
                  m.tone === 'warning' ? 'text-warning-fg' : 'text-danger-fg',
                )}
              >
                {m.tone === 'warning' ? <TriangleAlert className="mt-px size-3.5 shrink-0" aria-hidden /> : <CircleX className="mt-px size-3.5 shrink-0" aria-hidden />}
                <span className="shrink-0 font-medium tabular-nums">{t.editor.line(m.line)}</span>
                <span className="min-w-0 [overflow-wrap:anywhere]">{m.message}</span>
              </button>
            </li>
          ))}
          {listed.length > 5 && <li className="px-1 font-desc text-xs text-description">{t.editor.more(listed.length - 5)}</li>}
        </ul>
      )}
    </div>
  )
})
