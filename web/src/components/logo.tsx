import { cn } from '@/lib/utils'

/**
 * The Berth mark: a boat moored at the waterline, knocked out of a rounded tile. The tile takes
 * currentColor and the boat the page ground, so it inverts with the theme.
 */
export function Logo({ className }: { className?: string }) {
  return (
    <svg viewBox="0 0 24 24" className={cn('size-6 shrink-0 text-title', className)} fill="none" aria-hidden>
      <rect width="24" height="24" rx="6.5" fill="currentColor" />
      <path d="M8.6 11.2V8.4a.9.9 0 0 1 .9-.9h3.2l2.6 3.7" stroke="var(--bg)" strokeWidth="1.7" strokeLinejoin="round" />
      <path
        d="M4.9 11.2h14.2l-1.75 3.9a1.6 1.6 0 0 1-1.46.95H8.11a1.6 1.6 0 0 1-1.46-.95Z"
        fill="var(--bg)"
      />
      <path
        d="M4.6 18.9c1.23.85 2.47.85 3.7 0s2.47-.85 3.7 0 2.47.85 3.7 0 2.47-.85 3.7 0"
        stroke="var(--bg)"
        strokeWidth="1.6"
        strokeLinecap="round"
      />
    </svg>
  )
}

/** Mark + "Berth" wordmark. */
export function Lockup({ className, size = 'md' }: { className?: string; size?: 'sm' | 'md' }) {
  return (
    <span className={cn('inline-flex items-center gap-2 whitespace-nowrap text-title', className)}>
      <Logo className={size === 'sm' ? 'size-[18px]' : 'size-5'} />
      <span className={cn('font-medium tracking-[-0.01em]', size === 'sm' ? 'text-base' : 'text-lg')}>Berth</span>
    </span>
  )
}
