import { Link, createFileRoute } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { ArrowUpRight } from 'lucide-react'
import { q } from '@/lib/queries'
import { statusKey } from '@/lib/release'
import { shortId } from '@/lib/utils'
import { fmtDateTime, useLang, useT } from '@/i18n'
import { useReleaseText } from '@/i18n/release'
import { pageDefaults } from '@/components/route-defaults'
import { ErrorState, Mono, PageHeader } from '@/components/common'
import { ApprovalsPanel } from '@/components/release'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'

export const Route = createFileRoute('/o/$org/approvals/$deployment')({
  ...pageDefaults,
  component: ApprovalDeepLinkPage,
})

function ApprovalDeepLinkPage() {
  const t = useT()
  const r = useReleaseText()
  const lang = useLang()
  const { org, deployment } = Route.useParams()
  const detailQ = useQuery(q.deployment(org, deployment))

  if (detailQ.isPending) return <SettingsSkeleton variant="list" />
  if (detailQ.isError) return <ErrorState error={detailQ.error} onRetry={() => void detailQ.refetch()} />

  const dep = detailQ.data.deployment
  const key = statusKey(dep)

  return (
    <>
      <PageHeader
        title={r.approvals.title}
        description={dep.commit_message || dep.image || shortId(dep.id)}
        actions={
          <Button asChild size="sm" variant="secondary">
            <Link to="/o/$org/services/$service/deployments/$deployment" params={{ org, service: dep.service_id, deployment: dep.id }}>
              {r.policy.openDeployment}
              <ArrowUpRight />
            </Link>
          </Button>
        }
      />
      <div className="flex flex-col gap-6">
        <div className="flex flex-wrap items-center justify-between gap-3 rounded-lg bg-fill-weak px-4 py-3">
          <div className="flex flex-wrap items-center gap-2">
            <Mono className="text-sm text-title">{dep.id}</Mono>
            <Badge tone={dep.awaiting_approval ? 'warn' : dep.status === 'live' ? 'ok' : dep.status === 'failed' || dep.status === 'cancelled' ? 'danger' : 'neutral'}>
              {t.status[key] ?? key}
            </Badge>
            {dep.commit_sha && <Mono className="text-xs text-description">{dep.commit_sha.slice(0, 7)}</Mono>}
          </div>
          <span className="font-desc text-xs text-description">{fmtDateTime(lang, dep.created_at)}</span>
        </div>
        {dep.awaiting_approval ? (
          <ApprovalsPanel org={org} dep={dep} hideTitle />
        ) : (
          <div className="rounded-lg bg-fill-weak px-4 py-4">
            <p className="font-desc text-sm text-description">
              {t.status[key] ?? key}
              {dep.error ? ` — ${dep.error}` : ''}
            </p>
          </div>
        )}
      </div>
    </>
  )
}
