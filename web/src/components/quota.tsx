import { useQuery } from '@tanstack/react-query'
import { q } from '@/lib/queries'
import type { Org } from '@/lib/types'
import { cn, fmtBytes } from '@/lib/utils'
import { useT } from '@/i18n'
import { ErrorState } from './common'
import { SettingsCapacity, resourceCPU, resourceMemory } from './resources'
import { Callout, Skeleton } from './ui/feedback'

function Meter({ label, used, limit, fmt, isDefault }: { label: string; used: number; limit: number; fmt: (n: number) => string; isDefault: boolean }) {
  const t = useT()
  const over = used > limit
  const pct = limit > 0 ? Math.min(100, (used / limit) * 100) : used > 0 ? 100 : 0
  const tone = over || pct >= 90 ? 'bg-danger' : pct >= 75 ? 'bg-warning' : 'bg-primary'
  return (
    <div className="flex flex-col gap-2">
      <div className="flex flex-wrap items-baseline justify-between gap-x-3 gap-y-0.5">
        <span className="text-base font-medium text-title">{label}</span>
        <span className="font-desc text-sm tabular-nums text-subtitle">
          {t.quota.of(fmt(used), fmt(limit))}
          {isDefault && <span className="ml-1 text-xs text-description">({t.quota.platformDefault})</span>}
        </span>
      </div>
      <div
        className="h-1.5 overflow-hidden rounded-full bg-fill"
        role={limit > 0 ? 'meter' : undefined}
        aria-label={label}
        aria-valuemin={limit > 0 ? 0 : undefined}
        aria-valuemax={limit > 0 ? limit : undefined}
        aria-valuenow={limit > 0 ? Math.min(used, limit) : undefined}
        aria-valuetext={t.quota.of(fmt(used), fmt(limit))}
      >
        <div className={cn('h-full rounded-full transition-[width] duration-500', tone)} style={{ width: `${pct}%` }} />
      </div>
      {over && <p className="font-desc text-xs text-danger-fg">{t.resources.overQuota} {t.resources.exceededBy(label, fmt(used - limit))}</p>}
    </div>
  )
}

export function QuotaUsage({ org, limits }: { org: string; limits: Org }) {
  const t = useT()
  const query = useQuery(q.quota(org))
  if (query.isError) return <ErrorState error={query.error} onRetry={() => query.refetch()} />
  if (!query.data) {
    return <div className="grid gap-5 sm:grid-cols-2">{[0, 1, 2, 3].map((i) => <div key={i} className="flex flex-col gap-2"><Skeleton className="h-4 w-32" /><Skeleton className="h-1.5 w-full" /></div>)}</div>
  }
  const { usage: u, limits: effective, capacity, cpu_accounting } = query.data
  const cpuUsed = cpu_accounting === 'requests' ? u.cpu_request_milli : u.cpu_milli
  const memRequest = u.memory_request_mb ?? u.memory_mb
  const use = query.data.memory_use
  const eff = (
    k:
      | 'max_services'
      | 'max_memory_mb'
      | 'max_cpu_milli'
      | 'max_previews'
      | 'max_public_ports'
      | 'max_sandboxes'
      | 'max_sandbox_cpu_milli'
      | 'max_sandbox_memory_mb',
  ) => ({ limit: effective[k] ?? 0, isDefault: (limits[k] ?? 0) === 0 })
  const staticLimitBytes = (effective.max_static_mb || 1024) * 1024 * 1024
  const n = (x: number) => String(x)
  // Compare with the planning budget: a worker that is briefly disconnected or cordoned is not
  // a team going over capacity (older panels have no planning field and use allocatable).
  const budget = capacity.planning ?? capacity.allocatable
  const overCapacity = [
    { label: `${t.resources.teamQuota} · ${t.quota.memory}`, amount: effective.max_memory_mb - budget.memory_mb, fmt: resourceMemory },
    { label: `${t.resources.teamQuota} · ${t.quota.cpu}`, amount: effective.max_cpu_milli - budget.cpu_milli, fmt: resourceCPU },
    { label: `${t.resources.configured} · ${t.quota.memory}`, amount: memRequest - budget.memory_mb, fmt: resourceMemory },
    { label: `${t.resources.configured} · ${t.quota.cpu}`, amount: u.cpu_request_milli - budget.cpu_milli, fmt: resourceCPU },
  ].filter((x) => x.amount > 0)
  return (
    <div className="flex flex-col gap-4">
      <p className="font-desc text-sm text-description">{t.resources.quotaHint}</p>
      <div className="grid gap-x-8 gap-y-5 sm:grid-cols-2" data-testid="quota-usage">
        <Meter label={t.quota.services} used={u.services} fmt={n} {...eff('max_services')} />
        <Meter
          label={t.quota.staticSites}
          used={u.static_sites ?? 0}
          fmt={n}
          isDefault={!limits.max_static_sites}
          limit={effective.max_static_sites || query.data.defaults.max_static_sites || 100}
        />
        <Meter label={t.quota.previews} used={u.previews} fmt={n} {...eff('max_previews')} />
        <Meter label={t.quota.publicPorts} used={u.public_ports ?? 0} fmt={n} {...eff('max_public_ports')} />
        <Meter label={t.quota.memoryRequests} used={memRequest} fmt={resourceMemory} {...eff('max_memory_mb')} />
        <Meter label={cpu_accounting === 'requests' ? t.quota.cpuRequests : t.quota.cpuLimits} used={cpuUsed} fmt={resourceCPU} {...eff('max_cpu_milli')} />
        <Meter
          label={t.quota.staticStorage}
          used={u.static_bytes ?? 0}
          limit={staticLimitBytes}
          fmt={fmtBytes}
          isDefault={!limits.max_static_mb}
        />
        <Meter label={t.quota.sandboxes} used={u.sandboxes ?? 0} fmt={n} {...eff('max_sandboxes')} />
        <Meter label={t.quota.sandboxCpu} used={u.sandbox_cpu_milli ?? 0} fmt={resourceCPU} {...eff('max_sandbox_cpu_milli')} />
        <Meter label={t.quota.sandboxMemory} used={u.sandbox_memory_mb ?? 0} fmt={resourceMemory} {...eff('max_sandbox_memory_mb')} />
      </div>
      <p className="font-desc text-xs text-description">{cpu_accounting === 'requests' ? t.quota.requestsHint : t.quota.footprintHint}</p>
      <p className="font-desc text-xs text-description">{t.quota.cpuTotals(resourceCPU(u.cpu_request_milli), resourceCPU(u.cpu_milli))}</p>
      <p className="font-desc text-xs text-description">{t.quota.memoryTotals(resourceMemory(memRequest), resourceMemory(u.memory_mb))}</p>
      {use && (use.reported > 0 || use.instances === 0) && (
        <p className="font-desc text-xs text-description" data-testid="memory-use">
          {use.reported < use.instances ? t.quota.memoryUsedPartial(resourceMemory(use.used_mb), use.reported, use.instances) : t.quota.memoryUsed(resourceMemory(use.used_mb))}
        </p>
      )}
      {overCapacity.length > 0 && <Callout title={t.resources.overCapacity}><ul className="flex flex-col gap-1">{overCapacity.map((x) => <li key={x.label}>{t.resources.exceededBy(x.label, x.fmt(x.amount))}</li>)}</ul></Callout>}
      <SettingsCapacity org={org} capacity={capacity} />
    </div>
  )
}
