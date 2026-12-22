import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ChartNoAxesColumn, Unplug } from 'lucide-react'
import type { HostState } from '@/lib/analytics-client'
import { useT } from '@/i18n'
import { browserTimezone, connectOutcome } from '@/lib/analytics'
import { qk } from '@/lib/queries'
import { request } from '@/lib/api'
import { cn } from '@/lib/utils'
import { CodeBlock } from '@/components/code-block'
import { ConfirmDialog } from '@/components/confirm'
import { SEC_BODY, SEC_HEAD, SwitchRow } from '@/components/project-settings'
import { SettingsCard } from '@/components/settings-card'
import { toastError } from '@/components/toast-error'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardHeader } from '@/components/ui/card'
import { EmptyState, toast } from '@/components/ui/feedback'
import { Field, NativeSelect } from '@/components/ui/input'

/** The same markup Edge injects (internal/agent/edge/inject_analytics.go), so either way counts once. */
export function trackerSnippet(appURL: string, domain: string) {
  const base = appURL.replace(/\/+$/, '')
  const attr = (v: string) => v.replace(/&/g, '&amp;').replace(/"/g, '&quot;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
  return `<script defer src="${attr(base)}/js/script.js" data-domain="${attr(domain)}" data-api="${attr(base)}/api/event"></script>`
}

const path = (org: string, service: string) => `/orgs/${encodeURIComponent(org)}/services/${encodeURIComponent(service)}/analytics`
export const analyticsStateKey = (org: string, service: string) => ['analytics-panel-state', org, service] as const

export function useAnalyticsState(org: string, service: string) {
  return useQuery({ queryKey: analyticsStateKey(org, service), queryFn: ({ signal }) => request<HostState>(path(org, service), { signal }) })
}

function useSetCollection(org: string, service: string) {
  const t = useT()
  const qc = useQueryClient()
  const key = analyticsStateKey(org, service)
  return useMutation({
    mutationFn: (enabled: boolean) => request<HostState>(`${path(org, service)}/collection`, { method: 'POST', body: { enabled, timezone: browserTimezone() } }),
    onSuccess: (next) => {
      qc.setQueryData(key, next)
      void qc.invalidateQueries({ queryKey: qk.artifacts(org) })
    },
    onError: (e) => {
      toastError(t, e)
      void qc.invalidateQueries({ queryKey: key })
    },
  })
}

function bound(state: HostState) {
  const site = state.binding?.site
  const provider = state.providers.find((p) => p.id === state.connection?.providerId)
  return state.status === 'ready' && site && provider ? { site, provider } : null
}

const manualKey = (org: string, service: string) => `berth.analytics.manual.${org}.${service}`

/**
 * True only before collection is set up: bound, nothing injected, no script of the site's own,
 * no data arriving, and the user has not said they added the script by hand.
 */
export function needsOnboarding(state: HostState, org: string, service: string) {
  const b = bound(state)
  if (!b) return false
  const mode = state.collection?.mode ?? 'off'
  if (mode === 'self' || (mode === 'host' && state.collection?.state !== 'failed')) return false
  if (state.sites.find((s) => s.id === b.site.id)?.dataStatus === 'receiving') return false
  return typeof localStorage === 'undefined' || localStorage.getItem(manualKey(org, service)) !== '1'
}

function invalidateTracked(qc: ReturnType<typeof useQueryClient>, org: string) {
  void qc.invalidateQueries({ queryKey: qk.artifacts(org) })
  void qc.invalidateQueries({
    predicate: (q) =>
      Array.isArray(q.queryKey) &&
      q.queryKey[0] === 'org' &&
      q.queryKey[1] === org &&
      q.queryKey[2] === 'project' &&
      q.queryKey[4] === 'analytics' &&
      q.queryKey[5] === 'tracked',
  })
}

function useBindSite(org: string, service: string) {
  const t = useT()
  const qc = useQueryClient()
  const key = analyticsStateKey(org, service)
  return useMutation({
    mutationFn: (siteId: string) => request<HostState>(`${path(org, service)}/bind`, { method: 'POST', body: { siteId } }),
    onSuccess: (next) => {
      qc.setQueryData(key, next)
      invalidateTracked(qc, org)
    },
    onError: (e) => {
      toastError(t, e)
      void qc.invalidateQueries({ queryKey: key })
    },
  })
}

function siteStatusText(c: ReturnType<typeof useT>['analyticsCollection'], status: string) {
  if (status === 'receiving') return c.siteStatusReceiving
  if (status === 'stale') return c.siteStatusStale
  if (status === 'empty') return c.siteStatusEmpty
  return c.siteStatusUnknown
}

export function useAvailableDomains(state: HostState) {
  const availableDomains = React.useMemo(
    () => (state.availableDomains && state.availableDomains.length > 0 ? state.availableDomains : state.dataDomain ? [state.dataDomain] : []),
    [state.availableDomains, state.dataDomain],
  )
  const fallbackDomain =
    state.dataDomain && availableDomains.includes(state.dataDomain) ? state.dataDomain : availableDomains[0] ?? ''
  const [selectedDomain, setSelectedDomain] = React.useState(fallbackDomain)
  const effectiveDomain = availableDomains.includes(selectedDomain) ? selectedDomain : fallbackDomain
  React.useEffect(() => {
    if (selectedDomain !== effectiveDomain) {
      setSelectedDomain(effectiveDomain)
    }
  }, [effectiveDomain, selectedDomain])
  return { availableDomains, selectedDomain: effectiveDomain, setSelectedDomain }
}

export function useUnbindAnalytics(org: string, service: string) {
  const t = useT()
  const c = t.analyticsCollection
  const qc = useQueryClient()
  return useMutation({
    mutationFn: () => request<HostState>(path(org, service), { method: 'DELETE' }),
    onSuccess: (next) => {
      qc.setQueryData(analyticsStateKey(org, service), next)
      invalidateTracked(qc, org)
      try { localStorage.removeItem(manualKey(org, service)) } catch { /* ignore */ }
      toast(c.disconnected)
    },
    onError: (e) => toastError(t, e),
  })
}

/** The site choice when the service has no bound site yet: only sites Evumi authorized for its domains. */
export function SitePicker({
  org,
  service,
  state,
  onConnect,
}: {
  org: string
  service: string
  state: HostState
  onConnect?: (input: { providerId?: string; returnTo: string; dataDomain?: string }) => Promise<void>
}) {
  const t = useT()
  const c = t.analyticsCollection
  const r = t.analyticsReport
  const bind = useBindSite(org, service)
  const unbind = useUnbindAnalytics(org, service)
  const { availableDomains, selectedDomain, setSelectedDomain } = useAvailableDomains(state)
  const providerId = state.connection?.providerId ?? state.providers[0]?.id
  const reconnect = useMutation({
    mutationFn: () => {
      if (!onConnect || !providerId) return Promise.resolve()
      return onConnect({
        providerId,
        returnTo: connectOutcome(window.location.href).href,
        ...(selectedDomain ? { dataDomain: selectedDomain } : {}),
      })
    },
    onError: (e) => toastError(t, e),
  })
  const [outcome] = React.useState(() => connectOutcome(window.location.href))
  React.useEffect(() => {
    if (outcome.result !== null) window.history.replaceState(window.history.state, '', outcome.href)
  }, [outcome])
  const reset = reconnect.reset
  React.useEffect(() => {
    const restored = (e: PageTransitionEvent) => {
      if (e.persisted) reset()
    }
    window.addEventListener('pageshow', restored)
    return () => window.removeEventListener('pageshow', restored)
  }, [reset])
  const canManage = state.capabilities.manage
  const busy = bind.isPending || unbind.isPending || reconnect.isPending || reconnect.isSuccess
  const notice = outcome.result === 'cancelled' ? c.reconnectCancelled : outcome.result === 'failed' ? c.reconnectFailed : null
  return (
    <Card>
      <CardHeader className={SEC_HEAD} icon={<ChartNoAxesColumn />} title={c.siteTitle} description={c.siteBody} />
      <CardBody className={SEC_BODY}>
        {notice && (
          <p role="alert" className="mb-4 font-desc text-sm text-danger-fg">
            {notice}
          </p>
        )}
        {state.sites.length === 0 ? (
          <div className="space-y-4">
            <p className="font-desc text-sm text-description">{c.siteNone(selectedDomain || state.dataDomain || '')}</p>
            {canManage && availableDomains.length > 1 && (
              <Field htmlFor="analytics-site-domain" label={r.connectDomainLabel} hint={r.connectDomainHint}>
                <NativeSelect
                  id="analytics-site-domain"
                  value={selectedDomain}
                  disabled={busy}
                  onChange={(e) => setSelectedDomain(e.target.value)}
                  className="font-mono"
                >
                  {availableDomains.map((dom) => (
                    <option key={dom} value={dom}>
                      {dom}
                    </option>
                  ))}
                </NativeSelect>
              </Field>
            )}
            {canManage && (
              <div className="flex flex-wrap items-center gap-2">
                {onConnect && providerId && (
                  <Button variant="primary" loading={reconnect.isPending || reconnect.isSuccess} disabled={busy} onClick={() => reconnect.mutate()}>
                    {c.siteReconnect}
                  </Button>
                )}
                <Button variant="danger-ghost" loading={unbind.isPending} disabled={busy} onClick={() => unbind.mutate()}>
                  {c.disconnect}
                </Button>
              </div>
            )}
          </div>
        ) : (
          <>
            <ul className="divide-y divide-border-light border-t border-border-light">
              {state.sites.map((site) => (
                <li key={site.id} className="flex items-center justify-between gap-4 py-3">
                  <div className="min-w-0">
                    <p className="truncate font-medium text-title">{site.domain}</p>
                    <p className="font-desc text-sm text-description">{siteStatusText(c, site.dataStatus)}</p>
                  </div>
                  {canManage ? (
                    <Button variant="primary" className="shrink-0" loading={bind.isPending && bind.variables === site.id} disabled={busy} onClick={() => bind.mutate(site.id)}>
                      {c.siteUse}
                    </Button>
                  ) : null}
                </li>
              ))}
            </ul>
            {canManage && (
              <div className="mt-4 space-y-3 border-t border-border-light pt-3">
                {onConnect && providerId && availableDomains.length > state.sites.length && (
                  <Field htmlFor="analytics-site-other-domain" label={r.connectDomainLabel} hint={r.connectDomainHint}>
                    <NativeSelect
                      id="analytics-site-other-domain"
                      value={selectedDomain}
                      disabled={busy}
                      onChange={(e) => setSelectedDomain(e.target.value)}
                      className="font-mono"
                    >
                      {availableDomains.map((dom) => (
                        <option key={dom} value={dom}>
                          {dom}
                        </option>
                      ))}
                    </NativeSelect>
                  </Field>
                )}
                <div className="flex flex-wrap items-center gap-2">
                  {onConnect && providerId && availableDomains.length > state.sites.length && (
                    <Button variant="secondary" size="sm" loading={reconnect.isPending || reconnect.isSuccess} disabled={busy} onClick={() => reconnect.mutate()}>
                      {c.siteReconnect}
                    </Button>
                  )}
                  <Button variant="danger-ghost" size="sm" loading={unbind.isPending} disabled={busy} onClick={() => unbind.mutate()}>
                    {c.disconnect}
                  </Button>
                </div>
              </div>
            )}
          </>
        )}
        {!canManage && <p className="mt-3 font-desc text-sm text-description">{c.siteViewerHint}</p>}
      </CardBody>
    </Card>
  )
}

/**
 * The Evumi connection expired or was revoked. Shown in place of the SDK's own panel, whose
 * button spans the page: the app's empty state, with the one thing there is to do.
 */
export function AnalyticsReconnect({
  org,
  service,
  state,
  onConnect,
}: {
  org: string
  service: string
  state: HostState
  onConnect: (input: { providerId?: string; returnTo: string; dataDomain?: string }) => Promise<void>
}) {
  const t = useT()
  const c = t.analyticsCollection
  const r = t.analyticsReport
  const provider = state.connection?.providerId ?? state.providers[0]?.id
  const { availableDomains, selectedDomain, setSelectedDomain } = useAvailableDomains(state)
  const unbind = useUnbindAnalytics(org, service)
  const connect = useMutation({
    mutationFn: (id: string) =>
      onConnect({
        providerId: id,
        returnTo: connectOutcome(window.location.href).href,
        ...(selectedDomain ? { dataDomain: selectedDomain } : {}),
      }),
    onError: (e) => toastError(t, e),
  })
  // Back from a consent that was cancelled or failed. The SDK's panel says so and cleans the
  // address; it is not mounted in this state, so this does both.
  const [outcome] = React.useState(() => connectOutcome(window.location.href))
  React.useEffect(() => {
    if (outcome.result !== null) window.history.replaceState(window.history.state, '', outcome.href)
  }, [outcome])
  // The browser's Back from the consent page can restore this page as it was left: busy.
  const reset = connect.reset
  React.useEffect(() => {
    const restored = (e: PageTransitionEvent) => {
      if (e.persisted) reset()
    }
    window.addEventListener('pageshow', restored)
    return () => window.removeEventListener('pageshow', restored)
  }, [reset])
  const canManage = state.capabilities.manage
  const canReconnect = canManage && !!provider
  const notice = outcome.result === 'cancelled' ? c.reconnectCancelled : outcome.result === 'failed' ? c.reconnectFailed : null
  return (
    <EmptyState
      icon={Unplug}
      title={c.reconnectTitle}
      body={
        <>
          {canManage ? c.reconnectBody : `${c.reconnectBody} ${c.reconnectViewerHint}`}
          {notice && <span role="alert" className="mt-2 block text-danger-fg">{notice}</span>}
        </>
      }
      action={
        canManage ? (
          <div className="flex w-full max-w-xs flex-col items-center gap-4">
            {canReconnect && availableDomains.length > 1 && (
              <div className="w-full text-left">
                <Field htmlFor="analytics-reconnect-domain" label={r.connectDomainLabel}>
                  <NativeSelect
                    id="analytics-reconnect-domain"
                    value={selectedDomain}
                    disabled={connect.isPending || connect.isSuccess || unbind.isPending}
                    onChange={(e) => setSelectedDomain(e.target.value)}
                    className="font-mono"
                  >
                    {availableDomains.map((dom) => (
                      <option key={dom} value={dom}>
                        {dom}
                      </option>
                    ))}
                  </NativeSelect>
                </Field>
              </div>
            )}
            <div className="flex flex-wrap items-center justify-center gap-2">
              {canReconnect && (
                /* Stays busy after it succeeds: the browser is leaving for Evumi's consent page. */
                <Button variant="primary" loading={connect.isPending || connect.isSuccess} disabled={unbind.isPending} onClick={() => connect.mutate(provider!)}>
                  {c.reconnect}
                </Button>
              )}
              <Button variant="danger-ghost" loading={unbind.isPending} disabled={connect.isPending || connect.isSuccess} onClick={() => unbind.mutate()}>
                {c.disconnect}
              </Button>
            </div>
          </div>
        ) : undefined
      }
    />
  )
}

/** A faint outline of the report to come; decoration only. */
function TrendSilhouette() {
  return (
    <svg aria-hidden viewBox="0 0 600 160" preserveAspectRatio="none" className="pointer-events-none absolute inset-x-0 bottom-0 h-2/5 w-full text-border">
      <path d="M0 130 C60 118 90 124 140 108 S220 92 270 100 S350 70 400 76 S480 48 530 54 S580 34 600 30" fill="none" stroke="currentColor" strokeWidth="2" vectorEffect="non-scaling-stroke" />
      <path d="M0 130 C60 118 90 124 140 108 S220 92 270 100 S350 70 400 76 S480 48 530 54 S580 34 600 30 V160 H0Z" fill="currentColor" opacity="0.18" />
    </svg>
  )
}

/** The Analytics tab's first visit, in place of the report: turn on Edge injection or add the script. */
export function AnalyticsOnboarding({ org, service, state, onDone }: { org: string; service: string; state: HostState; onDone: () => void }) {
  const c = useT().analyticsCollection
  const set = useSetCollection(org, service)
  const [manual, setManual] = React.useState(false)
  const b = bound(state)
  if (!b) return null
  const canManage = state.capabilities.enableCollection
  const failed = state.collection?.mode === 'host' && state.collection.state === 'failed'
  const done = () => {
    try { localStorage.setItem(manualKey(org, service), '1') } catch { /* private mode: just show the report */ }
    onDone()
  }
  return (
    <section className="relative isolate overflow-hidden rounded-lg bg-surface-medium shadow-xs">
      {!manual && <TrendSilhouette />}
      <div className={cn('relative mx-auto flex max-w-xl flex-col items-center px-6 pt-16 text-center sm:pt-20', manual ? 'pb-10' : 'pb-24 sm:pb-28')}>
        <span className="mb-4 flex size-10 items-center justify-center rounded-full bg-fill-weak text-title [&_svg]:size-5"><ChartNoAxesColumn /></span>
        <h2 className="text-2xl font-medium text-title">{c.onboardTitle}</h2>
        <p className="mt-2 text-balance font-desc text-base text-description">{canManage ? c.onboardBody(b.site.domain) : c.viewerHint}</p>
        {failed && <p role="alert" className="mt-2 font-desc text-sm text-danger-fg">{c.failed}</p>}
        <div className="mt-6 flex flex-wrap items-center justify-center gap-2">
          {canManage ? (
            <>
              <Button variant="primary" loading={set.isPending} onClick={() => set.mutate(true)}>{c.enable}</Button>
              <Button variant="ghost" aria-expanded={manual} aria-controls="analytics-manual" onClick={() => setManual((v) => !v)}>{c.manual}</Button>
            </>
          ) : (
            <Button variant="ghost" onClick={onDone}>{c.viewReport}</Button>
          )}
        </div>
        {canManage && manual && (
          <div id="analytics-manual" className="mt-6 w-full text-left">
            <p className="mb-2 font-desc text-sm text-description">{c.manualHint}</p>
            <CodeBlock code={trackerSnippet(b.provider.url, b.site.domain)} language="html" label={c.snippetLabel} wrap />
            <div className="mt-3 flex justify-end">
              <Button onClick={done}>{c.manualDone}</Button>
            </div>
          </div>
        )}
      </div>
    </section>
  )
}

/** Service settings: how visits are collected, and disconnecting Evumi. Shown whenever connected. */
export function ServiceAnalyticsSettings({ org, service }: { org: string; service: string }) {
  const t = useT()
  const c = t.analyticsCollection
  const q = useAnalyticsState(org, service)
  const set = useSetCollection(org, service)
  const [confirm, setConfirm] = React.useState(false)
  const unbind = useUnbindAnalytics(org, service)
  const state = q.data
  const b = state && bound(state)
  if (!state || (!b && (!state.connection || !state.capabilities.manage))) return null

  const mode = state.collection?.mode ?? 'off'
  const phase = state.collection?.state ?? 'idle'
  const injecting = mode === 'host' && phase !== 'idle'
  const canManage = state.capabilities.enableCollection
  const note = mode === 'self' ? c.self : mode === 'host' && phase === 'pending' ? c.pending : mode === 'host' && phase === 'failed' ? c.failed : undefined
  const description = b
    ? c.settingsBody(b.site.domain)
    : state.status === 'reauth_required'
      ? c.reconnectBody
      : state.status === 'provider_unavailable'
        ? state.problem?.message || c.settingsUnboundBody
        : c.settingsUnboundBody
  return (
    <>
      <SettingsCard
        icon={<ChartNoAxesColumn />}
        title={c.settingsTitle}
        description={description}
        footer={
          state.capabilities.manage ? (
            <>
              <p className="font-desc text-sm text-description">{c.disconnectHint}</p>
              <Button type="button" variant="danger-ghost" className="shrink-0" onClick={() => setConfirm(true)}>
                {c.disconnect}
              </Button>
            </>
          ) : undefined
        }
      >
        {b ? (
          <div className="flex flex-col gap-4">
            <div className="rounded-lg bg-fill-weak px-3.5 py-3">
              <SwitchRow
                id="analytics-edge-injection"
                label={c.edgeLabel}
                hint={c.edgeHint}
                warn={note}
                checked={set.isPending ? set.variables : injecting}
                disabled={!canManage || set.isPending || mode === 'self'}
                onChange={(enabled) => set.mutate(enabled)}
              />
            </div>
            {!injecting && mode !== 'self' && (
              <div>
                <p className="mb-2 font-desc text-sm text-description">{c.snippetHint}</p>
                <CodeBlock code={trackerSnippet(b.provider.url, b.site.domain)} language="html" label={c.snippetLabel} wrap />
              </div>
            )}
          </div>
        ) : null}
      </SettingsCard>
      <ConfirmDialog
        open={confirm}
        onOpenChange={setConfirm}
        title={c.disconnectTitle}
        body={c.disconnectHint}
        confirmLabel={c.disconnect}
        danger
        loading={unbind.isPending}
        onConfirm={() => unbind.mutate(undefined, { onSuccess: () => setConfirm(false) })}
      />
    </>
  )
}
