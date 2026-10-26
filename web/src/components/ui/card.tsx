import * as React from 'react'
import { cn } from '@/lib/utils'

/** The page card (radius 24): the white sheet each page sits on. */
export function Section({ className, ...props }: React.HTMLAttributes<HTMLElement>) {
  return (
    <section
      className={cn(
        'flex min-w-0 flex-col gap-4 rounded-xl border border-border-light bg-surface-medium px-3 py-4 shadow-xs sm:rounded-2xl sm:p-5',
        className,
      )}
      {...props}
    />
  )
}

export function Card({ className, ...props }: React.HTMLAttributes<HTMLDivElement>) {
  return (
    <div
      className={cn('min-w-0 rounded-lg border border-border-light bg-surface-medium shadow-xs', className)}
      {...props}
    />
  )
}

export function CardHeader({
  title,
  description,
  actions,
  icon,
  className,
}: {
  title: React.ReactNode
  description?: React.ReactNode
  actions?: React.ReactNode
  icon?: React.ReactNode
  className?: string
}) {
  return (
    <div className={cn('flex min-h-12 flex-wrap items-start justify-between gap-x-3 gap-y-2 px-4 pt-3.5', className)}>
      <div className="flex min-w-0 items-start gap-2">
        {icon && <span className="mt-[3px] shrink-0 text-description [&_svg]:size-4">{icon}</span>}
        <div className="min-w-0">
          <h3 className="text-md font-medium text-title">{title}</h3>
          {description && <p className="mt-0.5 font-desc text-sm text-description">{description}</p>}
        </div>
      </div>
      {actions && <div className="flex shrink-0 flex-wrap items-center gap-1.5">{actions}</div>}
    </div>
  )
}

export function CardBody({ className, ...props }: React.HTMLAttributes<HTMLDivElement>) {
  return <div className={cn('px-4 pb-4 pt-3', className)} {...props} />
}

export function CardFooter({ className, ...props }: React.HTMLAttributes<HTMLDivElement>) {
  return (
    <div
      className={cn('flex flex-wrap items-center justify-end gap-2 border-t border-border-light px-4 py-2.5', className)}
      {...props}
    />
  )
}

/** A tinted well for secondary content inside a card. */
export function Panel({ className, ...props }: React.HTMLAttributes<HTMLDivElement>) {
  return <div className={cn('rounded-lg border border-border-light bg-fill-weak p-3', className)} {...props} />
}

/** Icon tile (empty states, hero cards): 56 px, or 32 px with `sm`. */
export function Tile({
  className,
  sm,
  tone,
  ...props
}: React.HTMLAttributes<HTMLSpanElement> & { sm?: boolean; tone?: 'danger' }) {
  return (
    <span
      className={cn(
        'grid shrink-0 place-items-center border text-title',
        sm
          ? 'size-8 rounded-[10px] border-border-light bg-fill-weak text-subtitle [&_svg]:size-4'
          : 'size-14 rounded-lg border-border-light bg-surface shadow-xs [&_svg]:size-6',
        tone === 'danger' && 'border-danger-border bg-danger-bg text-danger-fg',
        className,
      )}
      {...props}
    />
  )
}
