import * as React from 'react'
import { cn } from '@/lib/utils'

/** Content groups sit directly inside the shell's page surface. */
export function Section({ className, ...props }: React.HTMLAttributes<HTMLElement>) {
  return (
    <section
      className={cn(
        'flex min-w-0 flex-col gap-4',
        className,
        'rounded-none border-0 bg-transparent px-0 py-4 shadow-none md:rounded-none md:px-0',
      )}
      {...props}
    />
  )
}

// A card has no outline, so its header, body and footer carry no side padding and no tint of their
// own: everything in a section starts on the page's left edge and ends on its right edge.
export function Card({ className, ...props }: React.HTMLAttributes<HTMLDivElement>) {
  return (
    <div
      className={cn('min-w-0', className, 'rounded-none border-0 bg-transparent shadow-none')}
      {...props}
    />
  )
}

const FLUSH = 'px-0'

export function CardHeader({
  title,
  description,
  actions,
  icon,
  className,
}: {
  /** Left out when a tab or the page header already names the section: say it once. */
  title?: React.ReactNode
  description?: React.ReactNode
  actions?: React.ReactNode
  icon?: React.ReactNode
  className?: string
}) {
  return (
    <div className={cn('flex min-h-12 flex-wrap items-center justify-between gap-x-3 gap-y-2 pt-3.5', className, FLUSH)}>
      {/* One left edge: the description starts under the icon, where the body below starts,
          not under the title. */}
      <div className="min-w-0">
        {title && (
          <h3 className="flex min-w-0 items-center gap-2 text-md font-medium text-title">
            {icon && <span className="shrink-0 text-description [&_svg]:size-4">{icon}</span>}
            <span className="min-w-0">{title}</span>
          </h3>
        )}
        {description && <p className={cn('text-pretty font-desc text-sm text-description', title && 'mt-1')}>{description}</p>}
      </div>
      {actions && <div className="flex shrink-0 flex-wrap items-center gap-1.5">{actions}</div>}
    </div>
  )
}

export function CardBody({ className, ...props }: React.HTMLAttributes<HTMLDivElement>) {
  return <div className={cn('pb-4 pt-3', className, FLUSH)} {...props} />
}

export function CardFooter({ className, ...props }: React.HTMLAttributes<HTMLDivElement>) {
  return (
    <div
      className={cn('flex flex-wrap items-center justify-end gap-2 border-t border-border-light py-2.5', className, FLUSH, 'rounded-none bg-transparent')}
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
