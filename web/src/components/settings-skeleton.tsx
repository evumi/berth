import { LoadingSkeleton } from './loading'
import { SkeletonTabs } from './loading-skeleton'
import { Skeleton } from './ui/feedback'

/**
 * Reserve the settings body while keeping the parent title and navigation in place. The shape
 * follows the page it stands for, so nothing jumps when the content arrives. Like the sections
 * it stands for, it starts on the page title's left edge.
 * - `titled={false}`: the page header already names the page, so no section title is drawn.
 * - `tabs`: the page starts with a tab strip.
 */
export function SettingsSkeleton({
  variant = 'form',
  embedded = false,
  titled = true,
  tabs = false,
}: {
  variant?: 'form' | 'list' | 'switch'
  embedded?: boolean
  titled?: boolean
  tabs?: boolean
}) {
  const body = embedded ? 'space-y-5 py-4' : 'space-y-5'
  return <LoadingSkeleton>
    <div className={body}>
      {tabs && <SkeletonTabs />}
      {titled && <div className="space-y-2"><Skeleton className="h-5 w-36" /><Skeleton className="h-4 w-full max-w-md" /></div>}
      {variant === 'form' ? <div className="grid gap-5 sm:grid-cols-2">
        {[0, 1, 2, 3].map((field) => <div key={field} className="space-y-2"><Skeleton className="h-4 w-24" /><Skeleton className="h-10 w-full rounded-sm" /></div>)}
      </div> : <div className="divide-y divide-border-light">
        {Array.from({ length: variant === 'switch' ? 3 : 4 }, (_, i) => <div key={i} className="flex items-center justify-between gap-4 py-3">
          <div className="min-w-0 flex-1 space-y-2"><Skeleton className="h-4 w-36 max-w-full" /><Skeleton className="h-3.5 w-full max-w-md" /></div>
          <Skeleton className={variant === 'switch' ? 'h-5 w-9 shrink-0 rounded-full' : 'h-8 w-20 shrink-0 rounded-md'} />
        </div>)}
      </div>}
    </div>
    {variant === 'form' && !embedded && <div className="mt-5 flex items-center justify-between gap-4 border-t border-border-light pt-4"><Skeleton className="h-3.5 w-48 max-w-full" /><Skeleton className="h-8 w-20 shrink-0 rounded-full" /></div>}
  </LoadingSkeleton>
}
