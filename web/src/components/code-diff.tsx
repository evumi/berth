import * as React from 'react'
import { CatchBoundary } from '@tanstack/react-router'
import { ArrowRight, ArrowRightLeft } from 'lucide-react'
import { foldDiff, lineDiff, type DiffLine } from '@/lib/config'
import { cn } from '@/lib/utils'
import { useT } from '@/i18n'
import { loadEngine } from '@/lib/highlight'
import type { EngineLang } from '@/lib/highlight/types'

// Before/after view of a text document: side by side or stacked (unified); always stacked on phones.
// The rendering comes from @pierre/diffs in a lazy chunk; until it arrives (or if it fails) a
// plain unified diff shows the same lines.

const Impl = React.lazy(async () => {
  // The engine first: the diff's highlighter calls into it synchronously.
  const [, m] = await Promise.all([loadEngine(), import('./code-diff-impl')])
  await m.prepare()
  return m
})

export function useMedia(query: string): boolean {
  return React.useSyncExternalStore(
    (f) => {
      const m = matchMedia(query)
      m.addEventListener('change', f)
      return () => m.removeEventListener('change', f)
    },
    () => matchMedia(query).matches,
    () => true,
  )
}

/** Split needs room: below md the diff always stacks. */
export const useWideDiff = () => useMedia('(min-width: 768px)')

export function CodeDiff({
  before,
  after,
  language = 'json',
  layout = 'split',
  wrap = false,
  beforeLabel,
  afterLabel,
  testId,
  className,
}: {
  before: string
  after: string
  language?: EngineLang | 'text'
  /** 'stacked' is the unified view; phones always get it. */
  layout?: 'split' | 'stacked'
  wrap?: boolean
  /** With either label, a header row: "before → after   -N +M". */
  beforeLabel?: React.ReactNode
  afterLabel?: React.ReactNode
  testId?: string
  className?: string
}) {
  const wide = useWideDiff()
  const lines = React.useMemo(() => lineDiff(before, after), [before, after])
  const shown = wide && layout === 'split' ? 'split' : 'unified'
  const plain = <PlainDiff lines={lines} wrap={wrap} />
  let del = 0
  let add = 0
  for (const l of lines) {
    if (l.op === '-') del++
    else if (l.op === '+') add++
  }
  return (
    <div data-testid={testId} data-layout={shown} className={cn('flex min-w-0 flex-col overflow-hidden rounded-lg bg-[var(--hl-bg)] shadow-[var(--shadow-default)]', className)}>
      {(beforeLabel || afterLabel) && (
        <div className="flex min-w-0 items-center gap-2 px-3.5 py-2.5 text-sm">
          <ArrowRightLeft className="size-4 shrink-0 text-info" aria-hidden />
          <span className="min-w-0 truncate text-description">{beforeLabel}</span>
          <ArrowRight className="size-3.5 shrink-0 text-title" aria-hidden />
          <span className="sr-only">→</span>
          <span className="min-w-0 truncate font-medium text-title">{afterLabel}</span>
          <span className="ml-auto flex shrink-0 gap-2 font-mono text-xs tabular-nums" data-testid={testId ? `${testId}-counts` : undefined}>
            <span className="text-danger-fg">-{del}</span>
            <span className="text-success-fg">+{add}</span>
          </span>
        </div>
      )}
      <div className="max-h-[50vh] min-w-0 overflow-auto scrollbar-thin">
        {/* If the diff chunk fails to load or render, the plain diff stays. */}
        <CatchBoundary getResetKey={() => before + '\u0000' + after} errorComponent={() => plain} onCatch={(e) => console.warn('diff view unavailable', e)}>
          <React.Suspense fallback={plain}>
            <Impl before={before} after={after} language={language} layout={shown} wrap={wrap} />
          </React.Suspense>
        </CatchBoundary>
      </div>
    </div>
  )
}

function PlainDiff({ lines, wrap }: { lines: DiffLine[]; wrap: boolean }) {
  const t = useT()
  const rows = React.useMemo(() => foldDiff(lines), [lines])
  return (
    <table className="w-full border-collapse font-mono text-[13px] leading-[22px]">
      <tbody>
        {rows.map((r, i) =>
          r.op === 'skip' ? (
            <tr key={i} className="bg-fill-weak text-description">
              <td colSpan={3} className="px-3 py-0.5 font-desc text-xs">
                {t.editor.diffUnchanged(r.count)}
              </td>
            </tr>
          ) : (
            <tr key={i} className={cn(r.op === '+' && 'bg-success-bg', r.op === '-' && 'bg-danger-bg')}>
              <td className="w-8 select-none px-1.5 text-right align-top text-helper tabular-nums">{r.a ?? ''}</td>
              <td className="w-8 select-none px-1.5 text-right align-top text-helper tabular-nums">{r.b ?? ''}</td>
              <td className={cn('px-2 align-top text-title', wrap ? 'whitespace-pre-wrap break-all' : 'whitespace-pre')}>
                <span className={cn('mr-1 select-none', r.op === '+' ? 'text-success-fg' : r.op === '-' ? 'text-danger-fg' : 'text-helper')}>{r.op}</span>
                {r.text}
              </td>
            </tr>
          ),
        )}
      </tbody>
    </table>
  )
}
