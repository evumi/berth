import * as React from 'react'
import { cn } from '@/lib/utils'
import { useEngine, type EngineLang, type Tok } from '@/lib/highlight'
import { CopyButton } from './common'

// Read-only code for examples and commands. Highlighted by the same lazy Highlights engine as the
// editor; until it has loaded (or if it fails) the text shows plain, so nothing jumps but colour.

export type CodeBlockLanguage = EngineLang | 'text'

export interface CodeBlockProps {
  code: string
  language?: CodeBlockLanguage
  /** Left side of the header: a language or file label (mono). */
  label?: React.ReactNode
  /** Header slot before the copy button: a switcher between examples, say. Replaces `label`. */
  tabs?: React.ReactNode
  /** Copy button in the header (default true). */
  copy?: boolean
  copyLabel?: string
  /** Something between the header and the code (a short note). */
  note?: React.ReactNode
  /** Soft-wrap long lines (one-line commands) instead of scrolling sideways. */
  wrap?: boolean
  /** 'terminal': the always-dark ground of commands meant for a shell. */
  tone?: 'panel' | 'terminal'
  className?: string
  /** Classes for the scrolling <pre> (a max height, say). */
  preClassName?: string
  testId?: string
}

/** Highlighted lines of `code`, or null while the engine loads (and for plain text). */
export function useHighlighted(code: string, language: CodeBlockLanguage): Tok[][] | null {
  const lang = language === 'text' ? undefined : language
  const engine = useEngine(!!lang)
  return React.useMemo(() => {
    if (!engine || !lang) return null
    try {
      return engine.tokenize(lang, code)
    } catch (e) {
      console.warn('code highlighting failed', e)
      return null
    }
  }, [engine, lang, code])
}

/** The <pre> body: highlighted spans with real newlines between lines (copying a selection works). */
export function CodeLines({ code, lines }: { code: string; lines: Tok[][] | null }) {
  if (!lines) return <>{code}</>
  return (
    <>
      {lines.map((line, i) => (
        <React.Fragment key={i}>
          {i > 0 && '\n'}
          {line.map((tk, j) => (
            <span key={j} style={{ color: tk.color, fontStyle: tk.italic ? 'italic' : undefined, fontWeight: tk.bold ? 600 : undefined }}>
              {tk.text}
            </span>
          ))}
        </React.Fragment>
      ))}
    </>
  )
}

/** Inline code uses the same tokenizer and inert text nodes as full code blocks. */
export function InlineCode({ code, language, className }: { code: string; language: CodeBlockLanguage; className?: string }) {
  const lines = useHighlighted(code, language)
  return <code className={className} data-code-inline={language}><CodeLines code={code} lines={lines} /></code>
}

export function CodeBlock({
  code,
  language = 'text',
  label,
  tabs,
  copy = true,
  copyLabel,
  note,
  wrap,
  tone = 'panel',
  className,
  preClassName,
  testId,
}: CodeBlockProps) {
  const lines = useHighlighted(code, language)
  const terminal = tone === 'terminal'
  const header = !!(label || tabs || copy)
  return (
    <div
      // A terminal block is a dark island: its own theme re-resolves the colour tokens inside.
      data-theme={terminal ? 'dark' : undefined}
      data-code-block={language}
      className={cn('min-w-0 overflow-hidden rounded-lg', terminal ? 'bg-term-bg text-term-fg' : 'bg-[var(--hl-panel)]', className)}
    >
      {header && (
        <div className="flex min-h-10 min-w-0 items-center justify-between gap-2 py-1 pl-1 pr-1">
          {tabs ? (
            <div className="min-w-0 overflow-x-auto scrollbar-none">{tabs}</div>
          ) : (
            <span className={cn('flex min-w-0 items-center gap-1.5 truncate pl-2.5 font-mono text-xs [&_svg]:size-3.5', terminal ? 'text-term-muted' : 'text-description')}>{label}</span>
          )}
          {copy && <CopyButton value={code} label={copyLabel} className="shrink-0" />}
        </div>
      )}
      {typeof note === 'string' ? (
        <p className={cn('px-3.5 pb-2 font-desc text-sm leading-relaxed', terminal ? 'text-term-muted' : 'text-description')}>
          {note}
        </p>
      ) : (
        note
      )}
      <pre
        data-testid={testId}
        className={cn(
          'overflow-x-auto px-3.5 font-mono text-[13px] leading-[22px] [font-variant-ligatures:none] [tab-size:2] scrollbar-thin',
          header ? 'pb-3 pt-0.5' : 'py-3',
          wrap ? 'whitespace-pre-wrap break-all' : 'whitespace-pre',
          lines ? 'text-[var(--hl-fg)]' : terminal ? 'text-term-fg' : 'text-title',
          preClassName,
        )}
      >
        <code>
          <CodeLines code={code} lines={lines} />
        </code>
      </pre>
    </div>
  )
}
