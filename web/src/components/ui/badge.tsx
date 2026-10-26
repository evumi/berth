import * as React from 'react'
import { cva, type VariantProps } from 'class-variance-authority'
import { cn } from '@/lib/utils'

export const badgeVariants = cva(
  'inline-flex h-5 shrink-0 items-center gap-1 whitespace-nowrap rounded-full border px-2 text-xs font-semibold [&_svg]:size-3',
  {
    variants: {
      tone: {
        neutral: 'border-border-light bg-fill-weak text-subtitle',
        ok: 'border-success-border bg-success-bg text-success-fg',
        warn: 'border-warning-border bg-warning-bg text-warning-fg',
        danger: 'border-danger-border bg-danger-bg text-danger-fg',
        progress: 'border-info-border bg-info-bg text-info-fg',
        accent: 'border-transparent bg-fill-strong text-title',
        outline: 'border-border bg-transparent font-medium text-description',
      },
    },
    defaultVariants: { tone: 'neutral' },
  },
)

export function Badge({
  className,
  tone,
  ...props
}: React.HTMLAttributes<HTMLSpanElement> & VariantProps<typeof badgeVariants>) {
  return <span className={cn(badgeVariants({ tone }), className)} {...props} />
}

/** Chip: a quiet rounded label (branch, image tag, port). `mono` for code-like values. */
export function Chip({
  className,
  mono,
  dashed,
  ...props
}: React.HTMLAttributes<HTMLSpanElement> & { mono?: boolean; dashed?: boolean }) {
  return (
    <span
      className={cn(
        'inline-flex h-[22px] max-w-full shrink-0 items-center gap-1 whitespace-nowrap rounded-full border px-2 text-xs font-medium [&_svg]:size-3 [&_svg]:shrink-0',
        dashed ? 'border-dashed border-border bg-transparent text-description' : 'border-border-light bg-fill-weak text-subtitle',
        mono && 'font-mono',
        className,
      )}
      {...props}
    />
  )
}

export type StatusTone = 'live' | 'building' | 'failed' | 'pending' | 'sleeping' | 'idle'

/** Status pill: a colored dot and a neutral label (styles.css `.status-pill`). */
export const StatusPill = React.forwardRef<
  HTMLSpanElement,
  React.HTMLAttributes<HTMLSpanElement> & { tone: StatusTone; size?: 'md' | 'lg' }
>(function StatusPill({ tone, size = 'md', className, ...props }, ref) {
  return <span ref={ref} data-tone={tone} data-size={size} className={cn('status-pill', className)} {...props} />
})

export function Kbd({ children }: { children: React.ReactNode }) {
  return (
    <kbd className="inline-flex h-5 min-w-5 items-center justify-center rounded-xs border border-border-light bg-fill-weak px-1.5 font-mono text-[11px] font-medium text-description">
      {children}
    </kbd>
  )
}
