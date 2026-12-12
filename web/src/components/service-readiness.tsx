import { useQuery } from '@tanstack/react-query'
import { CircleCheck, Info, ShieldCheck, TriangleAlert } from 'lucide-react'
import { q } from '@/lib/queries'
import { useT } from '@/i18n'
import { useWorkerText } from './worker/text'
import { SEC_HEAD } from './project-settings'
import { Card, CardHeader } from './ui/card'
import { Skeleton } from './ui/feedback'
import { ErrorState } from './common'

/** legacyWorkerVolume: a Worker still carrying its old /data volume, which keeps it on one replica with recreate deploys. */
export function Readiness({
  org,
  service,
  database,
  worker,
  legacyWorkerVolume,
}: {
  org: string
  service: string
  database: boolean
  worker: boolean
  legacyWorkerVolume: boolean
}) {
  const t = useT()
  const w = useWorkerText()
  const { data, isPending, error, refetch } = useQuery(q.check(org, service))
  const hints = data?.items ?? []
  return (
    <Card>
      <CardHeader className={SEC_HEAD} icon={<ShieldCheck />} title={worker ? w.runtimeTitle : t.service.readiness} />
      <div className="flex flex-col gap-2.5 pt-3">
        {isPending ? (
          <>
            <Skeleton className="h-4 w-full" />
            <Skeleton className="h-4 w-3/4" />
          </>
        ) : error ? (
          <ErrorState error={error} onRetry={() => void refetch()} />
        ) : hints.length === 0 ? (
          <div className="flex items-start gap-2 font-desc text-sm text-subtitle">
            <CircleCheck className="mt-0.5 size-4 shrink-0 text-success" />
            {t.service.readinessOk}
          </div>
        ) : (
          hints.map((h) => (
            <div key={h.code} className="flex items-start gap-2 font-desc text-sm">
              {h.level === 'warn' ? (
                <TriangleAlert className="mt-0.5 size-4 shrink-0 text-warning-fg" />
              ) : (
                <Info className="mt-0.5 size-4 shrink-0 text-description" />
              )}
              <span className={h.level === 'warn' ? 'text-body' : 'text-description'}>
                {(legacyWorkerVolume &&
                  ['stateful_recreate', 'single_replica_recreate', 'recreate_downtime'].includes(h.code) &&
                  w.runtimeHint) ||
                  (database && t.hints[`${h.code}_db`]) ||
                  t.hints[h.code] ||
                  h.message}
              </span>
            </div>
          ))
        )}
      </div>
    </Card>
  )
}
