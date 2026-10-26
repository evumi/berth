import * as React from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { useInfiniteQuery, useQuery } from '@tanstack/react-query'
import { ScrollText } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { AuditEntry } from '@/lib/types'
import { shortId } from '@/lib/utils'
import { useLang, useT, fmtDateTime, relTime } from '@/i18n'
import { ErrorState, Mono, PageHeader } from '@/components/common'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { DataTable, TableSkeleton, columnHelper } from '@/components/ui/data-table'
import { EmptyState } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/audit')({
  component: AuditPage,
})

const col = columnHelper<AuditEntry>()

function AuditPage() {
  const t = useT()
  const lang = useLang()
  const { org } = Route.useParams()
  const members = useQuery(q.members(org))
  const name = (id: string) => members.data?.items.find((m) => m.user.id === id)?.user.name ?? shortId(id)
  const log = useInfiniteQuery({
    queryKey: qk.audit(org),
    queryFn: ({ pageParam }) => api.audit(org, pageParam || undefined),
    initialPageParam: '',
    getNextPageParam: (last) => last.next || undefined,
    retry: false,
  })
  const items = React.useMemo(() => log.data?.pages.flatMap((p) => p.items) ?? [], [log.data])
  const columns = React.useMemo(
    () => [
      col.accessor('at', {
        header: t.audit.columns.at,
        cell: (c) => (
          <span className="whitespace-nowrap font-desc text-sm tabular-nums text-description" title={fmtDateTime(lang, c.getValue())}>
            {relTime(lang, c.getValue())}
          </span>
        ),
      }),
      col.accessor('actor_id', { header: t.audit.columns.actor, cell: (c) => <span className="whitespace-nowrap font-sans font-medium text-title">{name(c.getValue())}</span> }),
      col.accessor('action', {
        header: t.audit.columns.action,
        cell: (c) => (
          <div className="min-w-0">
            <div className="font-sans text-sm font-medium text-title">{t.audit.actions[c.getValue()] ?? c.getValue()}</div>
            <Mono className="text-[11px] text-description">{c.getValue()}</Mono>
            {/* The target column is hidden on phones; its id stays under the action. */}
            <Mono className="mt-0.5 block max-w-[14rem] truncate text-[11px] text-subtitle sm:hidden">{c.row.original.target}</Mono>
          </div>
        ),
      }),
      col.accessor('target', {
        header: t.audit.columns.target,
        cell: (c) => {
          const meta = c.row.original.meta
          return (
            <div className="min-w-0">
              <span className="inline-block max-w-full truncate rounded-xs bg-fill-weak px-1.5 py-px font-mono text-xs font-medium text-subtitle">
                {c.getValue()}
              </span>
              {meta && <div className="mt-0.5 max-w-xs truncate font-mono text-[11px] text-description">{meta}</div>}
            </div>
          )
        },
      }),
    ],
    [t, lang, members.data],
  )

  const forbidden = log.error instanceof ApiError && (log.error.status === 403 || log.error.status === 404)
  return (
    <>
      <PageHeader title={t.audit.title} description={t.audit.subtitle} />
      {forbidden ? (
        <EmptyState icon={ScrollText} title={t.audit.ownerOnly} />
      ) : log.isError ? (
        <ErrorState error={log.error} onRetry={() => log.refetch()} />
      ) : (
        <Card>
          {log.isPending ? (
            <TableSkeleton rows={6} />
          ) : items.length === 0 ? (
            <EmptyState icon={ScrollText} title={t.audit.emptyTitle} body={t.audit.emptyBody} />
          ) : (
            <>
              <DataTable
                columns={columns}
                data={items}
                getRowId={(a) => a.id}
                meta={{ at: { className: 'w-0' }, target: { hideOnMobile: true } }}
              />
              {log.hasNextPage && (
                <div className="flex justify-center border-t border-border-light p-3">
                  <Button size="sm" loading={log.isFetchingNextPage} onClick={() => log.fetchNextPage()}>
                    {t.audit.loadMore}
                  </Button>
                </div>
              )}
            </>
          )}
        </Card>
      )}
    </>
  )
}
