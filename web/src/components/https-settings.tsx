import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { ChevronDown, Plus } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { errorText, useT } from '@/i18n'
import { toastError, useMe } from '@/components/shell'
import { CertificateRecords } from '@/components/certificate-records'
import { ConfirmDialog } from '@/components/confirm'
import { SEC_BODY, SEC_HEAD } from '@/components/project-settings'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardHeader } from '@/components/ui/card'
import { Checkbox, Field, Input, NativeSelect, Textarea } from '@/components/ui/input'
import { Callout, toast } from '@/components/ui/feedback'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Badge } from '@/components/ui/badge'
import { Switch } from '@/components/ui/menu'
import { Dot } from '@/components/common'
import type { DNSProvider, PlatformOrg, ProjectHTTPS } from '@/lib/types'

type Certificate = ProjectHTTPS['certificates'][number]
type Scope = 'platform' | 'org'
type Section = 'all' | 'preview' | 'providers' | 'certificates'

/** The certificate request form's effective provider choice before the caller picks one
 * explicitly: the sole candidate when there is exactly one (so a request is never silently sent
 * as "auto match" against a provider whose zones have not been fetched yet - matchProvider has
 * nothing to compare against, so RequestCertificates returns no_provider_for_zone even though
 * the only provider is clearly the intended one), "" (auto match) when there are none or more
 * than one. */
export function defaultProviderID(providers: Pick<DNSProvider, 'id'>[]): string {
  return providers.length === 1 ? providers[0]?.id ?? '' : ''
}

/**
 * DNS providers and certificate requests live at the platform scope (used by generated preview
 * domains) and the organization scope (used by custom domains, shared with projects). A project
 * settings page passes `projectId` to get a request-only view scoped to its own certificates;
 * see docs/PROJECT-HTTPS.md.
 */
export function HTTPSSettings({ scope, org, canWrite, section = 'all', projectId }: { scope: Scope; org: string; canWrite: boolean; section?: Section; projectId?: string }) {
  const t = useT(), h = t.projectHTTPS, qc = useQueryClient()
  const platform = scope === 'platform'
  const platformAdmin = useMe().platform_admin
  const show = (part: 'preview' | 'providers' | 'certificates') => section === 'all' || section === part
  // The two scopes' query keys have different shapes (plain string tuple vs. org-scoped tuple);
  // build the query inline so both branches resolve to the same `useSuspenseQuery` call.
  const { data: raw } = useSuspenseQuery({
    queryKey: (platform ? qk.projectHTTPS('', '') : qk.orgHTTPS(org)) as readonly unknown[],
    queryFn: () => (platform ? api.projectHTTPS('', '') : api.orgHTTPS(org)),
    refetchInterval: (query) => (query.state.data?.certificates.some((c) => ['pending', 'issuing', 'deploying'].includes(c.status)) ? 3000 : 30000),
    refetchOnWindowFocus: 'always' as const,
  })
  const data = projectId ? { ...raw, certificates: raw.certificates.filter((c) => !c.project_id || c.project_id === projectId) } : raw
  const projects = useQuery({ ...q.projects(org), enabled: !platform && !projectId })
  const platformOrgs = useQuery({ ...q.platformOrgs(), enabled: platform })
  const orgName = (id: string) => platformOrgs.data?.items.find((o) => o.id === id)?.name ?? id
  const projectName = (id?: string) => (id ? projects.data?.items.find((p) => p.id === id)?.name ?? id : undefined)
  const [editing, setEditing] = React.useState<DNSProvider | null | undefined>(undefined)
  const [deleting, setDeleting] = React.useState<DNSProvider | undefined>(undefined), [changing, setChanging] = React.useState<Certificate | undefined>(undefined)
  const [provider, setProvider] = React.useState(''), [names, setNames] = React.useState('')
  // A provider picked here and then deleted on this page is no longer a choice.
  const providerValue = (data.providers.some((p) => p.id === provider) ? provider : '') || defaultProviderID(data.providers)
  const [ambiguous, setAmbiguous] = React.useState<string[] | null>(null)
  const refresh = () => qc.invalidateQueries({ queryKey: platform ? qk.projectHTTPS('', '') : qk.orgHTTPS(org) })
  const done = (message: string) => { void refresh(); void qc.invalidateQueries({ queryKey: qk.certificateRecords }); toast(message) }
  const test = useMutation({ mutationFn: (id: string) => (platform ? api.testPlatformDNSProvider(id) : api.testOrgDNSProvider(org, id)), onSuccess: () => toast(h.testOK), onError: (e) => toastError(t, e) })
  const nameList = () => names.split(/\r?\n/).map((s) => s.trim()).filter(Boolean)
  const submit = useMutation({
    mutationFn: (explicitProviderId?: string) => {
      const list = nameList()
      const providerId = explicitProviderId ?? (providerValue || undefined)
      return platform ? api.requestCertificates('', '', providerId, list) : api.requestOrgCertificates(org, providerId, list, projectId)
    },
    onSuccess: () => { setNames(''); setProvider(''); setAmbiguous(null); void refresh(); void qc.invalidateQueries({ queryKey: qk.certificateRecords }); toast(h.requested) },
    onError: (e) => {
      if (e instanceof ApiError && e.code === 'ambiguous_provider' && e.candidates?.length) { setAmbiguous(e.candidates); return }
      setAmbiguous(null)
      toastError(t, e)
    },
  })
  const dbCert = useMutation({ mutationFn: (enabled: boolean) => api.setPlatformDBCertificate(enabled), onSuccess: () => void refresh(), onError: (e) => toastError(t, e) })
  const setDefault = useMutation({ mutationFn: (id: string) => api.setPlatformDefaultDNSProvider(id), onSuccess: () => void refresh(), onError: (e) => toastError(t, e) })
  const [switchingTo, setSwitchingTo] = React.useState<DNSProvider | undefined>(undefined)
  const prevDefault = raw.default_provider_id ?? ''
  const prevCount = prevDefault ? raw.certificates.filter((c) => c.provider_id === prevDefault).length : 0
  const chooseDefault = (id: string) => {
    const next = raw.providers.find((p) => p.id === id)
    if (next && prevDefault && next.id !== prevDefault && prevCount > 0) setSwitchingTo(next)
    else setDefault.mutate(id)
  }
  return <>
    {projectId && <Callout><p>{h.projectNotice}</p><Link to="/o/$org/settings/https" params={{ org }} className="mt-2 inline-block rounded-xs text-link underline underline-offset-4">{h.projectNoticeLink}</Link></Callout>}
    {!(platform && section === 'certificates') && !projectId && <p className="text-base text-description">{platform ? h.platformDescription : h.orgDescription}</p>}
    {platform && show('certificates') && <CertificateRecords />}
    {platform && show('preview') && <Card><CardHeader className={SEC_HEAD} title={h.platformTitle} /><CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
      <p className="text-sm text-description">{h.platformHint}</p>
      <p className="break-all text-sm">{h.baseDomain}: {data.base_domain || '—'}</p>
      <Field htmlFor="https-default-provider" label={h.defaultProvider}><NativeSelect id="https-default-provider" value={data.default_provider_id ?? ''} disabled={setDefault.isPending || !data.base_domain} onChange={(e) => chooseDefault(e.target.value)}><option value="">{h.noDefault}</option>{data.providers.map((p) => <option key={p.id} value={p.id}>{p.name}</option>)}</NativeSelect></Field>
    </CardBody></Card>}
    {platform && switchingTo && <SwitchDefaultDialog next={switchingTo} prev={raw.providers.find((p) => p.id === prevDefault)} count={prevCount} onClose={() => setSwitchingTo(undefined)} onDone={() => { setSwitchingTo(undefined); done(h.defaultSwitched) }} />}
    {!canWrite && <Callout>{h.owner}</Callout>}
    {show('providers') && !projectId && <Card><CardHeader className={SEC_HEAD} description={h.providerHint}
      actions={canWrite && data.providers.length > 0 && <Button size="sm" onClick={() => setEditing(null)}><Plus />{h.addProvider}</Button>} /><CardBody className={SEC_BODY}>
      {data.providers.length === 0
        ? <div className="flex flex-col items-start gap-3 rounded-lg border border-dashed border-border bg-fill-weak px-4 py-4">
            <p className="text-base font-medium text-title">{h.noProviders}</p>
            {canWrite && <Button size="sm" variant="primary" onClick={() => setEditing(null)}><Plus />{h.addProvider}</Button>}
          </div>
        : <ul className="divide-y divide-border-light rounded-lg border border-border-light" data-testid="https-providers">{data.providers.map((p) => {
          const shared = p.source === 'platform' && p.shared
          return <li key={p.id} className="flex flex-wrap items-center gap-3 px-3 py-2.5 sm:px-4">
            <div className="min-w-0 flex-1 basis-full sm:basis-0">
              <p className="flex items-center gap-1.5 break-words text-base font-medium text-title">{p.name}{shared && <Badge tone="outline">{h.shared}</Badge>}</p>
              <p className="flex items-center gap-1.5 text-sm text-description">{providerName(p.kind)}<span aria-hidden>·</span><Dot tone="ok" />{h.configured}</p>
              <p className="mt-1 break-all text-xs text-description">{h.zones}: {p.zones?.length ? p.zones.join(', ') : h.zonesNone}</p>
              {shared && <p className="mt-1 text-xs text-description">{h.sharedHint}</p>}
              {platform && !shared && <p className="mt-1 text-xs text-description">{h.sharedWith}: {p.shared_org_ids?.length ? p.shared_org_ids.map(orgName).join(', ') : h.sharedWithNone}</p>}
            </div>
            {canWrite && !shared && <div className="flex shrink-0 gap-1 max-sm:-ml-2"><Button size="sm" variant="ghost" loading={test.isPending && test.variables === p.id} disabled={test.isPending} onClick={() => test.mutate(p.id)}>{h.test}</Button><Button size="sm" variant="ghost" onClick={() => setEditing(p)}>{h.edit}</Button><Button size="sm" variant="ghost" data-testid="https-provider-delete" onClick={() => setDeleting(p)}>{h.deleteProvider}</Button></div>}
          </li>
        })}</ul>}
    </CardBody></Card>}
    {platform && show('providers') && !projectId && <DBCertificateCard data={data} enabled={!!data.db_certificate?.enabled} status={data.db_certificate?.status ?? 'off'} reason={data.db_certificate?.reason} error={data.db_certificate?.error} saving={dbCert.isPending} onToggle={(v) => dbCert.mutate(v)} />}
    {canWrite && !projectId && <Dialog open={editing !== undefined} onOpenChange={(open) => { if (!open) setEditing(undefined) }}>
      {editing !== undefined && <DialogContent title={editing ? `${h.edit} · ${editing.name}` : h.addProvider}>
        <ProviderForm key={editing?.id ?? 'new'} scope={scope} org={org} provider={editing} onClose={() => setEditing(undefined)} onSaved={() => { setEditing(undefined); void refresh() }} />
      </DialogContent>}
    </Dialog>}
    {canWrite && deleting && <DeleteProviderDialog scope={scope} org={org} provider={deleting} data={raw} onClose={() => setDeleting(undefined)} onDone={() => { setDeleting(undefined); done(h.providerDeleted) }} />}
    {canWrite && changing && <ChangeProviderDialog scope={scope} org={org} certificate={changing} providers={raw.providers} onClose={() => setChanging(undefined)} onDone={() => { setChanging(undefined); done(h.providerChanged) }} />}
    {canWrite && show('certificates') && <Card><CardHeader className={SEC_HEAD} title={h.batch} /><CardBody className={SEC_BODY}>
      {data.providers.length === 0 ? <p className="font-desc text-sm text-description">{projectId ? h.projectNeedProvider : h.needProvider}</p>
      : <form className="flex flex-col gap-4" onSubmit={(e) => { e.preventDefault(); submit.mutate(undefined) }}>
        <Field htmlFor="https-provider" label={h.provider}><NativeSelect id="https-provider" value={providerValue} onChange={(e) => setProvider(e.target.value)}><option value="">{h.autoMatch}</option>{data.providers.map((p) => <option key={p.id} value={p.id}>{p.name}{p.source === 'platform' && p.shared ? ` (${h.shared})` : ''}</option>)}</NativeSelect></Field>
        <Field htmlFor="https-names" label={h.names} hint={h.namesHint}><Textarea id="https-names" value={names} onChange={(e) => setNames(e.target.value)} placeholder={platform ? `*.org.${data.base_domain || 'preview.example.com'}` : '*.app.example.com\napp.example.com'} required maxLength={5100} rows={3} /></Field>
        <p className="text-sm text-description">{h.deadline}</p>
        {submit.error && !ambiguous && <Callout tone="danger">{errorText(t, submit.error)}</Callout>}
        <Button type="submit" variant="primary" className="self-start" disabled={!names.trim()} loading={submit.isPending}>{h.submit}</Button>
      </form>}
      <FailedCertificateRetry key={`${scope}/${org}/${projectId ?? ''}`} scope={scope} org={org} data={data} />
    </CardBody></Card>}
    <Dialog open={!!ambiguous} onOpenChange={(open) => { if (!open) setAmbiguous(null) }}>
      {ambiguous && <DialogContent title={h.ambiguousTitle}>
        <p className="text-sm text-description">{h.ambiguousBody(nameList()[0] ?? '')}</p>
        <div className="mt-3 flex flex-col gap-2">
          {ambiguous.map((id) => {
            const p = data.providers.find((x) => x.id === id)
            return <Button key={id} variant="secondary" className="justify-start" loading={submit.isPending} onClick={() => submit.mutate(id)}>{p?.name ?? id}</Button>
          })}
        </div>
      </DialogContent>}
    </Dialog>
    {show('certificates') && data.certificates.length > 0 && <Card><CardHeader className={SEC_HEAD} title={h.list} /><CardBody className={SEC_BODY}>
      <ul className="divide-y divide-border-light rounded-lg border border-border-light" data-testid="https-certificates">
        {data.certificates.map((c) => <li key={c.id} className="flex flex-wrap items-center gap-3 px-3 py-2.5 sm:px-4">
          <div className="min-w-0 flex-1 basis-full sm:basis-0">
            <p className="break-all font-mono text-sm text-title">{c.name}</p>
            <p className="text-xs text-description">
              {!platform && !projectId && c.project_id && <>{h.projectColumn}: {projectName(c.project_id)} · </>}
              {data.providers.find((p) => p.id === c.provider_id)?.name ?? '—'}
            </p>
            {c.error === 'shared_revoked' && <p className="mt-0.5 text-xs text-warning-fg">{h.sharedRevoked}</p>}
          </div>
          <span role="status"><Badge tone={c.status === 'issued' ? 'ok' : c.status === 'failed' ? 'danger' : 'warn'}>{t.certStatus[c.status]}</Badge></span>
          {canWrite && data.providers.some((p) => p.id !== c.provider_id) && <Button size="sm" variant="ghost" className="shrink-0 max-sm:ml-auto" data-testid="https-certificate-change-provider" disabled={c.status === 'issuing'} onClick={() => setChanging(c)}>{h.changeProvider}</Button>}
        </li>)}
      </ul>
    </CardBody></Card>}
    {!platform && show('certificates') && <Callout><p>{h.recordsNotice}</p>{platformAdmin ? <Link to="/o/$org/settings/platform" params={{ org }} search={{ section: 'certificates' }} className="mt-2 inline-block rounded-xs text-link underline underline-offset-4">{h.recordsLink}</Link> : <p className="mt-1 text-xs text-description">{h.recordsAdmin}</p>}</Callout>}
  </>
}

/** Second confirmation before a provider and its credentials are deleted. A provider that still
 * renews certificates (or is the platform default) needs a replacement, which the server applies
 * in the same request. */
function DeleteProviderDialog({ scope, org, provider, data, onClose, onDone }: { scope: Scope; org: string; provider: DNSProvider; data: ProjectHTTPS; onClose: () => void; onDone: () => void }) {
  const t = useT(), h = t.projectHTTPS
  const platform = scope === 'platform'
  const [replacement, setReplacement] = React.useState('')
  const count = data.certificates.filter((c) => c.provider_id === provider.id).length
  const isDefault = platform && data.default_provider_id === provider.id
  const inUse = count > 0 || isDefault
  const others = data.providers.filter((p) => p.id !== provider.id)
  const remove = useMutation({
    mutationFn: () => {
      const replaceWith = inUse ? replacement : undefined
      return platform ? api.deletePlatformDNSProvider(provider.id, replaceWith) : api.deleteOrgDNSProvider(org, provider.id, replaceWith)
    },
    onSuccess: onDone,
  })
  return <ConfirmDialog open onOpenChange={(v) => { if (!v) onClose() }} title={h.deleteProviderTitle(provider.name)} body={h.deleteProviderBody} confirmLabel={h.deleteProvider} danger
    loading={remove.isPending} confirmDisabled={inUse && !replacement} onConfirm={() => remove.mutate()}>
    <div className="flex flex-col gap-3">
      {inUse && (others.length === 0
        ? <Callout tone="warn">{count > 0 ? h.replacementNone(count) : h.replacementNoneDefault}</Callout>
        : <Field htmlFor="https-provider-replacement" label={h.replacement} hint={h.replacementHint(count, isDefault)}>
            <NativeSelect id="https-provider-replacement" value={replacement} disabled={remove.isPending} onChange={(e) => setReplacement(e.target.value)}>
              <option value="">{h.replacementPlaceholder}</option>
              {others.map((p) => <option key={p.id} value={p.id}>{p.name}{p.source === 'platform' && p.shared ? ` (${h.shared})` : ''}</option>)}
            </NativeSelect>
          </Field>)}
      {remove.error && <Callout tone="danger">{errorText(t, remove.error)}</Callout>}
    </div>
  </ConfirmDialog>
}

/** Switching the default provider while certificates still renew through the old one: offer to move them along. */
function SwitchDefaultDialog({ next, prev, count, onClose, onDone }: { next: DNSProvider; prev?: DNSProvider; count: number; onClose: () => void; onDone: () => void }) {
  const t = useT(), h = t.projectHTTPS
  const [rebind, setRebind] = React.useState(true)
  const sw = useMutation({ mutationFn: () => api.setPlatformDefaultDNSProvider(next.id, rebind), onSuccess: onDone })
  return <ConfirmDialog open onOpenChange={(v) => { if (!v) onClose() }} title={h.switchDefaultTitle} body={h.switchDefaultBody(next.name)} loading={sw.isPending} onConfirm={() => sw.mutate()}>
    <div className="flex flex-col gap-3">
      <div className="flex flex-col gap-1">
        <label className="flex items-center justify-between gap-3 text-base text-title"><span className="min-w-0">{h.rebindCertificates(count, prev?.name ?? '—')}</span><Switch checked={rebind} disabled={sw.isPending} onCheckedChange={setRebind} aria-label={h.rebindCertificates(count, prev?.name ?? '—')} /></label>
        <p className="text-xs text-description">{h.changeProviderHint}</p>
      </div>
      {sw.error && <Callout tone="danger">{errorText(t, sw.error)}</Callout>}
    </div>
  </ConfirmDialog>
}

/** Moves a certificate's renewals to another provider; the issued certificate keeps serving. */
function ChangeProviderDialog({ scope, org, certificate, providers, onClose, onDone }: { scope: Scope; org: string; certificate: Certificate; providers: DNSProvider[]; onClose: () => void; onDone: () => void }) {
  const t = useT(), h = t.projectHTTPS
  const others = providers.filter((p) => p.id !== certificate.provider_id)
  const [target, setTarget] = React.useState(others[0]?.id ?? '')
  const change = useMutation({
    mutationFn: () => (scope === 'platform' ? api.setPlatformCertificateProvider(certificate.id, target) : api.setOrgCertificateProvider(org, certificate.id, target)),
    onSuccess: onDone,
  })
  return <Dialog open onOpenChange={(open) => { if (!open && !change.isPending) onClose() }}>
    <DialogContent title={h.changeProvider}>
      <form className="flex flex-col gap-4" onSubmit={(e) => { e.preventDefault(); if (target && !change.isPending) change.mutate() }}>
        <p className="break-all font-mono text-sm text-title">{certificate.name}</p>
        <Field htmlFor="https-certificate-provider" label={h.newProviderLabel} hint={h.changeProviderHint}>
          <NativeSelect id="https-certificate-provider" value={target} onChange={(e) => setTarget(e.target.value)}>{others.map((p) => <option key={p.id} value={p.id}>{p.name}{p.source === 'platform' && p.shared ? ` (${h.shared})` : ''}</option>)}</NativeSelect>
        </Field>
        {change.error && <Callout tone="danger">{errorText(t, change.error)}</Callout>}
        <div className="flex justify-end gap-2 max-sm:[&>*]:flex-1"><Button type="button" disabled={change.isPending} onClick={onClose}>{t.common.cancel}</Button><Button type="submit" variant="primary" loading={change.isPending} disabled={!target}>{t.common.save}</Button></div>
      </form>
    </DialogContent>
  </Dialog>
}

function DBCertificateCard({ data, enabled, status, reason, error, saving, onToggle }: { data: ProjectHTTPS; enabled: boolean; status: 'issued' | 'pending' | 'failed' | 'off'; reason?: string; error?: string; saving: boolean; onToggle: (v: boolean) => void }) {
  const t = useT(), h = t.projectHTTPS
  return <Card data-testid="https-db-certificate">
    <CardHeader className={SEC_HEAD} title={h.dbCertTitle} actions={<label className="flex items-center gap-2 text-base font-medium text-title"><span>{h.dbCertEnable}</span><Switch checked={enabled} disabled={saving} onCheckedChange={onToggle} aria-label={h.dbCertEnable} /></label>} />
    <CardBody className={`${SEC_BODY} flex flex-col gap-2`}>
      <p className="font-desc text-sm text-description">{h.dbCertHint(data.base_domain || 'preview.example.com')}</p>
      <p className="text-sm"><Badge tone={status === 'issued' ? 'ok' : status === 'failed' ? 'danger' : status === 'pending' ? 'warn' : 'outline'}>{h.dbCertStatus[status]}</Badge></p>
      {enabled && reason === 'no_default_provider' && <Callout tone="warn">{h.dbCertNoProvider}</Callout>}
      {status === 'failed' && error && <p className="font-desc text-sm text-danger" data-testid="https-db-certificate-error">{error}</p>}
    </CardBody>
  </Card>
}

function FailedCertificateRetry({ scope, org, data }: { scope: Scope; org: string; data: ProjectHTTPS }) {
  const t = useT(), h = t.projectHTTPS, qc = useQueryClient()
  const platform = scope === 'platform'
  const [selectedID, setSelectedID] = React.useState(''), [retriedID, setRetriedID] = React.useState('')
  const failed = data.certificates.filter((c) => c.status === 'failed')
  const selected = failed.find((c) => c.id === selectedID) ?? failed[0]
  const retried = data.certificates.find((c) => c.id === retriedID)
  const key = platform ? qk.projectHTTPS('', '') : qk.orgHTTPS(org)
  const retry = useMutation({
    mutationFn: (id: string) => (platform ? api.retryProjectCertificate('', '', id) : api.retryOrgCertificate(org, id)),
    onSuccess: (updated, id) => { qc.setQueryData(key, updated); setRetriedID(id); setSelectedID(''); void qc.invalidateQueries({ queryKey: key, exact: true }); void qc.invalidateQueries({ queryKey: qk.certificateRecords }); toast(h.retryQueued) },
  })
  if (!failed.length && !retried) return null
  return <div className="mt-5 flex min-w-0 flex-col gap-3 border-t border-border-light pt-4" data-testid="certificate-retry">
    {selected && <form className="flex min-w-0 flex-col gap-3 sm:flex-row sm:items-end" onSubmit={(e) => { e.preventDefault(); if (!retry.isPending) retry.mutate(selected.id) }}>
      <Field htmlFor="https-retry-request" label={h.retryFailed} className="min-w-0 flex-1">
        <NativeSelect id="https-retry-request" aria-describedby="https-retry-hint" value={selected.id} disabled={retry.isPending} onChange={(e) => { setSelectedID(e.target.value); retry.reset() }}>{failed.map((c) => <option key={c.id} value={c.id}>{c.name}</option>)}</NativeSelect>
      </Field>
      <Button type="submit" className="self-start sm:self-end" loading={retry.isPending}>{h.retry}</Button>
    </form>}
    {selected && <p id="https-retry-hint" className="text-xs text-description">{h.retryHint}</p>}
    {selected?.error && selected.error !== 'shared_revoked' && <p className="break-words text-xs text-danger-fg">{selected.error}</p>}
    {retry.error && <Callout tone="danger">{errorText(t, retry.error)}</Callout>}
    {retried && <p role="status" className="break-words text-sm text-description"><span className="font-mono">{retried.name}</span> · {t.certStatus[retried.status]}</p>}
  </div>
}
function providerName(kind: DNSProvider['kind']) { return { cloudflare: 'Cloudflare', route53: 'Amazon Route 53', digitalocean: 'DigitalOcean', hetzner: 'Hetzner', alidns: 'Aliyun DNS', tencentcloud: 'Tencent Cloud DNSPod', baiducloud: 'Baidu Cloud DNS' }[kind] }
/** Field labels for the cloud key pair, in each console's own words. */
function keyLabels(kind: DNSProvider['kind']) { return { alidns: ['AccessKey ID', 'AccessKey Secret'], tencentcloud: ['SecretId', 'SecretKey'], baiducloud: ['Access Key ID', 'Secret Access Key'], route53: ['Access key ID', 'Secret access key'], cloudflare: ['', ''], digitalocean: ['', ''], hetzner: ['', ''] }[kind] }
/** Token kinds take one API token; the rest take a key ID + secret pair. */
export function credentialShape(kind: DNSProvider['kind']): 'token' | 'pair' { return kind === 'cloudflare' || kind === 'digitalocean' || kind === 'hetzner' ? 'token' : 'pair' }

/** A checklist of every organization, for the platform provider's `shared_org_ids` (GET
 * /platform/orgs replaced a free-text org id field here). Checked organizations sort first. */
function SharedOrgPicker({ selected, onChange }: { selected: string[]; onChange: (ids: string[]) => void }) {
  const t = useT(), h = t.projectHTTPS
  const { data, isPending, error } = useQuery(q.platformOrgs())
  const checked = new Set(selected)
  const toggle = (id: string) => onChange(checked.has(id) ? selected.filter((x) => x !== id) : [...selected, id])
  if (isPending) return <p className="text-sm text-description">{h.sharedWithLoading}</p>
  if (error) return <Callout tone="danger">{errorText(t, error)}</Callout>
  const orgs = data.items
  if (!orgs.length) return <p className="text-sm text-description">{h.sharedWithEmpty}</p>
  const ordered = [...orgs].sort((a, b) => {
    if (checked.has(a.id) !== checked.has(b.id)) return checked.has(a.id) ? -1 : 1
    return a.name.localeCompare(b.name)
  })
  return <div data-testid="shared-org-picker">
    <ul className="max-h-48 overflow-y-auto divide-y divide-border-light rounded-sm border border-border-light">
      {ordered.map((o: PlatformOrg) => <li key={o.id}>
        <label className="flex cursor-pointer items-center gap-2 px-3 py-2 text-sm text-body hover:bg-fill-weak">
          <Checkbox checked={checked.has(o.id)} onChange={() => toggle(o.id)} />
          <span className="min-w-0 flex-1 truncate">{o.name}<span className="ml-1.5 text-description">{o.slug}</span></span>
        </label>
      </li>)}
    </ul>
    {data.truncated && <p className="mt-1 text-xs text-description">{h.sharedWithTruncated}</p>}
  </div>
}
function ProviderForm({ scope, org, provider, onClose, onSaved }: { scope: Scope; org: string; provider: DNSProvider | null; onClose: () => void; onSaved: () => void }) {
  const t = useT(), h = t.projectHTTPS
  const platform = scope === 'platform'
  const [name, setName] = React.useState(provider?.name ?? ''), [token, setToken] = React.useState('')
  const [kind, setKind] = React.useState<DNSProvider['kind']>(provider?.kind ?? 'cloudflare'), [keyID, setKeyID] = React.useState(''), [keySecret, setKeySecret] = React.useState('')
  const [sharedWith, setSharedWith] = React.useState<string[]>(provider?.shared_org_ids ?? [])
  // Baidu advanced settings (seconds); blank = keep the saved value (defaults on create). Sealed with the keys, so they are sent only with a key pair.
  const [ttl, setTTL] = React.useState(''), [propagation, setPropagation] = React.useState('')
  const clearSecrets = () => { setToken(''); setKeyID(''); setKeySecret(''); setTTL(''); setPropagation('') }
  const [saving, setSaving] = React.useState(false)
  const shape = credentialShape(kind)
  const save = async () => {
    if (saving) return
    setSaving(true)
    try {
      const advanced = kind === 'baiducloud' && keyID && keySecret ? { ...(ttl ? { ttl: Number(ttl) } : {}), ...(propagation ? { propagation_timeout: Number(propagation) } : {}) } : {}
      const body = { id: provider?.id, name, kind, ...(shape === 'token' ? { token } : { key_id: keyID, key_secret: keySecret, ...advanced }) }
      if (platform) await api.setPlatformDNSProvider({ ...body, shared_org_ids: sharedWith })
      else await api.saveOrgDNSProvider(org, body)
      clearSecrets()
      toast(h.saved)
      onSaved()
    } catch (e) { toastError(t, e) } finally { setSaving(false) }
  }
  React.useEffect(() => { const clear = () => { if (document.hidden) clearSecrets() }; document.addEventListener('visibilitychange', clear); return () => document.removeEventListener('visibilitychange', clear) }, [])
  return <form className="flex flex-col gap-4" onSubmit={(e) => { e.preventDefault(); void save() }}>
    <Field htmlFor="dns-kind" label={h.provider}><NativeSelect id="dns-kind" value={kind} disabled={!!provider} onChange={(e) => { setKind(e.target.value as DNSProvider['kind']); clearSecrets() }}>{(['cloudflare', 'route53', 'digitalocean', 'hetzner', 'alidns', 'tencentcloud', 'baiducloud'] as const).map((k) => <option key={k} value={k}>{providerName(k)}</option>)}</NativeSelect></Field>
    <Field htmlFor="dns-name" label={h.name}><Input id="dns-name" value={name} onChange={(e) => setName(e.target.value)} maxLength={80} required /></Field>
    {shape === 'token' ? <Field htmlFor="dns-token" label={kind === 'digitalocean' ? h.tokenDO : kind === 'hetzner' ? h.tokenHetzner : h.token} hint={kind === 'digitalocean' ? h.tokenHintDO : kind === 'hetzner' ? h.tokenHintHetzner : h.tokenHint}><Input id="dns-token" type="password" autoComplete="new-password" value={token} onChange={(e) => setToken(e.target.value)} required={!provider} maxLength={4096} /></Field> : <>
      <p className="text-sm text-description">{kind === 'route53' ? h.keyHintRoute53 : h.keyHint}</p>
      <Field htmlFor="dns-key-id" label={keyLabels(kind)[0]}><Input id="dns-key-id" type="password" autoComplete="off" value={keyID} onChange={(e) => setKeyID(e.target.value)} required={!provider || !!keySecret} maxLength={4096} /></Field>
      <Field htmlFor="dns-key-secret" label={keyLabels(kind)[1]}><Input id="dns-key-secret" type="password" autoComplete="new-password" value={keySecret} onChange={(e) => setKeySecret(e.target.value)} required={!provider || !!keyID} maxLength={4096} /></Field>
      {kind === 'baiducloud' && <details className="group rounded-lg border border-border-light" data-testid="dns-advanced">
        <summary className="flex cursor-pointer list-none items-center justify-between gap-2 px-3 py-2 text-sm text-body [&::-webkit-details-marker]:hidden">{h.advanced}<ChevronDown className="size-4 shrink-0 transition-transform group-open:rotate-180" /></summary>
        <div className="flex flex-col gap-4 px-3 pb-3">
          <p className="text-xs text-description">{h.advancedHint}</p>
          <Field htmlFor="dns-ttl" label={h.ttl} hint={h.ttlHint}><Input id="dns-ttl" type="number" inputMode="numeric" min={300} max={86400} placeholder="300" value={ttl} onChange={(e) => setTTL(e.target.value)} disabled={!keyID || !keySecret} /></Field>
          <Field htmlFor="dns-propagation" label={h.propagationTimeout} hint={h.propagationTimeoutHint}><Input id="dns-propagation" type="number" inputMode="numeric" min={30} max={300} placeholder="120" value={propagation} onChange={(e) => setPropagation(e.target.value)} disabled={!keyID || !keySecret} /></Field>
        </div>
      </details>}
    </>}
    {platform && <Field htmlFor="dns-shared-with" label={h.sharedWith} hint={h.sharedWithHint}><SharedOrgPicker selected={sharedWith} onChange={setSharedWith} /></Field>}
    <div className="flex justify-end gap-2 max-sm:[&>*]:flex-1"><Button type="button" disabled={saving} onClick={() => { clearSecrets(); onClose() }}>{t.common.cancel}</Button><Button type="submit" variant="primary" loading={saving}>{t.common.save}</Button></div>
  </form>
}
