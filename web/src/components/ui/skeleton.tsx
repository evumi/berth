import { cn } from '@/lib/utils'

/** Pure CSS shimmer placeholder; zero runtime DOM measurement. */
export function Skeleton({ className }: { className?: string }) {
  return <div className={cn('skeleton h-4', className)} aria-hidden />
}
