import { useQueries, useQuery } from '@tanstack/react-query'
import { q } from '@/lib/queries'
import type { Org } from '@/lib/types'
import { cn, fmtCpu, fmtMem } from '@/lib/utils'
import { useT } from '@/i18n'
import { Skeleton } from './ui/feedback'

// Built-in limits of internal/panel/quota (an org field of 0 means "platform default"; a panel
// may override these with its own defaults, which the API does not expose yet).
export const BUILTIN_QUOTA = { max_services: 50, max_memory_mb: 32768, max_cpu_milli: 32000, max_previews: 10 }

/**
 * The org's configured footprint, summed the same way the API checks it: every service counts
 * replicas × per-instance limits; previews count when awake (not sleeping, not deleted).
 */
export function useQuotaUsage(org: string) {
  const projects = useQuery(q.projects(org))
  const ids = projects.data?.items.map((p) => p.id) ?? []
  const services = useQueries({ queries: ids.map((p) => q.services(org, p)) })
  const envs = useQueries({ queries: ids.map((p) => q.environments(org, p)) })
  const ready = projects.isSuccess && services.every((s) => s.isSuccess) && envs.every((e) => e.isSuccess)
  let count = 0
  let mem = 0
  let cpu = 0
  for (const s of services) {
    for (const svc of s.data?.items ?? []) {
      const r = Math.max(1, svc.replicas)
      count++
      mem += r * svc.resources.memory_mb
      cpu += r * svc.resources.cpu_milli
    }
  }
  const previews = envs.reduce(
    (n, e) => n + (e.data?.items.filter((x) => x.kind === 'preview' && (x.status === 'active' || x.status === 'pending_approval')).length ?? 0),
    0,
  )
  return { ready, services: count, memory_mb: mem, cpu_milli: cpu, previews }
}

function Meter({ label, used, limit, fmt, isDefault }: { label: string; used: number; limit: number; fmt: (n: number) => string; isDefault: boolean }) {
  const t = useT()
  const pct = limit > 0 ? Math.min(100, (used / limit) * 100) : 0
  const tone = pct >= 90 ? 'bg-danger' : pct >= 75 ? 'bg-warning' : 'bg-primary'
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
        role="meter"
        aria-label={label}
        aria-valuemin={0}
        aria-valuemax={limit}
        aria-valuenow={used}
      >
        <div className={cn('h-full rounded-full transition-[width] duration-500', tone)} style={{ width: `${pct}%` }} />
      </div>
    </div>
  )
}

export function QuotaUsage({ org, limits }: { org: string; limits: Org }) {
  const t = useT()
  const u = useQuotaUsage(org)
  const eff = (k: keyof typeof BUILTIN_QUOTA) => ({ limit: limits[k] > 0 ? limits[k] : BUILTIN_QUOTA[k], isDefault: !(limits[k] > 0) })
  if (!u.ready) {
    return (
      <div className="grid gap-5 sm:grid-cols-2">
        {[0, 1, 2, 3].map((i) => (
          <div key={i} className="flex flex-col gap-2">
            <Skeleton className="h-4 w-32" />
            <Skeleton className="h-1.5 w-full" />
          </div>
        ))}
      </div>
    )
  }
  const n = (x: number) => String(x)
  return (
    <div className="flex flex-col gap-4">
      <div className="grid gap-x-8 gap-y-5 sm:grid-cols-2" data-testid="quota-usage">
        <Meter label={t.quota.services} used={u.services} fmt={n} {...eff('max_services')} />
        <Meter label={t.quota.previews} used={u.previews} fmt={n} {...eff('max_previews')} />
        <Meter label={t.quota.memory} used={u.memory_mb} fmt={fmtMem} {...eff('max_memory_mb')} />
        <Meter label={t.quota.cpu} used={u.cpu_milli} fmt={(x) => `${fmtCpu(x)} ${t.metrics.cores}`} {...eff('max_cpu_milli')} />
      </div>
      <p className="font-desc text-xs text-description">{t.quota.footprintHint}</p>
    </div>
  )
}
