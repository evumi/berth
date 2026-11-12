import { useRouterState } from '@tanstack/react-router'
import { LoadingSkeleton } from './loading'
import { AnalyticsSkeleton, ConfigEditorSkeleton, EditorSkeleton, ResourceGridSkeleton, SkeletonTabs } from './loading-skeleton'
import { SettingsSkeleton } from './settings-skeleton'
import { TableSkeleton } from './ui/data-table'
import { Skeleton } from './ui/feedback'

/** Pending content follows the destination; the surrounding shell stays mounted. */
export function RouteSkeleton() {
  const path = useRouterState({ select: (state) => state.location.pathname })
  return <div className="min-w-0 [animation:skeleton-appear_1ms_300ms_backwards]"><RouteSkeletonContent path={path} /></div>
}

function RouteSkeletonContent({ path }: { path: string }) {
  const parts = path.split('/').filter(Boolean)
  const leaf = parts.at(-1) ?? ''
  if (leaf === 'analytics' && parts.includes('services')) return <AnalyticsSkeleton />
  const settings = parts.includes('settings')
  const service = parts.includes('services')
  const project = parts.includes('projects')
  if (settings && leaf === 'extensions') return <div className="space-y-5 px-5 py-5 max-sm:px-4"><LoadingSkeleton><div className="space-y-3"><Skeleton className="h-5 w-48" /><Skeleton className="h-4 w-full max-w-xl" /><SkeletonTabs /><Skeleton className="h-9 w-full rounded-md" /></div></LoadingSkeleton><EditorSkeleton /><EditorSkeleton lines={6} /></div>
  if (settings) {
    const variant = ['previews', 'capabilities'].includes(leaf) ? 'switch'
      : ['config', 'api-tokens', 'registry-credentials', 'notifications', 'variables'].includes(leaf) ? 'list' : 'form'
    return <SettingsSkeleton variant={variant} />
  }
  const config = project && leaf === 'config'
  const editor = ['compose', 'functions'].includes(leaf)
  const capability = project && ['kv', 'd2', 'queues', 'cron', 'storage', 'database'].includes(leaf)
  const overview = (project || service) && parts.length === 4
  return <div className="flex min-w-0 flex-col gap-5">
    {!service && <LoadingSkeleton><div className="space-y-2">
      <div className="flex flex-wrap items-center gap-3"><Skeleton className="h-8 w-40" />{(config || capability) && <Skeleton className="h-7 w-28" />}</div>
      <Skeleton className="h-4 w-80 max-w-full" />
    </div></LoadingSkeleton>}
    {config ? <ConfigEditorSkeleton /> : editor ? <>
      <LoadingSkeleton><SkeletonTabs /></LoadingSkeleton><EditorSkeleton lines={18} />
    </> : service && ['logs', 'terminal'].includes(leaf) ? <LoadingSkeleton><div className="space-y-3">
      <div className="flex flex-wrap gap-2"><Skeleton className="h-9 w-44 rounded-md" /><Skeleton className="h-9 w-32 rounded-md" /></div>
      <div className="h-[min(62vh,560px)] min-h-72 rounded-lg border border-border-light bg-fill-weak p-4"><Skeleton className="h-3 w-32" /></div>
    </div></LoadingSkeleton>
      : leaf === 'new' || leaf === 'account' || leaf === 'connection' ? <SettingsSkeleton />
      : service && leaf === 'metrics' ? <LoadingSkeleton><div className="space-y-3">
        <div className="flex justify-between gap-3"><Skeleton className="h-5 w-28" /><Skeleton className="h-8 w-40 rounded-md" /></div>
        <div className="grid gap-3 lg:grid-cols-2">{[0, 1, 2].map((i) => <div key={i} className="space-y-3 rounded-lg border border-border-light p-4"><Skeleton className="h-3.5 w-24" /><Skeleton className="h-5 w-32" /><div className="h-44 rounded-md bg-fill-weak" /></div>)}</div>
      </div></LoadingSkeleton>
      : service && overview ? <LoadingSkeleton><div className="@container/service grid gap-6 @[72rem]/service:grid-cols-[minmax(0,1fr)_300px]">
        <div className="space-y-6">{[0, 1].map((i) => <div key={i} className="space-y-4 rounded-xl border border-border-light p-5"><Skeleton className="h-5 w-36" /><Skeleton className="h-4 w-60 max-w-full" /><Skeleton className="h-4 w-40" /></div>)}</div>
        <div className="space-y-6">{[0, 1].map((i) => <div key={i} className="space-y-4 rounded-xl border border-border-light p-5"><Skeleton className="h-5 w-28" /><Skeleton className="h-4 w-40 max-w-full" /></div>)}</div>
      </div></LoadingSkeleton>
      : overview || leaf === 'templates' || parts.length === 2 ? <>{project && overview && <LoadingSkeleton><SkeletonTabs /></LoadingSkeleton>}<ResourceGridSkeleton templates={leaf === 'templates'} /></>
      : <>{capability && <LoadingSkeleton><SkeletonTabs /></LoadingSkeleton>}
        <LoadingSkeleton><div className="flex items-center justify-between gap-4"><Skeleton className="h-9 w-60 max-w-full rounded-md" /><Skeleton className="h-8 w-20 shrink-0 rounded-md" /></div></LoadingSkeleton>
        <TableSkeleton rows={5} />
      </>}
  </div>
}
