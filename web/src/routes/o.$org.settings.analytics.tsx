import * as React from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { qk } from '@/lib/queries'
import type { AnalyticsConnection, AnalyticsProvider } from '@/lib/types'
import { useT } from '@/i18n'
import { can, toastError, useOrgRole } from '@/components/shell'
import { ErrorState } from '@/components/common'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { ConfirmDialog } from '@/components/confirm'
import { Button } from '@/components/ui/button'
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

  return <section className="flex flex-col gap-5 rounded-lg bg-surface-medium p-5 shadow-xs sm:p-6">
    <div className="flex flex-col gap-1">
      <h2 className="text-2xl font-medium text-title">{t.orgSettings.tabs.analytics}</h2>
      <p className="text-sm text-description">{a.subtitle}</p>
    </div>
    {!owner && <Callout>{a.ownerOnly}</Callout>}

    <div className="flex flex-col gap-2">
      <h3 className="text-sm font-medium text-title">{a.providers}</h3>
      {providers.data.items.length === 0 && <p className="text-sm text-description">{a.providersEmpty}</p>}
      {providers.data.items.map(p => <div key={p.id} className="flex flex-wrap items-center justify-between gap-3 border-b border-border-light py-3">
        <div className="min-w-0">
          <div className="font-medium text-title">{p.name}</div>
          <p className="break-all font-mono text-sm text-description">{p.app_url}</p>
          <p className="text-xs text-description">{a.kind[p.kind]} · {a.providerStatus[p.status]}</p>
        </div>
        {owner && <Button variant="danger" onClick={() => setRemoving({ kind: 'provider', item: p })}>{a.remove}</Button>}
      </div>)}
    </div>

    <div className="flex flex-col gap-2">
      <h3 className="text-sm font-medium text-title">{a.connections}</h3>
      {connections.data.items.length === 0 && <p className="text-sm text-description">{a.connectionsEmpty}</p>}
      {connections.data.items.map(c => <div key={c.id} className="flex flex-wrap items-center justify-between gap-3 border-b border-border-light py-3">
        <div className="min-w-0">
          <div className="font-medium text-title">{c.team_name}</div>
          <p className="text-sm text-description">{c.provider_name} · {a.columns.sites} {c.site_count} · {a.connectionStatus[c.status]}</p>
          <p className="text-xs text-description">{a.columns.grantedBy}: {c.granted_by}</p>
        </div>
        {owner && <Button variant="danger" onClick={() => setRemoving({ kind: 'connection', item: c })}>{a.disconnect}</Button>}
      </div>)}
    </div>

    {removing && <ConfirmDialog
      open
      title={removing.kind === 'provider' ? a.removeProviderTitle : a.disconnectTitle}
      body={<>{removing.kind === 'provider' ? a.removeProviderBody : a.disconnectBody}<p className="mt-2 font-medium">{removing.kind === 'provider' ? removing.item.name : removing.item.team_name}</p></>}
      confirmLabel={removing.kind === 'provider' ? a.remove : a.disconnect}
      danger
      loading={remove.isPending}
      onOpenChange={open => !open && setRemoving(null)}
      onConfirm={() => remove.mutate(removing)}
    />}
  </section>
}
