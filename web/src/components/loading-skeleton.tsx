import { cn } from '@/lib/utils'
import { LoadingSkeleton } from './loading'
import { Skeleton } from './ui/feedback'

export function AnalyticsSkeleton() {
  return <LoadingSkeleton>
    <div className="flex flex-col gap-6">
      <div className="flex flex-wrap items-center justify-between gap-4">
        <Skeleton className="h-5 w-40" />
        <Skeleton className="h-8 w-64 max-w-full rounded-full" />
      </div>
      <div>
        <div className="grid grid-cols-2 gap-x-6 gap-y-4 pb-2 pt-1 sm:grid-cols-3 lg:grid-cols-6">
          {Array.from({ length: 6 }, (_, i) => <div key={i}>
            <Skeleton className="h-3 w-16 max-w-full" />
            <Skeleton className="mt-2 h-6 w-16" />
          </div>)}
        </div>
        <div className="pt-5">
          <Skeleton className="h-[240px] w-full rounded-md" />
        </div>
      </div>
      <div className="grid gap-x-10 gap-y-8 pt-2 lg:grid-cols-2">
        {Array.from({ length: 4 }, (_, i) => <div key={i}>
          <div className="mb-1.5 flex h-9 items-center justify-between">
            <Skeleton className="h-4 w-24" />
            <Skeleton className="h-3 w-10" />
          </div>
          <div className="mt-2 flex flex-col gap-1.5">
            {Array.from({ length: 4 }, (_, row) => <div key={row} className="flex h-9 items-center justify-between gap-4 px-2.5"><Skeleton className="h-3.5 w-36" /><Skeleton className="h-3.5 w-14" /></div>)}
          </div>
        </div>)}
      </div>
    </div>
  </LoadingSkeleton>
}

export function ResourceGridSkeleton({ templates = false }: { templates?: boolean }) {
  return <LoadingSkeleton><div className="@container">
    <div className={templates ? 'grid gap-3 sm:grid-cols-2 xl:grid-cols-3' : 'grid grid-cols-1 gap-3 @md:grid-cols-2 @3xl:grid-cols-3 @5xl:grid-cols-4'}>
      {[0, 1, 2, 3].map((i) => <div key={i} className="min-w-0 rounded-lg border border-border-light bg-surface p-4">
        <div className="flex items-start gap-3"><Skeleton className="size-9 shrink-0 rounded-md" /><div className="min-w-0 flex-1 space-y-2"><Skeleton className="h-4 w-28 max-w-full" /><Skeleton className="h-3 w-36 max-w-full" /></div></div>
        <Skeleton className="mt-5 h-3 w-40 max-w-full" />
        <div className="mt-5 border-t border-border-light pt-3"><Skeleton className="h-3 w-24" /></div>
      </div>)}
    </div>
  </div></LoadingSkeleton>
}

export function SkeletonTabs() {
  return <div className="flex h-11 items-center gap-6 border-b border-border-light">
    {[20, 16, 24].map((width) => <Skeleton key={width} className={`h-4 ${width === 20 ? 'w-20' : width === 16 ? 'w-16' : 'w-24'}`} />)}
  </div>
}

export function EditorSkeleton({ lines = 12 }: { lines?: number }) {
  return <LoadingSkeleton>
    <div className="overflow-hidden rounded-lg bg-fill-weak">
      <div className="flex min-h-10 items-center justify-between gap-3 px-3.5">
        <Skeleton className="h-4 w-40 max-w-full" /><Skeleton className="h-6 w-14 shrink-0" />
      </div>
      <div className="space-y-2 px-3.5 py-3">
        {Array.from({ length: lines }, (_, i) => <div key={i} className="flex h-3.5 items-center gap-5">
          <Skeleton className="h-2.5 w-3 shrink-0" />
          <Skeleton className={`h-2.5 ${['w-1/3', 'w-2/3', 'w-1/2', 'w-2/5'][i % 4]}`} />
        </div>)}
      </div>
    </div>
  </LoadingSkeleton>
}

export function ConfigEditorSkeleton() {
  return <div className="flex min-w-0 flex-col gap-5">
    <LoadingSkeleton><SkeletonTabs /></LoadingSkeleton>
    <div className="flex flex-col gap-4">
      <LoadingSkeleton><div className="rounded-md border border-border-light bg-fill-weak px-3 py-2"><Skeleton className="h-4 w-full max-w-xl" /></div></LoadingSkeleton>
      <div className="flex flex-col gap-2">
        <LoadingSkeleton><div className="flex items-center gap-2"><Skeleton className="size-4" /><Skeleton className="h-6 w-32" /><Skeleton className="h-5 w-12" /></div></LoadingSkeleton>
        <EditorSkeleton />
        <LoadingSkeleton><div className="flex flex-wrap items-center justify-between gap-3"><Skeleton className="h-4 w-48" /><Skeleton className="h-9 w-28 rounded-md" /></div></LoadingSkeleton>
      </div>
    </div>
  </div>
}

export function ListSkeleton({ rows = 4 }: { rows?: number }) {
  return <LoadingSkeleton><div className="divide-y divide-border-light">
    {Array.from({ length: rows }, (_, i) => <div key={i} className="flex min-h-16 items-center justify-between gap-3 px-3.5 py-3">
      <div className="min-w-0 flex-1 space-y-2"><Skeleton className="h-4 w-32 max-w-full" /><Skeleton className="h-3 w-56 max-w-full" /></div>
      <Skeleton className="h-8 w-20 shrink-0 rounded-md" />
    </div>)}
  </div></LoadingSkeleton>
}

export function TableSkeleton({ rows = 4, cols = 4 }: { rows?: number; cols?: number }) {
  return (
    <LoadingSkeleton className="py-1">
      <div className="flex h-9 items-center gap-4 rounded-full bg-bg px-3 sm:px-4">
        {Array.from({ length: cols }, (_, j) => <Skeleton key={j} className={cn('h-3 min-w-0 flex-1', j > 1 && 'hidden sm:block')} />)}
      </div>
      {Array.from({ length: rows }, (_, i) => (
        <div key={i} className="flex h-[52px] items-center gap-4 border-b border-border-light px-3 last:border-0 sm:px-4">
          {Array.from({ length: cols }, (_, j) => (
            <div key={j} className={cn('min-w-0 flex-1', j > 1 && 'hidden sm:block')}><Skeleton className={j === 0 ? 'h-3 w-4/5' : 'h-3 w-3/5'} /></div>
          ))}
        </div>
      ))}
    </LoadingSkeleton>
  )
}
