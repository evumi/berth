import * as React from 'react'
import { ChevronDown, WrapText } from 'lucide-react'
import type { Json } from '@/lib/config'
import { lineDiff, pretty } from '@/lib/config'
import { compactValue, countChanges, jsonPathDiff, type PathChange, type PathChangeKind } from '@/lib/json-diff'
import { cn } from '@/lib/utils'
import { useT } from '@/i18n'
import { CopyButton, Segmented } from './common'
import { CodeDiff, useWideDiff } from './code-diff'
import { InlineCode } from './code-block'
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from './ui/menu'

// "Differences" for two JSON documents: counts by kind, the line diff (split or stacked, wrap
// on or off), and the changed JSON paths beside it (below it on narrow screens).

const SHOWN_PATHS = 200

const TONE: Record<PathChangeKind, { dot: string; badge: string; sign: string }> = {
  added: { dot: 'bg-success', badge: 'bg-success-bg text-success-fg', sign: '+' },
  removed: { dot: 'bg-danger', badge: 'bg-danger-bg text-danger-fg', sign: '−' },
  changed: { dot: 'bg-warning', badge: 'bg-warning-bg text-warning-fg', sign: '~' },
}

export function JsonDiffView({
  before,
  after,
  beforeLabel,
  afterLabel,
  testId,
  className,
}: {
  before: Json
  after: Json
  beforeLabel: React.ReactNode
  afterLabel: React.ReactNode
  /** Goes on the line diff (CodeDiff); the paths list gets `${testId}-paths`. */
  testId?: string
  className?: string
}) {
  const t = useT()
  const wide = useWideDiff()
  const [layout, setLayout] = React.useState<'split' | 'stacked'>('split')
  const [wrap, setWrap] = React.useState(false)
  const a = React.useMemo(() => pretty(before), [before])
  const b = React.useMemo(() => pretty(after), [after])
  const changes = React.useMemo(() => jsonPathDiff(before, after), [before, after])
  const counts = countChanges(changes)
  const patch = React.useMemo(() => ['--- before', '+++ after', ...lineDiff(a, b).map((l) => l.op + l.text)].join('\n'), [a, b])

  return (
    <section className={cn('flex min-w-0 flex-col gap-2.5 rounded-lg bg-[var(--hl-panel)] p-2 sm:p-2.5', className)} aria-label={t.editor.differences}>
      <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1.5 pl-1.5">
        <h3 className="text-sm font-semibold text-title">{t.editor.differences}</h3>
        <div className="flex flex-wrap gap-1.5" data-testid={testId ? `${testId}-summary` : undefined}>
          {counts.added > 0 && <Count kind="added">{t.editor.diffAdded(counts.added)}</Count>}
          {counts.removed > 0 && <Count kind="removed">{t.editor.diffRemoved(counts.removed)}</Count>}
          {counts.changed > 0 && <Count kind="changed">{t.editor.diffChanged(counts.changed)}</Count>}
          {changes.length === 0 && <span className="font-desc text-sm text-description">{t.editor.noDifferences}</span>}
        </div>
        <div className="ml-auto flex items-center gap-1">
          {wide && (
            <Segmented<'split' | 'stacked'>
              size="sm"
              value={layout}
              onChange={setLayout}
              aria-label={t.editor.layout}
              options={[
                { value: 'split', label: t.editor.split },
                { value: 'stacked', label: t.editor.stacked },
              ]}
            />
          )}
          <button
            type="button"
            aria-pressed={wrap}
            onClick={() => setWrap((w) => !w)}
            className={cn(
              'inline-flex h-8 items-center gap-1.5 rounded-full px-2.5 text-sm font-medium transition-colors duration-100 [&_svg]:size-4',
              wrap ? 'bg-fill-medium text-title' : 'text-description hover:bg-tertiary-hover hover:text-title',
            )}
          >
            <WrapText aria-hidden />
            {t.editor.wrap}
          </button>
          <CopyButton value={patch} ariaLabel={t.editor.copyDiff} />
        </div>
      </div>
      <div className="grid min-w-0 gap-2.5 lg:grid-cols-[minmax(0,1fr)_16rem]">
        <CodeDiff before={a} after={b} layout={layout} wrap={wrap} beforeLabel={beforeLabel} afterLabel={afterLabel} testId={testId} />
        <ChangedPaths changes={changes} testId={testId ? `${testId}-paths` : undefined} />
      </div>
    </section>
  )
}

function Count({ kind, children }: { kind: PathChangeKind; children: React.ReactNode }) {
  return <span className={cn('inline-flex h-6 items-center rounded-full px-2.5 text-xs font-medium tabular-nums', TONE[kind].badge)}>{children}</span>
}

function ChangedPaths({ changes, testId }: { changes: PathChange[]; testId?: string }) {
  const t = useT()
  const [open, setOpen] = React.useState(true)
  if (changes.length === 0) return null
  const shown = changes.slice(0, SHOWN_PATHS)
  return (
    <Collapsible open={open} onOpenChange={setOpen} className="flex min-w-0 flex-col self-start rounded-lg bg-[var(--hl-panel)] lg:max-h-[50vh]">
      <CollapsibleTrigger className="flex items-center justify-between gap-2 rounded-lg px-3 py-2.5 text-left text-xs font-semibold uppercase tracking-wide text-description hover:text-title">
        <span>
          {t.editor.changedPaths} <span className="tabular-nums">{changes.length}</span>
        </span>
        <ChevronDown className={cn('size-4 shrink-0 transition-transform duration-150', !open && '-rotate-90')} aria-hidden />
      </CollapsibleTrigger>
      <CollapsibleContent className="min-h-0 overflow-y-auto scrollbar-thin">
        <ul className="flex flex-col gap-0.5 px-1.5 pb-2" data-testid={testId}>
          {shown.map((c) => (
            <li key={c.kind + c.pointer} className="flex min-w-0 gap-2 rounded-sm px-1.5 py-1.5" data-kind={c.kind}>
              <span aria-hidden className={cn('mt-[7px] size-1.5 shrink-0 rounded-full', TONE[c.kind].dot)} />
              <div className="flex min-w-0 flex-1 flex-col gap-0.5">
                <div className="flex min-w-0 items-start gap-2">
                  <code className="min-w-0 flex-1 font-mono text-[13px] leading-5 text-title [overflow-wrap:anywhere]">
                    <span className="sr-only">{t.editor.kind[c.kind]} </span>
                    {c.segments.length === 0 ? (
                      <span className="font-desc">{t.editor.rootPath}</span>
                    ) : (
                      c.segments.map((s, i) => (
                        <React.Fragment key={i}>
                          <span className="text-helper">/</span>
                          <span>{s}</span>
                        </React.Fragment>
                      ))
                    )}
                  </code>
                  <span aria-hidden className="shrink-0 font-mono text-xs leading-5 text-helper">
                    {TONE[c.kind].sign}
                  </span>
                </div>
                <div
                  className="line-clamp-2 min-w-0 font-mono text-xs leading-[18px] text-description [overflow-wrap:anywhere]"
                  title={c.kind === 'changed' ? `${compactValue(c.before, 400)} → ${compactValue(c.after, 400)}` : compactValue(c.kind === 'added' ? c.after : c.before, 400)}
                >
                  {c.kind === 'changed' ? (
                    <>
                      <InlineCode code={compactValue(c.before, 28)} language="json" /> <span className="text-helper">→</span> <InlineCode code={compactValue(c.after, 28)} language="json" />
                    </>
                  ) : (
                    <InlineCode code={compactValue(c.kind === 'added' ? c.after : c.before)} language="json" />
                  )}
                </div>
              </div>
            </li>
          ))}
          {changes.length > shown.length && <li className="px-3 py-1 font-desc text-xs text-description">{t.editor.more(changes.length - shown.length)}</li>}
        </ul>
      </CollapsibleContent>
    </Collapsible>
  )
}
