import * as React from 'react'
import { CopyButton } from '@/components/common'
import { Segmented } from '@/components/common'
import { cn } from '@/lib/utils'
import { useLandingText } from '@/i18n/landing'
import { pipelineSegments } from './logic'
import { useAnnounce, useReveal } from './hooks'

/** The accent block that follows typed text in a demo terminal. */
export function Caret({ large }: { large?: boolean }) {
  return <span className={cn('ld-caret', large && 'ld-caret-lg')} aria-hidden />
}

/** A command being typed: muted prompt, typed part, caret while typing, the rest reserved invisibly. */
export function TypedLine({ text, typed, caret, large, className }: { text: string; typed: number; caret: boolean; large?: boolean; className?: string }) {
  const n = Math.min(typed, text.length)
  return (
    <p className={cn('m-0 font-mono [overflow-wrap:anywhere]', className)}>
      <span className="text-description">$ </span>
      {text.slice(0, n)}
      {caret && <Caret large={large} />}
      <span className="text-transparent" aria-hidden>{text.slice(n)}</span>
    </p>
  )
}

/** The app's CopyButton; the result is also announced through the page's polite live region. */
export function CopyBtn({ text, className, primary }: { text: string; className?: string; primary?: boolean }) {
  const t = useLandingText()
  const announce = useAnnounce()
  return (
    <CopyButton
      label={primary ? t.copyCommand : t.copy}
      value={async () => {
        announce(t.copiedLive)
        return text
      }}
      className={cn('max-sm:h-11', primary && 'h-12 bg-primary px-6 text-lg text-on-primary hover:bg-primary-hover active:bg-primary-pressed', className)}
    />
  )
}

/** The four-segment deployment pipeline: a bar per step filled by transform, a label under it. */
export function Pipeline({ done, running, names, className, barClassName }: { done: number; running: boolean; names: string[]; className?: string; barClassName?: string }) {
  const segs = pipelineSegments(done, running)
  return (
    <span className={cn('grid grid-cols-4 gap-1.5', className)}>
      {names.map((name, i) => (
        <span key={name} className="block min-w-0">
          <span className={cn('block h-1.5 overflow-hidden rounded-full bg-fill', barClassName)}>
            <span className="ld-bar block h-full rounded-full bg-primary" style={{ transform: `scaleX(${segs[i]!.scale})` }} />
          </span>
          <span className={cn('ld-lit mt-1.5 block font-desc text-xs', segs[i]!.lit ? 'text-title' : 'text-description')}>{name}</span>
        </span>
      ))}
    </span>
  )
}

/** The app's segmented control, with a taller track on phones for 44px targets. */
export function Seg<V extends string>(props: React.ComponentProps<typeof Segmented<V>>) {
  return <Segmented {...props} className={cn('max-sm:h-[52px]', props.className)} />
}

export function SectionTitle({ children, mono, className }: { children: React.ReactNode; mono?: boolean; className?: string }) {
  return <h2 className={cn('m-0 text-[32px] font-medium leading-10 tracking-[-0.01em] text-title', mono && 'font-mono tracking-[-0.02em]', className)}>{children}</h2>
}

/** A page section that fades in once and runs `onEnter` the first time it is in view. */
export function Section({ id, onEnter, className, wrapClassName, children }: { id: string; onEnter?: () => void; className?: string; wrapClassName?: string; children: React.ReactNode }) {
  const { ref, seen } = useReveal<HTMLDivElement>(onEnter)
  return (
    <section id={id} className={cn('mx-auto max-w-[1200px] scroll-mt-4 px-4 pt-28 sm:px-8', wrapClassName)}>
      <div ref={ref} className={cn('ld-rv', seen && 'ld-rv-in', className)}>
        {children}
      </div>
    </section>
  )
}

export const linkCls = 'rounded-xs font-medium text-title underline decoration-border underline-offset-4 hover:decoration-current'
