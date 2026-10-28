import * as React from 'react'
import type { InfiniteData, UseInfiniteQueryResult } from '@tanstack/react-query'
import type { List } from '@/lib/types'
import { useT } from '@/i18n'
import { Button } from './button'

type CursorQuery<T> = Pick<UseInfiniteQueryResult<InfiniteData<List<T>>>, 'data' | 'isFetching' | 'isError' | 'fetchNextPage'>

/** Keep cursor batches cached, but render only the selected page. */
export function useCursorPagination<T>(query: CursorQuery<T>, scope: string) {
  const [selection, setSelection] = React.useState({ scope, index: 0 })
  if (selection.scope !== scope) setSelection({ scope, index: 0 })
  const pages = query.data?.pages ?? []
  let index = Math.min(selection.scope === scope ? selection.index : 0, Math.max(0, pages.length - 1))
  // Full audit pages can advertise an empty successor; deletion can empty a KV page.
  // Empty SCAN batches with a successor remain navigable.
  while (index > 0 && pages[index]?.items.length === 0 && !pages[index]?.next) index--
  React.useEffect(() => {
    if (!query.isFetching && !query.isError && query.data && selection.scope === scope && index !== selection.index) {
      setSelection({ scope, index })
    }
  }, [query.isFetching, query.isError, query.data, selection, scope, index])
  const current = pages[index]
  const following = pages[index + 1]
  const hasNext = !!current?.next && (!following || following.items.length > 0 || !!following.next)
  return {
    items: current?.items ?? [],
    page: index + 1,
    hasPrevious: index > 0,
    hasNext,
    previous: () => {
      if (!query.isFetching && index > 0) setSelection({ scope, index: index - 1 })
    },
    next: () => {
      if (query.isFetching || !hasNext) return
      // No async state callback: an old scope's response cannot move the new scope's page.
      setSelection({ scope, index: index + 1 })
      if (!following) void query.fetchNextPage()
    },
  }
}

export function Pagination({ page, hasPrevious, hasNext, loading, onPrevious, onNext }: {
  page: number
  hasPrevious: boolean
  hasNext: boolean
  loading: boolean
  onPrevious: () => void
  onNext: () => void
}) {
  const t = useT()
  return (
    <nav aria-label={t.common.pagination.label} aria-busy={loading} className="flex flex-wrap items-center justify-between gap-3 border-t border-border-light px-4 py-3">
      <span aria-live="polite" aria-atomic="true" className="font-desc text-sm tabular-nums text-description">{t.common.pagination.page(page)}</span>
      <div className="flex items-center gap-1">
        <Button size="sm" className="max-sm:min-h-10" disabled={!hasPrevious || loading} onClick={onPrevious}>{t.common.pagination.previous}</Button>
        <Button size="sm" className="max-sm:min-h-10" disabled={!hasNext || loading} loading={loading} onClick={onNext}>{t.common.pagination.next}</Button>
      </div>
    </nav>
  )
}
