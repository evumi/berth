import type { ReactNode } from 'react'
import { useT } from '@/i18n'
import { Skeleton } from './ui/feedback'

export function LoadingSkeleton({ children, className = '' }: { children: ReactNode; className?: string }) {
  const t = useT()
  return <div role="status" aria-label={t.common.loading} aria-busy="true" className={`min-w-0 ${className}`}>
    <span className="sr-only">{t.common.loading}</span>
    <div aria-hidden>{children}</div>
  </div>
}

export function AnalyticsSkeleton() {
  return <LoadingSkeleton>
    <div className="space-y-4">
      <div className="flex items-center justify-between gap-4"><Skeleton className="h-5 w-24" /><Skeleton className="h-8 w-32 rounded-md" /></div>
      <div className="rounded-lg border border-border-light p-4">
        <div className="grid grid-cols-2 gap-5 sm:grid-cols-3 lg:grid-cols-6">
          {Array.from({ length: 6 }, (_, i) => <div key={i} className="space-y-2"><Skeleton className="h-3 w-20 max-w-full" /><Skeleton className="h-6 w-14" /></div>)}
        </div>
        <div className="mt-6 flex h-40 flex-col justify-between" aria-hidden>
          {[0, 1, 2, 3].map((i) => <div key={i} className="border-b border-border-light" />)}
        </div>
      </div>
      <div className="grid gap-4 md:grid-cols-2">
        {Array.from({ length: 4 }, (_, i) => <div key={i} className="space-y-4 rounded-lg border border-border-light p-4">
          <Skeleton className="h-4 w-24" />
          {Array.from({ length: 3 }, (_, row) => <div key={row} className="flex justify-between gap-4"><Skeleton className="h-3 w-28" /><Skeleton className="h-3 w-10" /></div>)}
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
