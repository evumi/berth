import * as React from 'react'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { HTTPSSettings } from '@/components/https-settings'
import { PlatformSectionNav } from '@/components/platform-settings-nav'
import { currentPlatformSection, isPlatformSection, type PlatformSection } from '@/lib/route-sections'
import { createFileRoute, redirect } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ExternalLink, Server, ShieldAlert } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { PanelCert, PanelDnsCheck, PanelDomainState } from '@/lib/types'
import { errorText, fmtDate, fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { toastError } from '@/components/toast-error'
import { useMe } from '@/components/shell'
import { CopyButton, ErrorState, Mono } from '@/components/common'
import { ConfirmDialog } from '@/components/confirm'
import { Badge, StatusPill, type StatusTone } from '@/components/ui/badge'
import { Button, Spinner } from '@/components/ui/button'
import { Card, CardBody, CardFooter, CardHeader } from '@/components/ui/card'
import { Field, Input } from '@/components/ui/input'
import { Callout, EmptyState, toast } from '@/components/ui/feedback'
import { Switch } from '@/components/ui/menu'
import { TrustedGitHostsSection } from '@/components/git-connections'
import { StaticStorageSettingsCard } from '@/components/static-storage-settings'
import { PlatformPublicPortsSection } from '@/components/public-ports'
import { PlatformSandboxSettingsSection } from '@/components/sandbox-platform-settings'
import { PlatformTelemetrySettingsSection } from '@/components/platform-telemetry-settings'
import { PlatformDemoSettingsSection } from '@/components/platform-demo-settings'
import { PlatformFeatureFlagsSection } from '@/components/platform-feature-flags'
import { SEC_BODY, SEC_FOOT, SEC_HEAD } from '@/components/project-settings'

interface PlatformSearch {
  section?: PlatformSection | 'maintenance' | 'github' | 'cloudCompute'
  /** Set by the panel's redirect after the GitHub App was created (docs/API.md "GitHub"). */
  github_app?: 'created' | 'error'
  reason?: string
}

export const Route = createFileRoute('/o/$org/settings/platform')({
  validateSearch: (s: Record<string, unknown>): PlatformSearch => ({
    ...((isPlatformSection(s.section) || s.section === 'maintenance' || s.section === 'github' || s.section === 'cloudCompute') ? { section: s.section } : {}),
    ...(s.github_app === 'created' || s.github_app === 'error' ? { github_app: s.github_app } : {}),
    ...(typeof s.reason === 'string' && s.reason ? { reason: s.reason.slice(0, 64) } : {}),
  }),
  beforeLoad: ({ search, params }) => {
    if (search.section === 'github' || search.github_app) {
      throw redirect({ to: '/o/$org/settings/git', params, search: { ...(search.github_app === 'created' ? {} : { section: 'app' as const }), github_app: search.github_app, reason: search.reason }, replace: true })
    }
    if (search.section === 'maintenance') {
      throw redirect({ to: '/o/$org/settings/system', params, search: { section: 'maintenance' }, replace: true })
    }
    if (search.section === 'cloudCompute') {
      throw redirect({ to: '/o/$org/settings/cloud', params, replace: true })
    }
  },
  component: PlatformSettingsPage,
})

const RESET_CMD = 'berth-panel --reset-panel-domain'

type CertShown = Exclude<PanelCert['status'], '' | 'none'>
const shown = (s: PanelCert['status']): s is CertShown => s !== '' && s !== 'none'

const certTone: Record<CertShown, StatusTone> = {
  pending: 'building',
  issued: 'live',
  failed: 'failed',
  disabled: 'idle',
}

const dnsTone: Record<PanelDnsCheck['status'], StatusTone> = {
  ok: 'live',
  mismatch: 'pending',
  not_found: 'failed',
  error: 'failed',
  no_ingress: 'idle',
}

const normalize = (d: string) => d.trim().toLowerCase().replace(/\.$/, '')

function PlatformSettingsPage() {
  const t = useT()
  // The API answers 403 to everyone else; do not even ask.
  if (!useMe().platform_admin)
    return (
      <Card>
        <EmptyState icon={ShieldAlert} title={t.panelDomain.adminOnlyTitle} body={t.panelDomain.adminOnlyBody} />
      </Card>
    )
  return <PlatformSections />
}

function PlatformSections() {
  const { org } = Route.useParams()
  const search = Route.useSearch()
  const section = currentPlatformSection(search)
  return (
    <>
      <PlatformSectionNav org={org} current={section} />
      {section === 'domain' && <PanelDomainSection />}
      {section === 'git' && <TrustedGitHostsSection />}
      {section === 'staticStorage' && <StaticStorageSettingsCard scope="platform" org={org} canEdit />}
      {section === 'publicPorts' && <PlatformPublicPortsSection />}
      {section === 'sandboxes' && <PlatformSandboxSettingsSection />}
      {section === 'telemetry' && <PlatformTelemetrySettingsSection />}
      {section === 'demo' && <PlatformDemoSettingsSection />}
      {section === 'featureFlags' && <PlatformFeatureFlagsSection />}
      {(section === 'preview' || section === 'providers' || section === 'certificates') && (
        <React.Suspense key={section} fallback={<SettingsSkeleton variant={section === 'providers' || section === 'certificates' ? 'list' : 'form'} />}>
          <HTTPSSettings key={section} scope="platform" org={org} canWrite section={section} />
        </React.Suspense>
      )}
    </>
  )
}

function PanelDomainSection() {
  const state = useQuery(q.panelDomain())
  if (state.isPending) return <SettingsSkeleton />
  if (state.isError) return <ErrorState error={state.error} onRetry={() => state.refetch()} />
  return <PanelDomainForm s={state.data} />
}

function PanelDomainForm({ s }: { s: PanelDomainState }) {
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()
  const [draft, setDraft] = React.useState(s.domain)
  const [removing, setRemoving] = React.useState(false)
  const [confirmSwitch, setConfirmSwitch] = React.useState(false)
  // Set after a switch in this tab: offers the new address (the session there is a new one).
  const [switchedTo, setSwitchedTo] = React.useState('')
  React.useEffect(() => setDraft(s.domain), [s.domain])
  const domain = normalize(draft)
  const set = (v: PanelDomainState) => qc.setQueryData(qk.panelDomain, v)

  const dns = useMutation({ mutationFn: (d: string) => api.checkPanelDomainDns(d) })
  const save = useMutation({
    mutationFn: (skip: boolean) => api.putPanelDomain({ domain, ...(skip ? { skip_dns_check: true } : {}) }),
    onSuccess: (v) => {
      set(v)
      dns.reset()
      toast(t.panelDomain.saved)
    },
    // A DNS refusal: show what the name resolves to and offer "save anyway".
    onError: (e) => {
      if (e instanceof ApiError && e.field === 'domain' && dns.data?.domain !== domain) dns.mutate(domain)
    },
  })
  const doSwitch = useMutation({
    mutationFn: api.switchPanelDomain,
    onSuccess: (v) => {
      set(v)
      setConfirmSwitch(false)
      setSwitchedTo(v.active)
      toast(t.panelDomain.switched(v.active))
    },
    onError: (e) => {
      setConfirmSwitch(false)
      toastError(t, e)
    },
  })
  const httpsOnly = useMutation({
    mutationFn: (on: boolean) => api.putPanelDomain({ domain: s.domain, https_only: on }),
    onSuccess: (v) => {
      set(v)
      toast(t.panelDomain.httpsSaved(v.https_only))
    },
    onError: (e) => toastError(t, e),
  })
  const del = useMutation({
    mutationFn: api.deletePanelDomain,
    onSuccess: () => {
      setRemoving(false)
      setSwitchedTo('')
      dns.reset()
      save.reset()
      void qc.invalidateQueries({ queryKey: qk.panelDomain })
      toast(t.panelDomain.removed)
    },
    onError: (e) => {
      setRemoving(false)
      toastError(t, e)
    },
  })

  // Only the check of the name in the box counts; an older answer is hidden.
  const check = dns.data && dns.data.domain === domain ? dns.data : undefined
  const dnsRefused = !!check && check.status !== 'ok'
  const fieldErr = (err: unknown) => (err instanceof ApiError && err.field === 'domain' ? errorText(t, err) : undefined)
  const domainError = dnsRefused ? undefined : (fieldErr(save.error) ?? fieldErr(dns.error))
  const otherError = [save.error, dns.error].find((e) => e && !fieldErr(e))
  const canSave = !!domain && domain !== s.domain

  return (
    <div className="flex flex-col gap-8">
      <form
        onSubmit={(e) => {
          e.preventDefault()
          if (canSave) save.mutate(false)
        }}
      >
        <Card>
          <CardHeader className={SEC_HEAD} description={t.panelDomain.subtitle} />
          <CardBody className={`${SEC_BODY} flex flex-col gap-5`}>
            <div className="rounded-lg bg-fill-weak p-3.5">
              <dl className="grid gap-3 sm:grid-cols-2">
                <div className="min-w-0">
                  <dt className="font-desc text-sm text-description">{t.panelDomain.currentUrl}</dt>
                  <dd className="flex min-w-0 items-center gap-1" data-testid="panel-url">
                    <Mono className="truncate text-title">{s.panel_url}</Mono>
                    <CopyButton value={s.panel_url} className="-my-1 shrink-0" />
                  </dd>
                </div>
                <div className="min-w-0">
                  <dt className="font-desc text-sm text-description">{t.panelDomain.bootstrapUrl}</dt>
                  <dd className="min-w-0">
                    <Mono className="block truncate text-subtitle">{s.bootstrap_url}</Mono>
                    <span className="font-desc text-xs text-description">{t.panelDomain.bootstrapHint}</span>
                  </dd>
                </div>
              </dl>
            </div>
            <Field label={t.panelDomain.domain} htmlFor="pd-domain" hint={t.panelDomain.domainHint} error={domainError}>
              <div className="flex min-w-0 gap-2">
                <Input
                  id="pd-domain"
                  inputMode="url"
                  autoCapitalize="off"
                  autoCorrect="off"
                  spellCheck={false}
                  value={draft}
                  onChange={(e) => {
                    setDraft(e.target.value)
                    save.reset()
                  }}
                  placeholder="berth.example.com"
                  aria-invalid={!!domainError || undefined}
                  className="flex-1 font-mono"
                />
                <Button type="button" variant="secondary" size="lg" disabled={!domain} loading={dns.isPending} onClick={() => dns.mutate(domain)}>
                  {t.panelDomain.checkDns}
                </Button>
              </div>
            </Field>
            {check && <DnsResult r={check} saving={save.isPending} onSaveAnyway={() => save.mutate(true)} />}
            {otherError != null && <Callout tone="danger">{errorText(t, otherError)}</Callout>}
          </CardBody>
          <CardFooter className={SEC_FOOT}>
            <span className="min-w-0 font-desc text-sm text-description">
              {s.domain && s.updated_at ? t.panelDomain.updated(fmtDateTime(lang, s.updated_at)) : ''}
            </span>
            <div className="flex shrink-0 gap-2">
              {s.domain && (
                <Button type="button" size="sm" variant="danger-ghost" onClick={() => setRemoving(true)}>
                  {t.panelDomain.remove}
                </Button>
              )}
              <Button type="submit" size="sm" variant="primary" disabled={!canSave} loading={save.isPending && !save.variables}>
                {t.common.save}
              </Button>
            </div>
          </CardFooter>
        </Card>
      </form>

      {s.domain && (
        <Card data-testid="panel-cert">
          <CardHeader
            className={SEC_HEAD}
            title={
              <span className="inline-flex min-w-0 flex-wrap items-center gap-2">
                <span>{t.panelDomain.cert}</span>
                <Mono className="min-w-0 truncate font-normal text-subtitle">{s.domain}</Mono>
              </span>
            }
            actions={shown(s.cert.status) ? <StatusPill tone={certTone[s.cert.status]}>{t.panelDomain.certStatus[s.cert.status]}</StatusPill> : undefined}
          />
          <CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
            <CertDetail c={s.cert} />
            {switchedTo && switchedTo === s.active ? (
              <Callout tone="ok" title={t.panelDomain.switched(switchedTo)}>
                {t.panelDomain.switchedBody}
                <div className="mt-2">
                  <Button asChild size="sm" variant="primary" className="max-w-full">
                    <a href={`https://${switchedTo}${typeof location === 'undefined' ? '' : location.pathname}`}>
                      <ExternalLink />
                      <span className="truncate">{t.panelDomain.openNew(switchedTo)}</span>
                    </a>
                  </Button>
                </div>
              </Callout>
            ) : s.active && s.active === s.domain ? (
              <Callout tone="ok" title={t.panelDomain.active(s.active)}>
                {s.switched_at ? t.panelDomain.activeSince(fmtDateTime(lang, s.switched_at)) : undefined}
              </Callout>
            ) : null}
            {s.active && s.active !== s.domain && <Callout tone="warn">{t.panelDomain.stillActive(s.active, s.domain)}</Callout>}
            {s.cert.status === 'issued' && s.active !== s.domain && (
              <div>
                <Button variant="primary" className="max-w-full" onClick={() => setConfirmSwitch(true)}>
                  <span className="truncate">{t.panelDomain.switchTo(s.domain)}</span>
                </Button>
              </div>
            )}
          </CardBody>
        </Card>
      )}

      <Card>
        <CardHeader className={SEC_HEAD} title={t.panelDomain.httpsOnly} />
        <CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
          <label className="flex items-start justify-between gap-4">
            <span className="min-w-0 font-desc text-sm text-description">
              {s.active ? t.panelDomain.httpsOnlyHint : t.panelDomain.httpsOnlyNeedsSwitch}
            </span>
            <Switch
              aria-label={t.panelDomain.httpsOnly}
              checked={httpsOnly.isPending ? !!httpsOnly.variables : s.https_only}
              disabled={!s.active || httpsOnly.isPending}
              onCheckedChange={(v) => httpsOnly.mutate(v)}
              className="mt-0.5 shrink-0"
            />
          </label>
          <div className="flex flex-col gap-2">
            <p className="font-desc text-sm text-description">{t.panelDomain.recovery}</p>
            <div className="flex min-w-0 max-w-full items-center gap-1 self-start rounded-md bg-fill-weak py-1 pl-3 pr-1">
              <Mono className="truncate text-title">{RESET_CMD}</Mono>
              <CopyButton value={RESET_CMD} className="shrink-0" />
            </div>
          </div>
        </CardBody>
        <CardFooter className={SEC_FOOT}>
          <span className="font-desc text-sm text-description">{t.panelDomain.httpsFooter}</span>
        </CardFooter>
      </Card>

      {s.github && (
        <Callout tone="warn" title={t.panelDomain.githubTitle}>
          <p>{t.panelDomain.githubBody}</p>
          <dl className="mt-2 flex flex-col gap-2" data-testid="panel-github-urls">
            {(
              [
                [t.panelDomain.setupUrl, s.github.setup_url],
                [t.panelDomain.callbackUrl, s.github.callback_url ?? ''],
                [t.panelDomain.webhookUrl, s.github.webhook_url],
              ] as const
            )
              .filter(([, url]) => url)
              .map(([label, url]) => (
              <div key={label} className="min-w-0">
                <dt className="text-sm font-medium text-title">{label}</dt>
                <dd className="flex min-w-0 items-center gap-1">
                  <Mono className="min-w-0 break-all text-body">{url}</Mono>
                  <CopyButton value={url} ariaLabel={`${t.common.copy} ${label}`} className="-my-1 shrink-0" />
                </dd>
              </div>
            ))}
          </dl>
        </Callout>
      )}
      {s.grpc_address && (
        <p className="flex flex-wrap items-center gap-x-1.5 gap-y-1 px-1 font-desc text-xs text-description">
          <Server className="size-3.5 shrink-0" aria-hidden />
          {t.panelDomain.agentsNote[0]}
          <Mono className="text-xs text-title">{s.grpc_address}</Mono>
          {t.panelDomain.agentsNote[1]}
        </p>
      )}

      <ConfirmDialog
        open={confirmSwitch}
        onOpenChange={setConfirmSwitch}
        title={t.panelDomain.switchTitle(s.domain)}
        body={
          // The description is a <p>: phrasing content only, so the points are spans.
          <span className="mt-1 flex flex-col gap-1.5">
            {[t.panelDomain.switchUrls, t.panelDomain.switchSession, t.panelDomain.switchOld].map((x) => (
              <span key={x} className="flex gap-2">
                <span aria-hidden>•</span>
                <span>{x}</span>
              </span>
            ))}
          </span>
        }
        confirmLabel={t.panelDomain.switchConfirm}
        loading={doSwitch.isPending}
        onConfirm={() => doSwitch.mutate()}
      />
      <ConfirmDialog
        open={removing}
        onOpenChange={setRemoving}
        title={t.panelDomain.removeTitle}
        body={t.panelDomain.removeBody(s.bootstrap_url)}
        danger
        confirmLabel={t.panelDomain.remove}
        loading={del.isPending}
        onConfirm={() => del.mutate()}
      />
    </div>
  )
}

function CertDetail({ c }: { c: PanelCert }) {
  const t = useT()
  const lang = useLang()
  switch (c.status) {
    case 'pending':
      return (
        <p className="flex items-start gap-2 font-desc text-base text-body">
          <Spinner className="mt-0.5 shrink-0 text-description" />
          {t.panelDomain.certPending}
        </p>
      )
    case 'issued':
      return (
        <>
          <p className="font-desc text-base text-body">{t.panelDomain.certExpires(fmtDate(lang, c.not_after))}</p>
          {c.error && (
            <Callout tone="warn" title={t.panelDomain.certRenewFailed}>
              <Mono className="text-sm">{c.error}</Mono>
              {c.retry_at && <div className="mt-1 text-sm">{t.panelDomain.certRetry(relTime(lang, c.retry_at))}</div>}
            </Callout>
          )}
        </>
      )
    case 'failed':
      return (
        <Callout tone="danger" title={t.panelDomain.certFailedTitle}>
          {c.error && <Mono className="text-sm">{c.error}</Mono>}
          {c.retry_at && (
            <div className="mt-1 text-sm" title={fmtDateTime(lang, c.retry_at)}>
              {t.panelDomain.certRetry(relTime(lang, c.retry_at))}
            </div>
          )}
        </Callout>
      )
    case 'disabled':
      return <Callout>{t.panelDomain.certDisabled}</Callout>
    default:
      return null
  }
}

function DnsResult({ r, saving, onSaveAnyway }: { r: PanelDnsCheck; saving: boolean; onSaveAnyway: () => void }) {
  const t = useT()
  const wanted = new Set(r.expected.map((e) => e.ip))
  return (
    <div data-testid="dns-result" className="flex flex-col gap-3 rounded-lg bg-fill-weak p-3.5">
      <div className="flex min-w-0 flex-wrap items-center gap-2">
        <StatusPill tone={dnsTone[r.status]}>{t.panelDomain.dns[r.status]}</StatusPill>
        <Mono className="min-w-0 truncate text-subtitle">{r.domain}</Mono>
      </div>
      <dl className="grid gap-3 sm:grid-cols-2">
        <div className="min-w-0">
          <dt className="font-desc text-sm text-description">{t.panelDomain.dnsResolved}</dt>
          <dd className="mt-1 flex flex-wrap gap-1">
            {r.resolved.length ? (
              r.resolved.map((ip) => (
                <Badge key={ip} tone={wanted.has(ip) ? 'ok' : 'warn'} className="font-mono font-medium">
                  {ip}
                </Badge>
              ))
            ) : (
              <span className="font-desc text-sm text-description">{t.panelDomain.dnsNone}</span>
            )}
          </dd>
        </div>
        <div className="min-w-0">
          <dt className="font-desc text-sm text-description">{t.panelDomain.dnsExpected}</dt>
          <dd className="mt-1 flex flex-col gap-1">
            {r.expected.length ? (
              r.expected.map((e) => (
                <div key={e.ip + e.node} className="flex min-w-0 flex-wrap items-center gap-x-2">
                  <Mono className="text-title">{e.ip}</Mono>
                  <span className="font-desc text-sm text-description">{e.node || t.panelDomain.panelIp}</span>
                </div>
              ))
            ) : (
              <span className="font-desc text-sm text-description">{t.panelDomain.dnsNone}</span>
            )}
          </dd>
        </div>
      </dl>
      {r.status === 'mismatch' ? (
        // The button goes under the text: as the callout's side action it squeezes the text on phones.
        <Callout tone="warn">
          {t.panelDomain.dnsMismatchHint}
          <div className="mt-2">
            <Button type="button" size="sm" variant="secondary" className="bg-surface" loading={saving} onClick={onSaveAnyway}>
              {t.panelDomain.saveAnyway}
            </Button>
          </div>
        </Callout>
      ) : (
        r.status !== 'ok' && r.message && <p className="font-desc text-sm text-description [overflow-wrap:anywhere]">{r.message}</p>
      )}
    </div>
  )
}
