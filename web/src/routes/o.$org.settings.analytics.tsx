import * as React from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { qk } from '@/lib/queries'
import type { AnalyticsConnection, AnalyticsProvider } from '@/lib/types'
import { useT } from '@/i18n'
import { toastError } from '@/components/toast-error'
import { can, useOrgRole } from '@/components/shell'
import { ErrorState } from '@/components/common'
import { SEC_BODY, SEC_HEAD } from '@/components/project-settings'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { ConfirmDialog } from '@/components/confirm'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardHeader } from '@/components/ui/card'
import { Callout, toast } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/settings/analytics')({ component: AnalyticsServices })

type Removal = { kind: 'provider'; item: AnalyticsProvider } | { kind: 'connection'; item: AnalyticsConnection }

function AnalyticsServices() {
  const { org } = Route.useParams()
  const t = useT()
  const a = t.analyticsSettings
  const owner = can(useOrgRole(org), 'owner')
  const qc = useQueryClient()
  const providers = useQuery({ queryKey: qk.analyticsProviders(org), queryFn: () => api.analyticsProviders(org) })
  const connections = useQuery({ queryKey: qk.analyticsConnections(org), queryFn: () => api.analyticsConnections(org) })
  const [removing, setRemoving] = React.useState<Removal | null>(null)
  const remove = useMutation({
    mutationFn: (target: Removal) =>
      target.kind === 'provider' ? api.deleteAnalyticsProvider(org, target.item.id) : api.deleteAnalyticsConnection(org, target.item.id),
    onSuccess: (_, target) => {
      setRemoving(null)
      void qc.invalidateQueries({ queryKey: ['org', org, 'analytics'] })
      toast(target.kind === 'provider' ? a.removed : a.disconnected)
    },
    onError: (e) => toastError(t, e),
  })

  if (providers.isPending || connections.isPending) return <SettingsSkeleton variant="list" />
  if (providers.isError) return <ErrorState error={providers.error} onRetry={() => void providers.refetch()} />
  if (connections.isError) return <ErrorState error={connections.error} onRetry={() => void connections.refetch()} />

  return (
    <div className="flex min-w-0 flex-col gap-8">
      {!owner && <Callout>{a.ownerOnly}</Callout>}

      <Card>
        <CardHeader className={SEC_HEAD} title={a.providers} />
        <CardBody className={SEC_BODY}>
          {providers.data.items.length === 0 ? (
            <p className="rounded-lg bg-fill-weak px-4 py-5 text-center font-desc text-sm text-description">{a.providersEmpty}</p>
          ) : (
            <ul className="divide-y divide-border-light">
              {providers.data.items.map((p) => (
                <li key={p.id} className="flex flex-wrap items-center justify-between gap-3 py-3 first:pt-0 last:pb-0">
                  <div className="min-w-0">
                    <div className="font-medium text-title">{p.name}</div>
                    <p className="break-all font-mono text-sm text-description">{p.app_url}</p>
                    <p className="mt-0.5 font-desc text-xs text-description">
                      {a.kind[p.kind]} · {a.providerStatus[p.status]}
                    </p>
                  </div>
                  {owner && (
                    <Button size="sm" variant="danger-ghost" onClick={() => setRemoving({ kind: 'provider', item: p })}>
                      {a.remove}
                    </Button>
                  )}
                </li>
              ))}
            </ul>
          )}
        </CardBody>
      </Card>

      <Card>
        <CardHeader className={SEC_HEAD} title={a.connections} />
        <CardBody className={SEC_BODY}>
          {connections.data.items.length === 0 ? (
            <p className="rounded-lg bg-fill-weak px-4 py-5 text-center font-desc text-sm text-description">{a.connectionsEmpty}</p>
          ) : (
            <ul className="divide-y divide-border-light">
              {connections.data.items.map((c) => (
                <li key={c.id} className="flex flex-wrap items-center justify-between gap-3 py-3 first:pt-0 last:pb-0">
                  <div className="min-w-0">
                    <div className="font-medium text-title">{c.team_name}</div>
                    <p className="font-desc text-sm text-description">
                      {c.provider_name} · {a.columns.sites} {c.site_count} · {a.connectionStatus[c.status]}
                    </p>
                    <p className="mt-0.5 font-desc text-xs text-description">
                      {a.columns.grantedBy}: {c.granted_by}
                    </p>
                  </div>
                  {owner && (
                    <Button size="sm" variant="danger-ghost" onClick={() => setRemoving({ kind: 'connection', item: c })}>
                      {a.disconnect}
                    </Button>
                  )}
                </li>
              ))}
            </ul>
          )}
        </CardBody>
      </Card>

      {removing && (
        <ConfirmDialog
          open
          title={removing.kind === 'provider' ? a.removeProviderTitle : a.disconnectTitle}
          body={
            <>
              {removing.kind === 'provider' ? a.removeProviderBody : a.disconnectBody}
              <p className="mt-2 font-medium text-title">{removing.kind === 'provider' ? removing.item.name : removing.item.team_name}</p>
            </>
          }
          confirmLabel={removing.kind === 'provider' ? a.remove : a.disconnect}
          danger
          loading={remove.isPending}
          onOpenChange={(open) => !open && setRemoving(null)}
          onConfirm={() => remove.mutate(removing)}
        />
      )}
    </div>
  )
}
