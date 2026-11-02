import { LoadingSkeleton } from './loading-skeleton'
import { Skeleton } from './ui/feedback'

/** Reserve the settings body while keeping the parent title and navigation in place. */
export function SettingsSkeleton({ variant = 'form', embedded = false }: { variant?: 'form' | 'list' | 'switch'; embedded?: boolean }) {
  return <LoadingSkeleton>
    <div className={embedded ? 'space-y-5 p-4' : 'space-y-5 px-5 pb-5 pt-5 max-sm:px-4 max-sm:pt-4'}>
      <div className="space-y-2"><Skeleton className="h-5 w-36" /><Skeleton className="h-4 w-full max-w-md" /></div>
      {variant === 'form' ? <div className="grid gap-4 sm:grid-cols-2">
        {[0, 1, 2, 3].map((field) => <div key={field} className="space-y-2"><Skeleton className="h-4 w-24" /><Skeleton className="h-9 w-full rounded-md" /></div>)}
      </div> : <div className="divide-y divide-border-light">
        {Array.from({ length: variant === 'switch' ? 3 : 4 }, (_, row) => <div key={row} className="flex items-center justify-between gap-4 px-3.5 py-3">
          <div className="min-w-0 flex-1 space-y-2"><Skeleton className="h-4 w-36 max-w-full" /><Skeleton className="h-3.5 w-full max-w-md" /></div>
          <Skeleton className={variant === 'switch' ? 'h-5 w-9 shrink-0 rounded-full' : 'h-8 w-20 shrink-0 rounded-md'} />
        </div>)}
      </div>}
    </div>
    {variant === 'form' && !embedded && <div className="flex min-h-14 items-center justify-between gap-4 px-5 py-3 max-sm:px-4"><Skeleton className="h-3.5 w-48 max-w-full" /><Skeleton className="h-8 w-20 shrink-0 rounded-md" /></div>}
  </LoadingSkeleton>
}
