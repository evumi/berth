import { DomainDNS, DomainStateBadge } from '@/components/domain-dns'
import { analyticsStateKey } from '@/components/analytics-collection'
import { PublicPortsCard } from '@/components/public-ports'
import { customDomainState } from '@/lib/domain-dns'
import * as React from 'react'
import { Link, createFileRoute } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ChevronRight, ExternalLink, Globe, HeartPulse, Lock, Plus, ShieldAlert, Trash2, TriangleAlert } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk, serviceStatusFor } from '@/lib/queries'
import type { Domain, DomainState } from '@/lib/types'
import { RE } from '@/lib/form'
import { monitorsForHost, monitorUrlForHost } from '@/lib/alerts'
import { fmtDateTime, useLang, useT, errorText } from '@/i18n'
import { toastError } from '@/components/toast-error'
import { canEditArchitecture, canManageMonitorsOrSilences, useEffectiveProjectRole } from '@/components/shell'
import { useServiceEnv } from '@/components/service-ctx'
import { CopyButton, IngressOutageNotice } from '@/components/common'
import { MonitorDialog, useServiceMonitors, type MonitorPrefill } from '@/components/uptime'
import { ConfirmDialog } from '@/components/confirm'
import { SEC_HEAD } from '@/components/project-settings'
import { Badge } from '@/components/ui/badge'
import { Tooltip } from '@/components/ui/menu'
import { Button, Spinner } from '@/components/ui/button'
import { Card, CardHeader } from '@/components/ui/card'
import { Field, Input } from '@/components/ui/input'
import { Callout, EmptyState, Skeleton, toast } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/services/$service/domains')({
  component: DomainsTab,
})

function DomainsTab() {
  const t = useT()
  const lang = useLang()
  const { org, svc, env } = useServiceEnv()
  const effRole = useEffectiveProjectRole(org, svc.project_id)
  const canWrite = canEditArchitecture(effRole)
  const canMonitor = canManageMonitorsOrSilences(effRole)
  const qc = useQueryClient()
  const key = qk.domains(org, svc.id, env.id)
  const domains = useQuery(q.domains(org, svc.id, env.id))
  const { data: list } = useQuery(q.services(org, svc.project_id))
  const summary = list?.items.find((s) => s.id === svc.id)
  const outages = summary ? serviceStatusFor(summary, env.id)?.ingress_outages : undefined
  const [host, setHost] = React.useState('')
  const [deleting, setDeleting] = React.useState<Domain | null>(null)
  const [monitoring, setMonitoring] = React.useState<MonitorPrefill | null>(null)
  // Uptime monitors only make sense for the production addresses (the API links them there).
  const production = env.kind === 'production'
  const monitors = useServiceMonitors(org, svc.id, env.id, production)
  const valid = RE.hostname.test(host.trim())

  const add = useMutation({
    mutationFn: () => api.addDomain(org, svc.id, { environment_id: env.id, hostname: host.trim().toLowerCase() }),
    onSuccess: (d) => {
      toast(t.domains.addOk)
      qc.setQueryData(key, (old: { items: Domain[]; next: string } | undefined) => (old ? { ...old, items: [...old.items, d] } : old))
      setHost('')
      void qc.invalidateQueries({ queryKey: key })
      // The service list's `url` and Evumi's selectable domains come from the service's domains.
      void qc.invalidateQueries({ queryKey: qk.services(org, svc.project_id) })
      void qc.invalidateQueries({ queryKey: analyticsStateKey(org, svc.id) })
      void qc.invalidateQueries({ queryKey: qk.analyticsTracked(org, svc.project_id) })
    },
  })
  const del = useMutation({
    mutationFn: (d: Domain) => api.deleteDomain(org, d.id),
    onSuccess: () => {
      toast(t.domains.deleteOk)
      void qc.invalidateQueries({ queryKey: key })
      void qc.invalidateQueries({ queryKey: qk.services(org, svc.project_id) })
      void qc.invalidateQueries({ queryKey: analyticsStateKey(org, svc.id) })
      void qc.invalidateQueries({ queryKey: qk.analyticsTracked(org, svc.project_id) })
    },
    onError: (e) => toastError(t, e),
    onSettled: () => setDeleting(null),
  })

  const items = [...(domains.data?.items ?? [])].sort((a, b) => Number(b.generated) - Number(a.generated))

  return (
    <div className="flex flex-col gap-6">
      <Card>
        <CardHeader className={SEC_HEAD} icon={<Globe />} title={t.domains.title} description={`${t.domains.subtitle} · ${t.domains.autoRefresh}`} />
        {domains.isPending ? (
          <div className="space-y-3 pt-4">
            <Skeleton className="h-5 w-72 max-w-full" />
            <Skeleton className="h-5 w-56" />
          </div>
        ) : items.length === 0 ? (
          <EmptyState icon={Globe} title={t.domains.emptyTitle} body={t.domains.emptyBody} className="py-10" />
        ) : (
          <ul className="mt-4 divide-y divide-border-light border-t border-border-light">
            {items.map((d) => {
              const monitored = production && monitors.data && monitorsForHost(monitors.data.items, d.hostname).length > 0
              const crossRegion = d.routing?.mode === 'wildcard' && d.routing.cross_region
              return (
                <li key={d.id} className="flex gap-3 py-4">
                  <CertIcon d={d} />
                  <div className="min-w-0 flex-1">
                    <div className="flex items-start gap-3">
                      <div className="min-w-0 flex-1">
                        <a
                          href={`https://${d.hostname}`}
                          target="_blank"
                          rel="noreferrer"
                          className="group inline-flex max-w-full items-center gap-1.5 rounded-xs font-mono text-base font-medium text-title underline-offset-4 hover:underline"
                        >
                          <span className="truncate">{d.hostname}</span>
                          <ExternalLink className="size-3 shrink-0 text-description" />
                        </a>
                        <div className="mt-1 flex flex-wrap items-center gap-x-2 gap-y-1 font-desc text-xs text-description">
                          {customDomainState(d) ? <DomainStateBadge state={customDomainState(d)!} /> : (
                            <Badge tone={d.cert_status === 'failed' ? 'danger' : d.cert_status === 'issued' ? 'ok' : 'warn'}>
                              {t.certStatus[d.cert_status]}
                            </Badge>
                          )}
                          <span>{d.generated ? t.domains.generated : t.domains.custom}</span>
                          {d.routing?.mode === 'nearest' && (
                            <span title={d.routing.addresses ? t.domains.routingNearest(d.routing.addresses.join(', ')) : undefined}>
                              · {t.domains.routingNearestChip}
                            </span>
                          )}
                        </div>
                      </div>
                      <div className="-mr-1.5 -mt-1 flex shrink-0 items-center">
                        {monitored ? (
                          <Tooltip content={t.uptime.monitored}>
                            <Link to="/o/$org/uptime" params={{ org }} aria-label={t.uptime.monitored} className="grid size-8 place-items-center rounded-full text-success-fg transition-colors hover:bg-fill-weak">
                              <HeartPulse className="size-4" />
                            </Link>
                          </Tooltip>
                        ) : (
                          production &&
                          canMonitor &&
                          monitors.isSuccess && (
                            <Tooltip content={t.uptime.monitorDomain}>
                              <Button
                                size="icon-sm"
                                variant="ghost"
                                aria-label={t.uptime.monitorDomainLabel(d.hostname)}
                                onClick={() =>
                                  setMonitoring({
                                    url: monitorUrlForHost(d.hostname),
                                    name: `${svc.name} · ${d.hostname}`,
                                    service_id: svc.id,
                                    environment_id: env.id,
                                    linkedLabel: `${svc.name} (${env.name})`,
                                  })
                                }
                              >
                                <HeartPulse />
                              </Button>
                            </Tooltip>
                          )
                        )}
                        <CopyButton value={`https://${d.hostname}`} />
                        {canWrite && !d.generated && (
                          <Tooltip content={t.common.delete}>
                            <Button size="icon-sm" variant="danger-ghost" onClick={() => setDeleting(d)} aria-label={`${t.common.delete} ${d.hostname}`}>
                              <Trash2 />
                            </Button>
                          </Tooltip>
                        )}
                      </div>
                    </div>
                    {crossRegion && (
                      <p className="mt-2 flex items-start gap-1.5 font-desc text-xs text-warning-fg">
                        <TriangleAlert className="mt-px size-3.5 shrink-0" aria-hidden />
                        <span>
                          {t.domains.routingCrossRegion((d.routing!.remote_ingress ?? []).join(', '))}
                          {d.routing!.placement_dns ? <> {t.domains.routingPending}</> : <> {t.domains.routingWildcard}</>}
                        </span>
                      </p>
                    )}
                    {outages?.some((o) => o.host === d.hostname && !o.until) && <IngressOutageNotice outages={outages} host={d.hostname} className="mt-2" />}
                    {d.certificate && <details className="group mt-2 font-desc text-xs text-description">
                      <summary className="inline-flex cursor-pointer list-none items-center gap-1 rounded-xs text-subtitle hover:text-title [&::-webkit-details-marker]:hidden">
                        <ChevronRight className="size-3 transition-transform group-open:rotate-90" aria-hidden />
                        {t.domains.certificateDetails}
                      </summary>
                      <dl className="mt-2 grid grid-cols-[auto_minmax(0,1fr)] gap-x-3 gap-y-1 pl-4">
                        <dt>{t.domains.issuer}</dt><dd className="break-words">{d.certificate.issuer}</dd>
                        <dt>{t.domains.coveredNames}</dt><dd className="break-all font-mono">{d.certificate.names.join(', ')}</dd>
                        <dt>{t.domains.issuedAt}</dt><dd className="tabular-nums">{fmtDateTime(lang, d.certificate.not_before)}</dd>
                        <dt>{t.domains.expires}</dt><dd className="tabular-nums">{fmtDateTime(lang, d.certificate.not_after)}</dd>
                      </dl>
                      <p className="mt-1 pl-4">{d.certificate.scope==='platform'?t.projectHTTPS.platformTitle:t.projectHTTPS.title} · {d.certificate.wildcard ? t.domains.wildcardCert : t.domains.singleCert}</p>
                    </details>}
                    {!d.generated && <DomainDNS org={org} service={svc.id} domain={d} canWrite={canWrite} />}
                    {d.retry_at && <p className="mt-1 font-desc text-xs tabular-nums text-description">{t.domains.retryAfter}: {fmtDateTime(lang, d.retry_at)}</p>}
                    {d.cert_error && <p className="mt-1.5 font-desc text-xs text-danger-fg [overflow-wrap:anywhere]">{d.cert_error}</p>}
                  </div>
                </li>
              )
            })}
          </ul>
        )}
      </Card>

      {canWrite && (
        <Card className="border-t border-border-light pt-6">
          <CardHeader className={SEC_HEAD} icon={<Plus />} title={t.domains.add} description={t.domains.dnsHint} />
          <form
            className="flex flex-col gap-2 pt-4 sm:flex-row sm:items-start"
            onSubmit={(e) => {
              e.preventDefault()
              if (valid) add.mutate()
            }}
          >
            <Field
              className="flex-1"
              error={host.trim() && !valid ? t.wizard.domainInvalid : add.error ? errorText(t, add.error) : undefined}
            >
              <Input
                placeholder={t.wizard.customDomainPlaceholder}
                value={host}
                onChange={(e) => {
                  add.reset()
                  setHost(e.target.value)
                }}
                aria-label={t.domains.hostname}
                aria-invalid={!!host.trim() && !valid}
                className="font-mono"
              />
            </Field>
            <Button type="submit" variant="primary" size="lg" disabled={!valid} loading={add.isPending}>
              <Plus />
              {t.domains.add}
            </Button>
          </form>
        </Card>
      )}
      {svc.kind !== 'static' && <PublicPortsCard org={org} svc={svc} production={production} canWrite={canWrite} />}
      {!canWrite && <Callout>{t.common.readonlyHint}</Callout>}

      {monitoring && <MonitorDialog org={org} prefill={monitoring} onClose={() => setMonitoring(null)} />}
      <ConfirmDialog
        open={!!deleting}
        onOpenChange={(o) => !o && setDeleting(null)}
        title={t.common.delete}
        body={deleting ? (deleting.dns_auto?.status === 'created' ? `${t.domains.deleteConfirm(deleting.hostname)} ${t.domains.deleteAutoDNS}` : t.domains.deleteConfirm(deleting.hostname)) : ''}
        danger
        confirmLabel={t.common.delete}
        loading={del.isPending}
        onConfirm={() => deleting && del.mutate(deleting)}
      />
    </div>
  )
}

function CertIcon({ d }: { d: Domain }) {
  const cls = 'grid size-8 shrink-0 place-items-center rounded-lg border'
  const state = customDomainState(d)
  if (state) return <StateIcon state={state} cls={cls} />
  if (d.cert_status === 'issued')
    return (
      <span className={`${cls} border-success-border bg-success-bg text-success-fg`}>
        <Lock className="size-3.5" />
      </span>
    )
  if (d.cert_status === 'waiting_dns' || d.cert_status === 'pending') return <span className={`${cls} border-warning-border bg-warning-bg text-warning-fg`}><Globe className="size-3.5" /></span>
  if (d.cert_status === 'failed')
    return (
      <span className={`${cls} border-danger-border bg-danger-bg text-danger-fg`}>
        <ShieldAlert className="size-3.5" />
      </span>
    )
  return (
    <span className={`${cls} border-warning-border bg-warning-bg text-warning-fg`}>
      <Spinner className="size-3.5" />
    </span>
  )
}

function StateIcon({ state, cls }: { state: DomainState; cls: string }) {
  switch (state) {
    case 'certificate_active':
      return <span className={`${cls} border-success-border bg-success-bg text-success-fg`}><Lock className="size-3.5" /></span>
    case 'pending_dns':
      return <span className={`${cls} border-warning-border bg-warning-bg text-warning-fg`}><Globe className="size-3.5" /></span>
    case 'invalid_configuration':
    case 'error':
      return <span className={`${cls} border-danger-border bg-danger-bg text-danger-fg`}><ShieldAlert className="size-3.5" /></span>
    default:
      return <span className={`${cls} border-info-border bg-info-bg text-info-fg`}><Spinner className="size-3.5" /></span>
  }
}
