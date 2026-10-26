import * as React from 'react'
import { foldDiff, lineDiff } from '@/lib/config'
import { cn } from '@/lib/utils'
import { useT } from '@/i18n'
import { loadEngine } from '@/lib/highlight'

// Before/after view of a text document: side by side from md up, stacked (unified) on phones.
// The rendering comes from @pierre/diffs in a lazy chunk; until it arrives (or if it fails) a
// plain unified diff shows the same lines.

const Impl = React.lazy(async () => {
  // The engine first: the diff's highlighter calls into it synchronously.
  const [, m] = await Promise.all([loadEngine(), import('./code-diff-impl')])
  await m.prepare()
  return m
})

function useMedia(query: string): boolean {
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

class Fallback extends React.Component<{ fallback: React.ReactNode; children: React.ReactNode }, { failed: boolean }> {
  state = { failed: false }
  static getDerivedStateFromError() {
    return { failed: true }
  }
  componentDidCatch(e: unknown) {
    console.warn('diff view unavailable', e)
  }
  render() {
    return this.state.failed ? this.props.fallback : this.props.children
  }
}

export function CodeDiff({
  before,
  after,
  language = 'json',
  testId,
  className,
}: {
  before: string
  after: string
  language?: 'json' | 'yaml' | 'bash' | 'text'
  testId?: string
  className?: string
}) {
  const wide = useMedia('(min-width: 768px)')
  const plain = <PlainDiff before={before} after={after} />
  return (
    <div
      data-testid={testId}
      data-layout={wide ? 'split' : 'unified'}
      className={cn('max-h-[50vh] min-w-0 overflow-auto rounded-lg border border-border-light bg-[var(--hl-bg)] scrollbar-thin', className)}
    >
      <Fallback fallback={plain}>
        <React.Suspense fallback={plain}>
          <Impl before={before} after={after} language={language} layout={wide ? 'split' : 'unified'} />
        </React.Suspense>
      </Fallback>
    </div>
  )
}

function PlainDiff({ before, after }: { before: string; after: string }) {
  const t = useT()
  const rows = React.useMemo(() => foldDiff(lineDiff(before, after)), [before, after])
  return (
    <table className="w-full border-collapse font-mono text-xs leading-5">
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
              <td className="whitespace-pre px-2 align-top text-title">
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
