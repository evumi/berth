import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { Check, ChevronRight, RefreshCw, X } from 'lucide-react'
import { api } from '@/lib/api'
import { qk } from '@/lib/queries'
import { useT, useLang, errorText, relTime, fmtDateTime } from '@/i18n'
import type { Domain, DomainDNSAuto, DomainDNSRecord, DomainState, List } from '@/lib/types'
import {
  autoFixKey,
  autoRetryable,
  manualRecordsOpen,
  dnsCalloutMode,
  calloutTone,
  dnsPassing,
  dnsRecordRows,
  dnsRenewalAtRisk,
  domainStateTone,
  recordMatches,
  replaceDomain,
  showFoundRecords,
  showProxyGuidance,
  validTime,
} from '@/lib/domain-dns'
import { Badge } from './ui/badge'
import { Button, Spinner } from './ui/button'
import { Switch } from './ui/menu'
import { can, useOrgRole } from './shell'
import { Callout } from './ui/feedback'
import { CopyButton } from './common'

export function DomainStateBadge({ state }: { state: DomainState }) {
  const t = useT()
  return <Badge tone={domainStateTone(state)} data-state={state}>{t.domains.states[state]}</Badge>
}

/** DNS setup and verification for one custom domain: records to create, what was found, Refresh. */
export function DomainDNS({ org, service, domain, canWrite }: { org: string; service: string; domain: Domain; canWrite: boolean }) {
  const qc = useQueryClient()
  // The service-wide targets: the records of a domain checked before `dns` existed, and for
  // every domain which ingress is near where the service runs in the domain's environment.
  const targets = useQuery({
    queryKey: ['domain-dns-targets', org, service, domain.environment_id],
    queryFn: () => api.domainDNSTargets(org, service, domain.environment_id),
    staleTime: 30_000,
  })
  const isOwner = can(useOrgRole(org), 'owner')
  const auto = useMutation({
    mutationFn: (enabled: boolean) => api.setDomainDNSAuto(org, service, domain.id, enabled),
    onSuccess: (view) => {
      qc.setQueryData(qk.domains(org, service, domain.environment_id), (old: List<Domain> | undefined) => replaceDomain(old, view))
    },
  })
  const check = useMutation({
    mutationFn: () => api.recheckDomainDNS(org, service, domain.id),
    onSuccess: (view) => {
      qc.setQueryData(qk.domains(org, service, domain.environment_id), (old: List<Domain> | undefined) => replaceDomain(old, view))
    },
  })
  return (
    <DomainDNSDetails
      domain={domain}
      targets={targets.data?.items}
      targetsLoaded={targets.isSuccess}
      targetsError={domain.dns ? undefined : targets.error}
      canWrite={canWrite}
      org={org}
      isOwner={isOwner}
      autoPending={auto.isPending}
      autoError={auto.error}
      onAuto={(enabled) => auto.mutate(enabled)}
      refreshing={check.isPending}
      refreshError={check.error}
      onRefresh={() => check.mutate()}
    />
  )
}

export function DomainDNSDetails({
  domain,
  targets,
  targetsLoaded = false,
  targetsError,
  canWrite,
  org,
  isOwner = false,
  autoPending = false,
  autoError,
  onAuto,
  refreshing = false,
  refreshError,
  onRefresh,
}: {
  domain: Domain
  targets?: DomainDNSRecord[]
  targetsLoaded?: boolean
  targetsError?: unknown
  canWrite: boolean
  org?: string
  isOwner?: boolean
  autoPending?: boolean
  autoError?: unknown
  onAuto?: (enabled: boolean) => void
  refreshing?: boolean
  refreshError?: unknown
  onRefresh?: () => void
}) {
  const t = useT()
  const lang = useLang()
  const dns = domain.dns
  // A checked domain's records carry no placement: take it from the target with that address.
  const byValue = new Map((targets ?? []).map((x) => [x.value, x]))
  const rows = dnsRecordRows(domain, targets).map((r) => ({ ...r, region: r.region ?? byValue.get(r.value)?.region, placement: r.placement ?? byValue.get(r.value)?.placement }))
  const found = dns?.found ?? []
  const expected = dns?.expected ?? []
  // Once the certificate is live and DNS passes, the records are reference material.
  const settled = domain.state === 'certificate_active' && dnsPassing(dns)
  const failing = dns && !dnsPassing(dns) && dns.status !== 'verifying'
  const headline = dns ? (failing && dns.reason ? t.domains.dnsReason[dns.reason] : t.domains.dnsStatus[dns.status]) : undefined
  const manualOpen = manualRecordsOpen(domain, settled)
  const calloutMode = dnsCalloutMode(domain, settled)
  const checkedAt = validTime(dns?.checked_at)
  const nextAt = validTime(dns?.next_check_at)
  const time = (iso: string) => <time dateTime={iso} title={fmtDateTime(lang, iso)}>{relTime(lang, iso)}</time>

  return (
    <section className="mt-3 space-y-2 text-xs" aria-label={t.domains.dnsRecordsLabel(domain.hostname)} data-testid="domain-dns">
      {dnsRenewalAtRisk(domain) && <Callout tone="warn">{t.domains.renewalWarning}</Callout>}
      {dns && calloutMode === 'check' && (
        <Callout tone={calloutTone(dns.status)} title={headline}>
          {dns.status === 'exempt' ? t.domains.exemptNote : (failing && dns.reason && t.domains.dnsReasonHelp[dns.reason]) || dns.message || undefined}
        </Callout>
      )}
      {calloutMode === 'propagating' && <Callout tone="info" title={t.domains.autoDNS.propagating}>{t.domains.autoDNS.propagatingBody}</Callout>}

      {domain.dns_auto && (
        <DomainAutoDNS
          auto={domain.dns_auto}
          hostname={domain.hostname}
          org={org}
          isOwner={isOwner}
          canWrite={canWrite}
          pending={autoPending}
          error={autoError}
          onAuto={onAuto}
        />
      )}

      <details key={manualOpen ? 'open' : 'closed'} open={manualOpen} className="group">
        <summary className="inline-flex cursor-pointer list-none items-center gap-1 rounded-xs font-medium text-subtitle hover:text-title [&::-webkit-details-marker]:hidden">
          <ChevronRight className="size-3 transition-transform group-open:rotate-90" aria-hidden />
          {t.domains.dnsTitle}
        </summary>
        <div className="mt-2 space-y-2 pl-4">
          <p className="text-description">{t.domains.dnsIntro}</p>
          {dns?.apex && <Callout>{t.domains.apexHint}</Callout>}
          {targetsError ? <Callout tone="danger">{errorText(t, targetsError)}</Callout> : null}
          {rows.length > 0 ? (
            <div className="overflow-x-auto rounded-md border border-border-light">
              <table className="w-full text-left">
                <caption className="sr-only">{t.domains.dnsRecordsLabel(domain.hostname)}</caption>
                <thead className="whitespace-nowrap bg-fill-weak text-description">
                  <tr>
                    <th scope="col" className="px-2 py-1.5 font-medium">{t.domains.colType}</th>
                    <th scope="col" className="px-2 py-1.5 font-medium">{t.domains.colName}</th>
                    <th scope="col" className="px-2 py-1.5 font-medium">{t.domains.colValue}</th>
                  </tr>
                </thead>
                <tbody>
                  {rows.map((r) => (
                    <tr key={`${r.type}:${r.name}:${r.value}`} className="border-t border-border-light align-middle">
                      <td className="whitespace-nowrap px-2 py-1.5 font-mono">{r.type}</td>
                      <td className="whitespace-nowrap px-2 py-1.5 font-mono">{r.name}</td>
                      <td className="px-2 py-1">
                        <div className="flex min-w-0 flex-wrap items-center gap-x-2">
                          <code className="[overflow-wrap:anywhere]">{r.value}</code>
                          {r.node && <span className="whitespace-nowrap text-description">{t.domains.ingressNode(r.region ? `${r.node} (${r.region})` : r.node)}</span>}
                          {r.placement && (
                            <span className={r.placement === 'remote' ? 'text-warning-fg' : 'text-success-fg'} data-testid="dns-target-placement" data-placement={r.placement}>
                              {t.domains.ingressPlacement[r.placement]}
                            </span>
                          )}
                          <CopyButton value={r.value} ariaLabel={t.domains.copyValue(r.value)} className="ml-auto" />
                        </div>
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          ) : (dns || targetsLoaded) && <p>{t.domains.dnsNoTargets}</p>}
        </div>
      </details>

      {showFoundRecords(dns) && found.length > 0 && (
        <div>
          <p className="font-medium text-subtitle">{t.domains.found}</p>
          {(
            <ul className="mt-1 space-y-1" aria-label={t.domains.found}>
              {found.map((r, i) => {
                const ok = recordMatches(r, expected)
                return (
                  <li key={`${i}:${r.type}:${r.value}`} className="flex flex-wrap items-center gap-2">
                    {ok ? <Check className="size-3.5 text-success-fg" aria-hidden /> : <X className="size-3.5 text-danger-fg" aria-hidden />}
                    <span className="font-mono">{r.type}</span>
                    <span className="font-mono break-all">{r.name}</span>
                    <code className="break-all">{r.value}</code>
                    <span className="sr-only">{ok ? t.domains.foundMatches : t.domains.foundMismatch}</span>
                  </li>
                )
              })}
            </ul>
          )}
        </div>
      )}

      {showProxyGuidance(dns) && <Callout>{t.domains.proxyHint}</Callout>}

      {dns?.warnings && dns.warnings.length > 0 && (
        <Callout tone="warn" title={t.domains.warnings}>
          <ul className="list-disc pl-4">
            {dns.warnings.map((w) => <li key={w.code} data-code={w.code}>{t.domains.dnsWarning[w.code] ?? w.message}</li>)}
          </ul>
        </Callout>
      )}

      <div className="flex flex-wrap items-center gap-2 text-description">
        <span>
          {checkedAt ? <>{t.domains.checked} {time(checkedAt)}</> : t.domains.notChecked}
          {nextAt && <> · {t.domains.nextCheck} {time(nextAt)}</>}
        </span>
        {canWrite && (
          <Button size="sm" variant="ghost" loading={refreshing} onClick={onRefresh} aria-label={t.domains.refreshLabel(domain.hostname)}>
            <RefreshCw />
            {t.domains.refresh}
          </Button>
        )}
      </div>
      {refreshError ? <Callout tone="danger">{errorText(t, refreshError)}</Callout> : null}
    </section>
  )
}

function DomainAutoDNS({
  auto,
  hostname,
  org,
  isOwner,
  canWrite,
  pending,
  error,
  onAuto,
}: {
  auto: DomainDNSAuto
  hostname: string
  org?: string
  isOwner: boolean
  canWrite: boolean
  pending: boolean
  error?: unknown
  onAuto?: (enabled: boolean) => void
}) {
  const t = useT()
  const a = t.domains.autoDNS
  const provider = auto.provider_name ?? ''
  const zone = auto.zone || hostname
  const providerLink = (label: string) =>
    isOwner && org ? (
      <Link to="/o/$org/settings/https" params={{ org }} className="ml-1.5 font-medium text-title underline underline-offset-4">
        {label}
      </Link>
    ) : null
  const retry = autoRetryable(auto)
  let line: React.ReactNode = null
  let tone = 'text-description'
  switch (auto.status) {
    case 'created': line = a.created(provider, auto.records?.length ?? 0); tone = 'text-success-fg'; break
    case 'existing': line = a.existing; break
    case 'pending': line = <span className="inline-flex items-center gap-1.5"><Spinner className="size-3.5" />{a.pending(provider)}</span>; break
    case 'off': line = a.off; break
    case 'no_provider': line = <>{a.noProvider(zone)}{providerLink(a.addProvider)}</>; break
    case 'ambiguous': line = a.ambiguous; break
    case 'failed': line = a.failed; tone = 'text-warning-fg'; break
  }
  const fix = auto.reason === 'zone' ? a.fixZone : a.fixEdit
  const fixText = fix[autoFixKey(auto.provider_kind)](zone)
  return (
    <div className="space-y-2" data-testid="domain-dns-auto" data-status={auto.status}>
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
        <div className="min-w-0 flex-1 basis-48">
          <span className="font-medium text-subtitle">{a.title}</span>
          {line && <span className={`ml-2 [overflow-wrap:anywhere] ${tone}`}>{line}</span>}
          {(auto.status === 'failed' || auto.status === 'off') && auto.message && <p className="mt-0.5 text-description [overflow-wrap:anywhere]">{auto.message}</p>}
        </div>
        {canWrite && auto.status !== 'no_provider' && auto.status !== 'ambiguous' && (
          <div className="flex items-center gap-2">
            {retry && (
              <Button size="sm" variant="ghost" loading={pending} onClick={() => onAuto?.(true)}>
                <RefreshCw />
                {a.retry}
              </Button>
            )}
            <Switch
              checked={auto.status !== 'off'}
              disabled={pending}
              onCheckedChange={(v) => onAuto?.(v)}
              aria-label={`${a.on}: ${hostname}`}
            />
          </div>
        )}
      </div>
      {auto.status === 'no_permission' && (
        <Callout tone="warn" title={auto.reason === 'zone' ? a.noZone(provider, zone) : a.noEdit(provider, zone)}>
          {fixText} {a.then}
          {providerLink(a.editProvider)}
        </Callout>
      )}
      {auto.status === 'conflict' && (
        <Callout tone="warn" title={a.conflict(hostname)}>
          <ul className="mb-1 space-y-0.5">
            {(auto.conflicts ?? []).map((r, i) => (
              <li key={`${i}:${r.type}:${r.value}`} className="font-mono">{r.type} {r.value}</li>
            ))}
          </ul>
          {a.conflictBody}
        </Callout>
      )}
      {error ? <AutoError error={error} /> : null}
    </div>
  )
}

function AutoError({ error }: { error: unknown }) {
  const t = useT()
  return <Callout tone="danger">{errorText(t, error)}</Callout>
}
