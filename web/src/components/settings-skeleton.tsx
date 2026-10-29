import { useT } from '@/i18n'
import { Skeleton } from './ui/feedback'

/** Reserve the settings content area without replacing the page header or tab navigation. */
export function SettingsSkeleton({ variant = 'form', embedded = false }: { variant?: 'form' | 'list' | 'switch'; embedded?: boolean }) {
  const t = useT()
  return <div role="status" aria-label={t.common.loading} aria-busy="true" className={embedded ? 'p-4' : 'min-w-0'}>
    <span className="sr-only">{t.common.loading}</span>
    <div aria-hidden className={embedded ? 'space-y-6' : 'space-y-6 px-4 pb-5 pt-3.5'}>
      <div className="space-y-2.5"><Skeleton className="h-5 w-36" /><Skeleton className="h-3.5 w-full max-w-md" /></div>
      {variant === 'switch' ? <div className="flex items-start justify-between gap-6 py-2"><div className="w-full space-y-3"><Skeleton className="h-4 w-44" /><Skeleton className="h-3.5 w-full max-w-xl" /></div><Skeleton className="h-5 w-9 shrink-0 rounded-full" /></div> : variant === 'list' ? <div className="divide-y divide-border-light">{[0,1,2,3].map((row) => <div key={row} className="flex items-center justify-between gap-6 py-4"><div className="min-w-0 flex-1 space-y-2.5"><Skeleton className="h-4 w-32" /><Skeleton className="h-3 w-48 max-w-full" /></div><Skeleton className="h-8 w-24 shrink-0 rounded-md" /></div>)}</div> : <div className="grid gap-6 sm:grid-cols-2">{[0,1,2,3].map((field) => <div key={field} className="space-y-2.5"><Skeleton className="h-3.5 w-24" /><Skeleton className="h-10 w-full rounded-md" /></div>)}</div>}
    </div>
    {variant === 'form' && !embedded && <div aria-hidden className="flex h-16 items-center justify-end border-t border-border-light bg-fill-weak px-4"><Skeleton className="h-8 w-20 rounded-md" /></div>}
  </div>
}
