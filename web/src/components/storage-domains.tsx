import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useMutation, useQuery } from '@tanstack/react-query'
import { Plus, Trash2 } from 'lucide-react'
import { errorText, fmtDateTime, useLang, useT } from '@/i18n'
import { RE } from '@/lib/form'
import { storageApi, storageKey, type StorageDomain } from '@/lib/storage'
import { CopyButton, ErrorState } from './common'
import { ConfirmDialog } from './confirm'
import { toastError } from './toast-error'
import { useStorageRefresh, type StorageProps } from './storage'
import { Badge } from './ui/badge'
import { Button } from './ui/button'
import { Callout, Skeleton, toast } from './ui/feedback'
import { Field, Input } from './ui/input'

export function StorageEndpointDomains({ ctx, canWrite }: StorageProps) {
  const t = useT()
  const refresh = useStorageRefresh(ctx)
  const [hostname, setHostname] = React.useState('')
  const [removing, setRemoving] = React.useState<StorageDomain>()
  React.useLayoutEffect(() => {
    if (!removing) return
    // Radix's document listeners can briefly retain the outer highest-layer handler.
    // Handle this nested confirmation at window capture, before either document listener.
    const dismissConfirmation = (event: KeyboardEvent) => {
      if (event.key !== 'Escape') return
      event.preventDefault()
      event.stopImmediatePropagation()
      setRemoving(undefined)
    }
    window.addEventListener('keydown', dismissConfirmation, true)
    return () => window.removeEventListener('keydown', dismissConfirmation, true)
  }, [removing])
  const valid = RE.hostname.test(hostname.trim())
  const domains = useQuery({ queryKey: [...storageKey(ctx), 'endpoint-domains'], queryFn: () => storageApi.endpointDomains(ctx), retry: false, refetchInterval: 5_000 })
  const add = useMutation({ mutationFn: () => storageApi.addEndpointDomain(ctx, hostname.trim().toLowerCase()), onSuccess: () => { setHostname(''); refresh(); toast(t.storage.saved) } })
  const select = useMutation({ mutationFn: (id: string) => storageApi.setEndpointDomain(ctx, id), onSuccess: () => { refresh(); toast(t.storage.endpointChanged) }, onError: (e) => toastError(t, e) })
  const remove = useMutation({ mutationFn: () => storageApi.removeDomain(ctx, removing!.id), onSuccess: () => { setRemoving(undefined); refresh() }, onError: (e) => toastError(t, e) })
  return <div id="storage-endpoint-domains" data-testid="storage-endpoint-domains" className="flex min-w-0 flex-col gap-4">
      <Link to="/o/$org/projects/$project/settings/https" params={{ org: ctx.org, project: ctx.project }} className="self-start rounded-xs text-sm text-link underline-offset-4 hover:underline">{t.projectHTTPS.title}</Link>
      {domains.isError ? <ErrorState error={domains.error} onRetry={() => domains.refetch()} /> : domains.isPending ? <Skeleton className="h-20" /> : <ul className="divide-y divide-border-light">
        {domains.data.items.map((domain) => <EndpointDomainRow key={domain.id} ctx={ctx} canWrite={canWrite} domain={domain} selecting={select.isPending && select.variables === domain.id} onSelect={() => select.mutate(domain.id)} onRemove={() => setRemoving(domain)} />)}
      </ul>}
      {canWrite && <form className="flex min-w-0 flex-col gap-3 sm:flex-row sm:items-start" onSubmit={(e) => { e.preventDefault(); if (valid) add.mutate() }}>
        <Field label={t.storage.domain} htmlFor="storage-api-hostname" className="min-w-0 flex-1" error={add.error ? errorText(t, add.error) : hostname.trim() && !valid ? t.wizard.domainInvalid : undefined}>
          <Input id="storage-api-hostname" value={hostname} onChange={(e) => { add.reset(); setHostname(e.target.value) }} placeholder="s3.example.com" autoComplete="off" spellCheck={false} required />
        </Field>
        <Button variant="primary" type="submit" className="self-start sm:mt-7" loading={add.isPending} disabled={!valid}><Plus />{t.storage.addDomain}</Button>
      </form>}
    <ConfirmDialog open={!!removing} onOpenChange={(v) => !v && setRemoving(undefined)} title={t.storage.endpointRemove} body={t.storage.endpointRemoveHint} confirmLabel={t.common.delete} danger loading={remove.isPending} onConfirm={() => remove.mutate()} />
  </div>
}

function EndpointDomainRow({ ctx, canWrite, domain: d, selecting, onSelect, onRemove }: StorageProps & { domain: StorageDomain; selecting: boolean; onSelect: () => void; onRemove: () => void }) {
  const t = useT()
  const lang = useLang()
  const dns = useMutation({ mutationFn: () => storageApi.checkDomainDNS(ctx, d.id) })
  return <li className="flex min-w-0 flex-col gap-3 py-3">
    <div className="flex min-w-0 flex-wrap items-start justify-between gap-3">
      <div className="min-w-0 flex-1 basis-64">
        <div className="flex min-w-0 items-start gap-2"><code className="min-w-0 flex-1 break-all py-1.5 text-sm text-title">{d.hostname}</code><CopyButton value={`https://${d.hostname}`} /></div>
        <div className="flex flex-wrap gap-1.5">
          <Badge tone={d.cert_status === 'issued' ? 'ok' : d.cert_status === 'failed' ? 'danger' : 'warn'}>{t.certStatus[d.cert_status]}</Badge>
          {d.is_default && <Badge tone="outline">{t.storage.defaultDomain}</Badge>}
          {d.is_primary && <Badge tone="outline">{t.storage.primaryEndpoint}</Badge>}
          {d.storage_custom && <Badge tone="outline">{t.domains.custom}</Badge>}
        </div>
        {d.cert_error && <p className="mt-2 break-words font-desc text-xs text-danger-fg">{d.cert_error}</p>}
      </div>
      {canWrite && <div className="flex shrink-0 flex-wrap items-center gap-2">
        <Button size="sm" loading={dns.isPending} onClick={() => dns.mutate()}>{t.panelDomain.checkDns}</Button>
        {!d.is_primary && <Button size="sm" variant="outline" loading={selecting} disabled={d.cert_status !== 'issued'} title={d.cert_status !== 'issued' ? t.storage.endpointPending : undefined} onClick={onSelect}>{t.storage.useEndpoint}</Button>}
        {d.storage_custom && !d.is_default && !d.is_primary && <Button size="icon-sm" variant="danger-ghost" aria-label={`${t.common.delete} ${d.hostname}`} onClick={onRemove}><Trash2 /></Button>}
      </div>}
    </div>
    {dns.error && <Callout tone="danger">{errorText(t, dns.error)}</Callout>}
    {dns.data && <Callout tone={dns.data.status === 'ok' ? 'ok' : 'warn'}>
      <p>{dns.data.message}</p>
      <dl className="mt-2 grid min-w-0 gap-2 text-xs sm:grid-cols-2">
        <div><dt>{t.panelDomain.dnsResolved}</dt><dd className="break-all font-mono">{dns.data.resolved.join(', ') || '—'}</dd></div>
        <div><dt>{t.panelDomain.dnsExpected}</dt><dd className="break-all font-mono">{dns.data.expected.map((e) => e.ip).join(', ') || '—'}</dd></div>
      </dl>
    </Callout>}
    {d.certificate && <details className="font-desc text-xs text-description">
      <summary className="cursor-pointer rounded-xs text-subtitle focus-visible:outline-2">{t.domains.certificateDetails}</summary>
      <dl className="mt-2 grid grid-cols-[auto_minmax(0,1fr)] gap-x-3 gap-y-1">
        <dt>{t.domains.issuer}</dt><dd className="break-words">{d.certificate.issuer}</dd>
        <dt>{t.domains.coveredNames}</dt><dd className="break-all font-mono">{d.certificate.names.join(', ')}</dd>
        <dt>{t.domains.issuedAt}</dt><dd>{fmtDateTime(lang, d.certificate.not_before)}</dd>
        <dt>{t.domains.expires}</dt><dd>{fmtDateTime(lang, d.certificate.not_after)}</dd>
      </dl>
      <p className="mt-1">{d.certificate.scope === 'platform' ? t.projectHTTPS.platformTitle : t.projectHTTPS.title} · {d.certificate.wildcard ? t.domains.wildcardCert : t.domains.singleCert}</p>
    </details>}
  </li>
}
