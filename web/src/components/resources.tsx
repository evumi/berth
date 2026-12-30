import { useQuery } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { q } from '@/lib/queries'
import type { ClusterCapacity, NullableResources, NodeResources } from '@/lib/types'
import { fmtDateTime, useLang, useT } from '@/i18n'
import { ErrorState, NodeStatusBadge } from './common'
import { useMe } from './shell'
import { Badge } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardBody, CardHeader } from './ui/card'
import { Callout, Skeleton } from './ui/feedback'

/** Docker reports binary MiB; preserve millicore precision in the quota/capacity views. */
export const resourceMemory = (mb: number) => mb >= 1024 ? `${Number((mb / 1024).toFixed(2))} GiB` : `${mb} MiB`
export const resourceCPU = (milli: number) => `${milli / 1000} CPU`

export function ResourceTable({ rows }: { rows: { label: string; value: NullableResources }[] }) {
  const t = useT()
  return (
    <table className="w-full table-fixed text-left text-sm tabular-nums">
      <thead className="font-desc text-xs text-description">
        <tr><th className="w-[46%] pb-2 pr-2 font-normal">{t.resources.resource}</th><th className="pb-2 pr-2 font-normal">{t.resources.cpu}</th><th className="pb-2 font-normal">{t.resources.memory}</th></tr>
      </thead>
      <tbody className="divide-y divide-border-light">
        {rows.map(({ label, value }) => (
          <tr key={label}>
            <th className="py-2 pr-2 font-normal text-subtitle">{label}</th>
            <td className="py-2 pr-2 text-title">{value.cpu_milli == null ? t.resources.unknown : resourceCPU(value.cpu_milli)}</td>
            <td className="py-2 text-title" title={value.memory_mb == null ? undefined : `${value.memory_mb} MiB`}>{value.memory_mb == null ? t.resources.unknown : resourceMemory(value.memory_mb)}</td>
          </tr>
        ))}
      </tbody>
    </table>
  )
}

export function CapacitySummary({ capacity }: { capacity: ClusterCapacity }) {
  const t = useT()
  return (
    <div className="flex flex-col gap-3" data-testid="cluster-capacity">
      <p className="font-desc text-sm text-subtitle">{t.resources.eligible(capacity.eligible_nodes)}</p>
      <ResourceTable rows={[
        { label: t.resources.hardware, value: capacity.hardware },
        { label: t.resources.reserved, value: capacity.reserved },
        { label: t.resources.allocatable, value: capacity.allocatable },
      ]} />
      {capacity.memory_used_mb != null && capacity.memory_free_mb != null && capacity.eligible_nodes > 0 && (
        <p className="font-desc text-sm text-subtitle" data-testid="measured-memory">{t.resources.measuredCluster(resourceMemory(capacity.memory_used_mb), resourceMemory(capacity.memory_free_mb))}</p>
      )}
      {capacity.unknown_nodes > 0 && <Callout>{t.resources.unknownNodes(capacity.unknown_nodes)}</Callout>}
      {(capacity.planning_nodes ?? 0) > capacity.eligible_nodes && <Callout>{t.resources.notSchedulableNow((capacity.planning_nodes ?? 0) - capacity.eligible_nodes)}</Callout>}
      <p className="font-desc text-xs text-description">{t.resources.reserveHint(capacity.reserve_percent)}</p>
    </div>
  )
}

export function SettingsCapacity({ org, capacity }: { org: string; capacity: ClusterCapacity & { at: string } }) {
  const t = useT()
  const lang = useLang()
  const me = useMe()
  return (
    <section className="mt-5 flex flex-col gap-4 border-t border-border-light pt-5" aria-label={t.resources.title}>
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h4 className="text-base font-medium text-title">{t.resources.title}</h4>
        {me.platform_admin && <Button asChild size="sm" variant="ghost"><Link to="/o/$org/nodes" params={{ org }} hash="resources">{t.resources.viewNodes}</Link></Button>}
      </div>
      <p className="font-desc text-sm text-description">{t.resources.description}</p>
      <CapacitySummary capacity={capacity} />
      {!me.platform_admin && <p className="font-desc text-xs text-description">{t.resources.adminOnly}</p>}
      <p className="font-desc text-xs text-description">{t.resources.refreshed}: {fmtDateTime(lang, capacity.at)}</p>
    </section>
  )
}

function NodeResourceDetail({ node: n }: { node: NodeResources }) {
  const t = useT()
  const lang = useLang()
  const over = ['cpu_milli', 'memory_mb'].some((key) => {
    const k = key as keyof NullableResources
    return n.allocated[k] != null && n.allocatable[k] != null && n.allocated[k]! > n.allocatable[k]!
  })
  const date = (value: string | null) => value && !value.startsWith('0001-') ? fmtDateTime(lang, value) : t.resources.unknown
  return (
    <details className="group py-4" data-testid={`node-resources-${n.id}`}>
      <summary className="cursor-pointer rounded-sm py-1 text-title outline-none focus-visible:ring-2 focus-visible:ring-primary">
        <span className="ml-1 inline-flex max-w-[calc(100%-2rem)] flex-wrap items-center gap-2 align-middle">
          <span className="break-all font-mono text-sm font-medium">{n.name}</span>
          <NodeStatusBadge status={n.status} />
          <Badge tone={n.schedulable ? 'ok' : 'neutral'}>{n.schedulable ? t.resources.schedulable : t.resources.reasons[n.reason || 'excluded']}</Badge>
        </span>
      </summary>
      <div className="mt-3 flex flex-col gap-3">
        <ResourceTable rows={[
          { label: t.resources.hardware, value: n.hardware },
          { label: t.resources.reserved, value: n.reserved },
          { label: t.resources.allocatable, value: n.allocatable },
          { label: t.resources.allocated, value: n.allocated },
          { label: t.resources.available, value: n.available },
        ]} />
        <p className="font-desc text-xs text-description">{t.resources.cpuLimitTotal(n.cpu_limit_milli == null ? t.resources.unknown : resourceCPU(n.cpu_limit_milli))}</p>
        {over && <Callout>{t.resources.overAllocated}</Callout>}
        <dl className="grid gap-2 font-desc text-xs text-description sm:grid-cols-2">
          <div><dt>{t.resources.reported}</dt><dd className="mt-0.5 text-subtitle">{date(n.capacity_reported_at)}</dd></div>
          <div><dt>{t.resources.lastSeen}</dt><dd className="mt-0.5 text-subtitle">{date(n.last_seen)}</dd></div>
          <div data-testid={`node-memory-${n.id}`}><dt>{t.resources.measuredMemory}</dt><dd className="mt-0.5 text-subtitle">{n.memory_used_mb != null && n.memory_free_mb != null ? t.resources.measuredMemoryValue(resourceMemory(n.memory_used_mb), resourceMemory(n.memory_free_mb)) : t.resources.unknown}</dd></div>
          <div data-testid={`node-disk-${n.id}`}><dt>{t.resources.disk}</dt><dd className="mt-0.5 text-subtitle">{n.disk_total_mb ? t.resources.diskFree(resourceMemory(n.disk_free_mb ?? 0), resourceMemory(n.disk_total_mb)) : t.resources.unknown}</dd></div>
        </dl>
      </div>
    </details>
  )
}

export function NodeResourcePanel() {
  const t = useT()
  const lang = useLang()
  const resources = useQuery({ ...q.nodeResources(), retry: false })
  return (
    <Card id="resources" className="scroll-mt-4">
      <CardHeader title={t.resources.detailTitle} description={t.resources.description} />
      <CardBody>
        {resources.isError ? <ErrorState error={resources.error} onRetry={() => resources.refetch()} /> : !resources.data ? <Skeleton className="h-36" /> : (
          <div className="flex flex-col gap-4">
            <CapacitySummary capacity={resources.data.summary} />
            <ResourceTable rows={[
              { label: t.resources.allocated, value: resources.data.summary.allocated },
              { label: t.resources.available, value: resources.data.summary.available },
            ]} />
            <p className="font-desc text-xs text-description">{t.resources.allocationHint}</p>
            <p className="font-desc text-xs text-description">{t.resources.cpuLimitTotal(resources.data.summary.cpu_limit_milli == null ? t.resources.unknown : resourceCPU(resources.data.summary.cpu_limit_milli))}</p>
            <p className="font-desc text-xs text-description">{t.resources.noRealtime}</p>
            {resources.data.items.length === 0 ? <p className="text-sm text-subtitle">{t.resources.noNodes}</p> : (
              <div className="divide-y divide-border-light border-y border-border-light">{resources.data.items.map((n) => <NodeResourceDetail key={n.id} node={n} />)}</div>
            )}
            <p className="font-desc text-xs text-description">{t.resources.refreshed}: {fmtDateTime(lang, resources.data.at)}</p>
          </div>
        )}
      </CardBody>
    </Card>
  )
}
