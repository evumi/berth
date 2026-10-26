import type * as React from 'react'
import { cn } from '@/lib/utils'

// Underline tabs: 44 px tall, quiet labels, a short 20 px bar under the current one.
export const tabListCls =
  'flex h-11 w-full min-w-0 gap-6 overflow-x-auto overflow-y-hidden border-b border-border-light scrollbar-none max-sm:gap-5'

export function tabCls(active: boolean, className?: string) {
  return cn(
    'relative inline-flex h-full shrink-0 items-center gap-1.5 whitespace-nowrap rounded-xs px-0.5 text-md font-medium text-description transition-colors duration-100 hover:text-title focus-visible:shadow-[inset_0_0_0_2px_var(--focus)] [&_svg]:size-4',
    active &&
      'text-title after:absolute after:-bottom-px after:left-1/2 after:h-0.5 after:w-5 after:-translate-x-1/2 after:rounded-full after:bg-primary',
    className,
  )
}

/** The number next to a tab label. */
export function TabCount({ children }: { children: React.ReactNode }) {
  return <span className="text-xs font-medium tabular-nums text-description">{children}</span>
}
