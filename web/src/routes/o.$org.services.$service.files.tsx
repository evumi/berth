import { createFileRoute, redirect } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { ArtifactStudio } from '@/components/static-site/studio'
import { FileText } from 'lucide-react'
import { useT } from '@/i18n'
import { q, serviceStatusFor } from '@/lib/queries'
import { useServiceEnv } from '@/components/service-ctx'
import { ErrorState } from '@/components/common'
import { EmptyState, Skeleton } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/services/$service/files')({
  beforeLoad: async ({ context: { queryClient }, params, search: { env } }) => {
    const svc = await queryClient.ensureQueryData(q.service(params.org, params.service))
    if (svc.kind !== 'static')
      throw redirect({ to: '/o/$org/services/$service', params, search: { env }, replace: true })
  },
  component: FilesTab,
})

function FilesTab() {
  const { org, svc, env } = useServiceEnv()
  const w = useT().staticSite.workbench
  const summaries = useQuery(q.services(org, svc.project_id))
  if (summaries.isPending) return <Skeleton className="h-32" />
  if (!summaries.data) return <ErrorState error={summaries.error} onRetry={() => void summaries.refetch()} />
  const summary = summaries.data.items.find((row) => row.id === svc.id)
  const status = summary && serviceStatusFor(summary, env.id)
  const live = status?.live_deployment_id
  if (!live) return <EmptyState icon={FileText} title={w.waiting} />
  return <ArtifactStudio key={svc.id + env.id} live={live} url={status.url} />
}
