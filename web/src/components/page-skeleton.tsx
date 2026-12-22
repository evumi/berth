import * as React from 'react'
import { useHydrated, useRouterState } from '@tanstack/react-router'
import { LoadingSkeleton } from './loading'
import { AnalyticsSkeleton, ConfigEditorSkeleton, EditorSkeleton, ResourceGridSkeleton, SkeletonTabs } from './loading-skeleton'
import { SettingsSkeleton } from './settings-skeleton'
import { TableSkeleton } from './ui/data-table'
import { Skeleton } from './ui/feedback'
import { Logo } from './common'
import { cn } from '@/lib/utils'

/** Pages use the available width up to 1600 px; reading sections may constrain further. */
export const containerCls = 'mx-auto w-full max-w-[1600px] min-w-0 px-4 sm:px-6'

/**
 * Pending content follows the destination; the surrounding shell stays mounted.
 * Client navigations defer mounting the skullet-measured tree by 150ms so fast/cached route
 * switches never pay synchronous getBoundingClientRect/getComputedStyle layout work.
 */
export function RouteSkeleton({ immediate = false }: { immediate?: boolean } = {}) {
  // The SPA is prerendered once at '/'. Match its first frame even on deep links.
  const hydrated = useHydrated()
  const path = useRouterState({ select: (state) => state.location.pathname })
  const [mounted, setMounted] = React.useState(() => immediate || typeof window === 'undefined')
  React.useEffect(() => {
    if (mounted) return
    const id = window.setTimeout(() => setMounted(true), 150)
    return () => window.clearTimeout(id)
  }, [mounted])
  if (!mounted) return null
  return (
    <div className={immediate ? 'min-w-0 [animation:skeleton-appear_1ms_300ms_backwards]' : 'min-w-0 [animation:skeleton-appear_1ms_150ms_backwards]'}>
      <RouteSkeletonContent path={hydrated ? path : '/'} />
    </div>
  )
}

function RouteSkeletonContent({ path }: { path: string }) {
  const parts = path.split('/').filter(Boolean)
  const leaf = parts.at(-1) ?? ''
  if (leaf === 'analytics' && parts.includes('services')) return <AnalyticsSkeleton />
  const settings = parts.includes('settings')
  const service = parts.includes('services')
  const project = parts.includes('projects')
  // Settings pages: the layout keeps the title and its description, so the skeleton is the
  // body only, in the shape of the page that is loading.
  if (settings && leaf === 'extensions') return <div className="space-y-5"><LoadingSkeleton><div className="space-y-5"><SkeletonTabs /><Skeleton className="h-9 w-full rounded-md" /></div></LoadingSkeleton><EditorSkeleton /><EditorSkeleton lines={6} /></div>
  if (settings && project && leaf === 'api-tokens') return <TableSkeleton rows={3} cols={6} />
  if (settings) {
    const variant = ['previews', 'capabilities'].includes(leaf) ? 'switch'
      : ['config', 'registry-credentials', 'notifications', 'variables', 'log-drains'].includes(leaf) ? 'list' : 'form'
    // Pages the header already names draw no section title; pages that open on tabs draw them.
    const untitled = ['capabilities', 'release', 'variables', 'log-drains', 'registry-credentials'].includes(leaf)
    const tabs = ['release', 'previews', 'platform', 'system', 'notifications'].includes(leaf)
    return <SettingsSkeleton variant={variant} tabs={tabs} titled={!untitled} />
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

export function FullPageSkeleton() {
  // The prerendered skeleton follows the persisted rail through sidebarBootScript's root attribute.
  return <div className="app-shell shell-skeleton" aria-busy="true">
    <aside className="app-sidebar" aria-hidden>
      <div className="sidebar-brand"><Logo className="size-7 opacity-40" /><Skeleton className="scope-label h-4 w-20" /></div>
      {/* Same boxes as the real switcher (48px, mb-4) and nav rows (40px, 4px apart). */}
      <div className="sidebar-context mb-4"><Skeleton className="h-12 w-full rounded-xl" /></div>
      <div className="sidebar-navigation flex flex-col gap-1">{[0, 1, 2, 3, 4].map((i) => (
        <div key={i} className="flex h-10 items-center gap-3 px-3"><Skeleton className="size-4 shrink-0 rounded" /><Skeleton className="scope-label h-3.5 w-24" /></div>
      ))}</div>
    </aside>
    <div className="app-sheet">
      <div className="app-header flex h-16 items-center justify-between gap-3 px-5"><Skeleton className="h-4 w-32" /><Skeleton className="size-8 rounded-full" /></div>
      <div className={cn(containerCls, 'app-content pt-8')}><PageSkeleton immediate /></div>
    </div>
  </div>
}

export function PageSkeleton({ immediate }: { immediate?: boolean } = {}) {
  return <RouteSkeleton immediate={immediate} />
}
