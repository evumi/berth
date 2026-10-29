import { useQuery } from '@tanstack/react-query'
import { Database } from 'lucide-react'
import { q } from '@/lib/queries'
import { useT } from '@/i18n'
import { Card, CardHeader } from '@/components/ui/card'
import { Callout, Skeleton } from '@/components/ui/feedback'

export function DatabaseMembers({ org, service, environment }: { org: string; service: string; environment: string }) {
  const t = useT()
  const members = useQuery({ ...q.databaseMembers(org, service, environment), refetchInterval: 15000 })
  return (
    <Card className="min-w-0 rounded-xl">
      <CardHeader icon={<Database />} title={t.cluster.title} />
      <div className="px-5 pb-5">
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
      </div>
    </Card>
  )
}
