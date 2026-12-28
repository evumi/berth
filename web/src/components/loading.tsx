import type { ReactNode } from 'react'
import { useHydrated } from '@tanstack/react-router'
import { SHELL_LOADING, useT } from '@/i18n'

/** No-op provider retained for compatibility; pure CSS shimmer needs no runtime provider. */
export function LoadingProvider({ children }: { children: ReactNode }) {
  return <>{children}</>
}

/** Semantic status wrapper around pure CSS shimmer skeletons. */
export function LoadingSkeleton({ children, className = '' }: { children: ReactNode; className?: string }) {
  const t = useT()
  // The prerendered shell says this in Chinese; hydration must match it before switching.
  const label = useHydrated() ? t.common.loading : SHELL_LOADING
  return (
    <div role="status" aria-busy="true" aria-label={label} className={`min-w-0 ${className}`}>
      {children}
    </div>
  )
}

/** Pass-through retained for compatibility; Skeleton renders CSS shimmer directly. */
export function LoadingBar({ children }: { children: ReactNode }) {
  return <>{children}</>
}
