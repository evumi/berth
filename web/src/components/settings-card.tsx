import * as React from 'react'
import { cn } from '@/lib/utils'

/** A Vercel-style settings group: title, description and fields, with an optional footer bar. */
export function SettingsCard({
  icon,
  title,
  description,
  footer,
  danger,
  children,
}: {
  icon?: React.ReactNode
  /** Left out when the tab already names the card: say it once. */
  title?: React.ReactNode
  description?: React.ReactNode
  footer?: React.ReactNode
  danger?: boolean
  children: React.ReactNode
}) {
  return (
    <section className="min-w-0 overflow-hidden rounded-lg bg-surface-medium shadow-xs">
      <div className="flex flex-col gap-5 p-5 sm:p-6">
        {/* One left edge: the description starts under the icon, where the fields below start. */}
        <div className="min-w-0">
          {title && (
            <h2 className={cn('flex min-w-0 items-center gap-2.5 text-2xl font-medium', danger ? 'text-danger-fg' : 'text-title')}>
              {icon && <span className={cn('shrink-0 [&_svg]:size-[18px]', danger ? 'text-danger-fg' : 'text-description')}>{icon}</span>}
              <span className="min-w-0">{title}</span>
            </h2>
          )}
          {description && <p className={cn('text-pretty font-desc text-base text-description', title && 'mt-1')}>{description}</p>}
        </div>
        {children}
      </div>
      {footer && (
        <div
          className={cn(
            'flex flex-col gap-3 border-t px-5 py-3 sm:flex-row sm:items-center sm:justify-between sm:px-6',
            'border-border-light bg-fill-weak',
          )}
        >
          {footer}
        </div>
      )}
    </section>
  )
}
