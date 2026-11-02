import { useRouterState } from '@tanstack/react-router'
import { ConfigEditorSkeleton, EditorSkeleton, ListSkeleton, LoadingSkeleton, SkeletonTabs } from './loading-skeleton'
import { SettingsSkeleton } from './settings-skeleton'
import { TableSkeleton } from './ui/data-table'
import { Skeleton } from './ui/feedback'

/** Pending content follows the destination; the surrounding shell stays mounted. */
export function RouteSkeleton() {
  const path = useRouterState({ select: (state) => state.location.pathname })
  const parts = path.split('/').filter(Boolean)
  const leaf = parts.at(-1) ?? ''
  const settings = parts.includes('settings')
  const service = parts.includes('services')
  const project = parts.includes('projects')
  if (settings && leaf === 'extensions') return <div className="space-y-5 px-5 py-5 max-sm:px-4"><LoadingSkeleton><div className="space-y-3"><Skeleton className="h-5 w-48" /><Skeleton className="h-4 w-full max-w-xl" /><SkeletonTabs /><Skeleton className="h-9 w-full rounded-md" /></div></LoadingSkeleton><EditorSkeleton /><EditorSkeleton lines={6} /></div>
  if (settings) {
    const variant = ['previews', 'capabilities'].includes(leaf) ? 'switch'
      : ['config', 'api-tokens', 'registry-credentials', 'notifications'].includes(leaf) ? 'list' : 'form'
    return <SettingsSkeleton variant={variant} />
  }
  const config = project && leaf === 'config'
  const editor = ['compose', 'functions', 'logs', 'terminal'].includes(leaf)
  const capability = project && ['kv', 'd2', 'queues', 'cron', 'storage', 'database'].includes(leaf)
  const overview = (project || service) && parts.length === 4
  return <div className="flex min-w-0 flex-col gap-5">
    {!service && <LoadingSkeleton><div className="space-y-2">
      <div className="flex flex-wrap items-center gap-3"><Skeleton className="h-8 w-40" />{(config || capability) && <Skeleton className="h-7 w-28" />}</div>
      <Skeleton className="h-4 w-80 max-w-full" />
    </div></LoadingSkeleton>}
    {config ? <ConfigEditorSkeleton /> : editor ? <>
      <LoadingSkeleton><SkeletonTabs /></LoadingSkeleton><EditorSkeleton lines={18} />
    </> : leaf === 'new' || leaf === 'account' || leaf === 'connection' ? <SettingsSkeleton />
      : leaf === 'metrics' ? <LoadingSkeleton><div className="grid gap-6 sm:grid-cols-2">{[0, 1, 2, 3].map((i) => <div key={i} className="space-y-4"><Skeleton className="h-5 w-32" /><Skeleton className="h-44 w-full rounded-md" /></div>)}</div></LoadingSkeleton>
      : overview || leaf === 'templates' || parts.length === 2 ? <ListSkeleton />
      : <>{capability && <LoadingSkeleton><SkeletonTabs /></LoadingSkeleton>}
        <LoadingSkeleton><div className="flex items-center justify-between gap-4"><Skeleton className="h-9 w-60 max-w-full rounded-md" /><Skeleton className="h-8 w-20 shrink-0 rounded-md" /></div></LoadingSkeleton>
        <TableSkeleton rows={5} />
      </>}
  </div>
}
