import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { ScrollText } from 'lucide-react'
import { fmtDateTime, useLang, useT } from '@/i18n'
import type { Deployment } from '@/lib/types'
import { isTerminal } from '@/lib/types'
import { q } from '@/lib/queries'
import { useServiceEnv } from '../service-ctx'
import { DeployStatusBadge, ErrorState } from '../common'
import { useDeploymentDetail, useDeploymentStream } from '../deploy'
import { BuildLogViewer, PrunedNotice } from '../deployment'
import { Card } from '../ui/card'
import { EmptyState, Skeleton } from '../ui/feedback'
import { NativeSelect } from '../ui/input'

export function StaticLogs() {
  const { org, svc, env } = useServiceEnv()
  const t = useT()
  const lang = useLang()
  const [picked, setPicked] = useState('')
  const deps = useQuery(q.deployments(org, svc.id, env.id))
  const items = deps.data?.items ?? []
  const selected =
    items.find((d) => d.id === picked) ?? items.find((d) => !isTerminal(d.status) && !d.awaiting_approval) ?? items[0]
  if (deps.isPending) return <Skeleton className="h-64" />
  if (deps.error) return <ErrorState error={deps.error} onRetry={() => void deps.refetch()} />
  if (!selected) return <EmptyState icon={ScrollText} title={t.staticSite.workbench.waiting} />
  return (
    <Card className="grid min-w-0 grid-cols-1 gap-4">
      <NativeSelect value={selected.id} aria-label={t.deployments.columns.version} onChange={(e) => setPicked(e.target.value)}>
        {items.map((d) => (
          <option key={d.id} value={d.id}>
            {fmtDateTime(lang, d.created_at)} · {t.trigger[d.trigger] ?? d.trigger} · {d.id}
          </option>
        ))}
      </NativeSelect>
      <VersionLog org={org} summary={selected} key={selected.id} />
    </Card>
  )
}

function VersionLog({ org, summary }: { org: string; summary: Deployment }) {
  const t = useT()
  const detail = useDeploymentDetail(org, summary.id)
  const dep = detail.data?.deployment ?? summary
  const { log, active, conn } = useDeploymentStream(org, dep)
  const stored = useQuery({ ...q.buildLog(org, dep.id), enabled: !dep.logs_pruned && !active })
  const text = active ? log : stored.data
  return (
    <>
      <div className="flex min-w-0 flex-wrap items-center gap-2 text-sm text-description">
        <DeployStatusBadge status={dep.status} />
        {active && (
          <span role="status">
            {conn === 'lost' ? t.deployments.reconnecting : conn === 'polling' ? t.deployments.polling : t.deployments.streaming}
          </span>
        )}
        {dep.commit_message && (
          <span className="min-w-0 truncate" title={dep.commit_message}>
            {dep.commit_message}
          </span>
        )}
      </div>
      {dep.logs_pruned ? (
        <PrunedNotice />
      ) : stored.error ? (
        <ErrorState error={stored.error} onRetry={() => void stored.refetch()} />
      ) : text ? (
        <BuildLogViewer depId={dep.id} text={text} className="max-h-[60vh] min-h-40" />
      ) : active || stored.isPending ? (
        <Skeleton className="h-40" />
      ) : (
        <EmptyState icon={ScrollText} title={t.deployments.noDeployLog} />
      )}
    </>
  )
}
