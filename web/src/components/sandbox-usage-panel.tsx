import * as React from 'react'
import { useQuery } from '@tanstack/react-query'
import { BarChart3, Download, RefreshCw } from 'lucide-react'
import { api } from '@/lib/api'
import { q } from '@/lib/queries'
import type { SandboxUsageBucket } from '@/lib/types'
import { useSandboxText } from '@/i18n/sandboxes'
import { ErrorState, Mono } from '@/components/common'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { TableSkeleton } from '@/components/ui/data-table'
import { EmptyState } from '@/components/ui/feedback'
import { NativeSelect } from '@/components/ui/input'

type Granularity = 'day' | 'hour'
type GroupBy = 'org' | 'project' | 'external_user' | 'template' | 'sandbox'

function bucketLabel(b: SandboxUsageBucket, groupBy: GroupBy): string {
  switch (groupBy) {
    case 'project':
      return b.project_id || '—'
    case 'external_user':
      return b.external_user_id || '—'
    case 'template':
      return b.template || '—'
    case 'sandbox':
      return b.sandbox_id || '—'
    default:
      return 'org'
  }
}

export function SandboxUsagePanel({ org }: { org: string }) {
  const st = useSandboxText()
  const [granularity, setGranularity] = React.useState<Granularity>('day')
  const [groupBy, setGroupBy] = React.useState<GroupBy>('external_user')

  const usageQ = useQuery(q.sandboxUsage(org, granularity, groupBy))
  const items = usageQ.data?.items ?? []

  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className="text-sm font-medium text-title">{st.platformOps.usageTitle}</h2>
          <p className="font-desc text-xs text-description">{st.platformOps.usageDesc}</p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <NativeSelect
            inputSize="sm"
            aria-label={st.platformOps.usageGranularity}
            value={granularity}
            onChange={(e) => setGranularity(e.target.value as Granularity)}
            className="w-28"
          >
            <option value="day">day</option>
            <option value="hour">hour</option>
          </NativeSelect>
          <NativeSelect
            inputSize="sm"
            aria-label={st.platformOps.usageGroupBy}
            value={groupBy}
            onChange={(e) => setGroupBy(e.target.value as GroupBy)}
            className="w-40"
          >
            <option value="org">org</option>
            <option value="project">project</option>
            <option value="external_user">external_user</option>
            <option value="template">template</option>
            <option value="sandbox">sandbox</option>
          </NativeSelect>
          <a
            href={api.sandboxUsageExportUrl(org, 'csv')}
            className="inline-flex h-8 items-center gap-1.5 rounded-lg border border-border-light bg-surface px-2.5 text-xs font-medium text-title hover:bg-fill-weak"
          >
            <Download className="size-3.5" />
            {st.platformOps.usageExportCsv}
          </a>
          <a
            href={api.sandboxUsageExportUrl(org, 'ndjson')}
            className="inline-flex h-8 items-center gap-1.5 rounded-lg border border-border-light bg-surface px-2.5 text-xs font-medium text-title hover:bg-fill-weak"
          >
            <Download className="size-3.5" />
            {st.platformOps.usageExportNdjson}
          </a>
          <Button
            type="button"
            size="sm"
            variant="ghost"
            loading={usageQ.isFetching && !usageQ.isPending}
            onClick={() => void usageQ.refetch()}
          >
            <RefreshCw />
            {st.refresh}
          </Button>
        </div>
      </div>

      {usageQ.isPending ? (
        <TableSkeleton rows={4} cols={5} />
      ) : usageQ.isError ? (
        <ErrorState error={usageQ.error} onRetry={() => void usageQ.refetch()} />
      ) : items.length === 0 ? (
        <EmptyState
          icon={BarChart3}
          title={st.platformOps.usageTitle}
          body={st.platformOps.usageEmpty}
        />
      ) : (
        <Card className="overflow-x-auto p-0">
          <table className="w-full text-left text-xs">
            <thead className="border-b border-border-light bg-fill-weak/50 font-mono text-[11px] uppercase text-description">
              <tr>
                <th className="px-4 py-2.5">{st.platformOps.usageColBucket}</th>
                <th className="px-4 py-2.5">{st.platformOps.usageColGroup}</th>
                <th className="px-4 py-2.5 text-right">{st.platformOps.usageColCompute}</th>
                <th className="px-4 py-2.5 text-right">{st.platformOps.usageColStorage}</th>
                <th className="px-4 py-2.5 text-right">{st.platformOps.usageColExecs}</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-border-light font-mono tabular-nums">
              {items.map((row, i) => (
                <tr key={`${row.bucket ?? ''}-${bucketLabel(row, groupBy)}-${i}`} className="hover:bg-fill-weak/40">
                  <td className="px-4 py-2.5 text-title">{row.bucket || '—'}</td>
                  <td className="px-4 py-2.5 text-subtitle">
                    <Mono>{bucketLabel(row, groupBy)}</Mono>
                  </td>
                  <td className="px-4 py-2.5 text-right text-title">
                    {row.vcpu_seconds.toFixed(1)}s / {row.memory_gib_seconds.toFixed(1)} GiB·s
                  </td>
                  <td className="px-4 py-2.5 text-right text-subtitle">{row.storage_gib_hours.toFixed(3)} GiB·h</td>
                  <td className="px-4 py-2.5 text-right text-title">{row.exec_count}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </Card>
      )}
    </div>
  )
}
