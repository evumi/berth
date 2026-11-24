import { useQuery } from '@tanstack/react-query'
import { Database } from 'lucide-react'
import { api } from '@/lib/api'
import { primaryOutsidePreferred } from '@/lib/database-cluster'
import { q, qk } from '@/lib/queries'
import { useT } from '@/i18n'
import { Card, CardHeader } from '@/components/ui/card'
import { Callout, Skeleton } from '@/components/ui/feedback'
import { DatabasePromotion } from '@/components/database-promotion'

export function DatabaseMembers({ org, service, environment, kind, regions }: { org: string; service: string; environment: string; kind?: string; /** The service's deployment regions; the first is where the primary belongs. */ regions?: string[] }) {
  const t = useT()
  const members = useQuery({ ...q.databaseMembers(org, service, environment), refetchInterval: 15000 })
  // Same key and function as the service's region settings, so the plan is fetched once for both.
  const plan = useQuery({ queryKey: qk.placement(org, service, environment), queryFn: () => api.placement(org, service, environment), enabled: !!regions?.length, refetchInterval: 15000 })
  const away = primaryOutsidePreferred(plan.data, regions)
  return (
    <Card className="min-w-0 rounded-xl">
      <CardHeader icon={<Database />} title={t.cluster.title} />
      <div className="pb-5">
        {members.isPending ? <Skeleton className="h-16 w-full" /> : members.isError ? <Callout>{t.cluster.error}</Callout> : !members.data.items.length ? (
          <p className="text-sm text-description">{t.cluster.empty}</p>
        ) : (
          <ul className="divide-y divide-border-light">
            {members.data.items.map((m) => (
              <li key={m.ordinal} className="py-3 text-sm">
                <div className="flex flex-wrap justify-between gap-2 font-medium text-title">
                  <span>#{m.ordinal} · {t.cluster[m.role]}</span>
                  <span>{m.live?.ready ? t.cluster.ready : m.live ? t.cluster.syncing : t.cluster.unavailable}</span>
                </div>
                <p className="mt-1 break-words text-description">{m.node_name || m.node_id}</p>
                {m.live && members.data.lag_unit && (
                  <p className="mt-1 text-description">{t.cluster.lag}: {m.live.lag} {members.data.lag_unit === 'bytes' ? t.cluster.bytes : t.cluster.seconds}</p>
                )}
              </li>
            ))}
          </ul>
        )}
        {away && <p className="mt-3 text-pretty font-desc text-sm text-description" data-testid="primary-away">{t.regions.primaryAway(away.primary || t.regions.noRegion, away.preferred)}</p>}
        {/* PostgreSQL and MySQL do not fail over: with the primary's node offline an owner may promote a replica. */}
        {(kind === 'postgres' || kind === 'mysql') && members.data?.items.some((m) => m.role === 'primary' && !m.node_online) && (
          <DatabasePromotion org={org} service={service} environment={environment} />
        )}
      </div>
    </Card>
  )
}
