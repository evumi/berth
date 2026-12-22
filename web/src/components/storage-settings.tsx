import * as React from 'react'
import { useMutation, useQuery } from '@tanstack/react-query'
import { ExternalLink, Globe, LockKeyhole, Plus, RefreshCw, Trash2, Unplug } from 'lucide-react'
import { q } from '@/lib/queries'
import { httpUrl, parseCors, storageApi, storageKey, type StoragePermission, type StorageReplicaInput } from '@/lib/storage'
import { STORAGE_SNIPPETS, type StorageSnippet } from '@/lib/storage-snippets'
import { fmtBytes } from '@/lib/utils'
import { errorText, fmtDateTime, useLang, useT } from '@/i18n'
import { toastError } from './toast-error'
import { CopyButton, ErrorState, Segmented } from './common'
import { ConfirmDialog } from './confirm'
import { CodeBlock } from './code-block'
import { CodeEditor } from './code-editor'
import { useStorageRefresh, useStorageReturnFocus, type StorageBucketProps } from './storage'
import { SEC_BODY, SEC_HEAD } from './project-settings'
import { Badge } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardBody, CardHeader } from './ui/card'
import { Dialog, DialogContent } from './ui/dialog'
import { Callout, Skeleton, toast } from './ui/feedback'
import { Field, Input, NativeSelect, Radio } from './ui/input'

export function StorageConnections({ ctx, bucket, view, canWrite }: StorageBucketProps) {
  const t = useT()
  const refresh = useStorageRefresh(ctx)
  const services = useQuery(q.services(ctx.org, ctx.project))
  const [service, setService] = React.useState('')
  const [permission, setPermission] = React.useState<StoragePermission>('read')
  const [removing, setRemoving] = React.useState('')
  const bindings = view.bindings.filter((b) => b.bucket === bucket.id && b.status !== 'revoked')
  const apps = (services.data?.items ?? []).filter((s) => s.source.type !== 'database' && s.id !== view.service_id)
  const bind = useMutation({ mutationFn: () => storageApi.bind(ctx, { service_id: service, bucket: bucket.id, permission }), onSuccess: () => { setService(''); refresh(); toast(t.storage.redeploy) } })
  const unbind = useMutation({ mutationFn: () => storageApi.unbind(ctx, removing), onSuccess: () => { setRemoving(''); refresh(); toast(t.storage.redeploy) }, onError: (e) => toastError(t, e) })
  return <div className="flex min-w-0 flex-col gap-4" data-testid="storage-connections">
    <Card><CardHeader className={SEC_HEAD} title={t.storage.bind} description={t.storage.injected} /><CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
      <Callout>{t.storage.redeploy}</Callout>
      <dl className="grid min-w-0 gap-3 rounded-lg bg-fill-weak p-3.5 sm:grid-cols-2">
        <div className="min-w-0"><dt className="font-desc text-xs text-description">{t.storage.endpoint}</dt><dd className="flex min-h-8 min-w-0 items-start gap-2"><code className="min-w-0 flex-1 break-all py-2 text-sm leading-4 text-title">{view.endpoint}</code><CopyButton value={view.endpoint} /></dd></div>
        <div className="min-w-0"><dt className="font-desc text-xs text-description">{t.storage.region}</dt><dd className="min-h-8 break-all py-2 font-mono text-sm leading-4 text-title">{view.region}</dd></div>
        <div className="min-w-0"><dt className="font-desc text-xs text-description">{t.storage.bucket}</dt><dd className="min-h-8 break-all py-2 font-mono text-sm leading-4 text-title">{bucket.name}</dd></div>
      </dl>
      {bindings.length ? <ul className="divide-y divide-border-light border-y border-border-light">{bindings.map((b) => <li key={b.id} className="flex flex-wrap items-center gap-3 py-2.5"><span className="min-w-0 flex-1 truncate font-medium text-title">{apps.find((s) => s.id === b.service_id)?.name ?? b.service_id}</span><Badge tone="outline">{t.storage[b.permission]}</Badge>{canWrite && (b.locked ? <span title={t.storage.unbindLocked}><Button size="icon-sm" variant="ghost" disabled aria-label={t.storage.unbindLocked}><Unplug /></Button></span> : <Button size="icon-sm" variant="danger-ghost" aria-label={`${t.storage.unbind} ${apps.find((s) => s.id === b.service_id)?.name ?? b.service_id}`} title={t.storage.unbind} onClick={() => setRemoving(b.id)}><Unplug /></Button>)}</li>)}</ul> : <p className="font-desc text-sm text-description">{t.storage.noBindings}</p>}
      {services.isError && <ErrorState error={services.error} onRetry={() => services.refetch()} />}
      {canWrite && <form className="flex flex-col gap-3" onSubmit={(e) => { e.preventDefault(); if (service) bind.mutate() }}>
        <div className="grid gap-3 sm:grid-cols-2"><Field label={t.storage.service} htmlFor="storage-app"><NativeSelect id="storage-app" required value={service} onChange={(e) => setService(e.target.value)}><option value="">{t.storage.choose}</option>{apps.map((s) => <option key={s.id} value={s.id}>{s.name}</option>)}</NativeSelect></Field><Field label={t.storage.permission} htmlFor="storage-permission"><NativeSelect id="storage-permission" value={permission} onChange={(e) => setPermission(e.target.value as StoragePermission)}><option value="read">{t.storage.read}</option><option value="write">{t.storage.write}</option></NativeSelect></Field></div>
        {!services.isPending && !apps.length && <p className="font-desc text-sm text-description">{t.storage.noApps}</p>}
        {bind.error && <Callout tone="danger">{errorText(t, bind.error)}</Callout>}
        <Button type="submit" variant="primary" className="self-start" disabled={!service} loading={bind.isPending}>{t.storage.bind}</Button>
      </form>}
    </CardBody></Card>
    <ConfirmDialog open={!!removing} onOpenChange={(v) => !v && setRemoving('')} title={t.storage.unbindTitle} body={t.storage.unbindHint} confirmLabel={t.storage.unbind} loading={unbind.isPending} onConfirm={() => unbind.mutate()} />
  </div>
}

export function StorageDocs() {
  const t = useT()
  const [snippet, setSnippet] = React.useState<StorageSnippet>('javascript')
  const examples = STORAGE_SNIPPETS.find((item) => item.id === snippet)!
  return <div className="flex min-w-0 flex-col gap-4" data-testid="storage-docs">
    <Callout>{t.storage.injected}</Callout>
    <Card><CardHeader className={SEC_HEAD} title={t.storage.snippets} description={t.storage.sdkHint} /><CardBody className={`${SEC_BODY} flex min-w-0 flex-col gap-3`}>
      <CodeBlock code={examples.code} language={examples.lang} testId="storage-snippet" tabs={<Segmented<StorageSnippet> size="sm" value={snippet} onChange={setSnippet} options={STORAGE_SNIPPETS.map((s) => ({ value: s.id, label: s.id === 'browser' ? 'Browser' : s.label }))} className="border-transparent bg-transparent" />} />
      {examples.install && <CodeBlock code={examples.install} language="bash" tone="terminal" wrap testId="storage-install" />}
      {snippet === 'browser' && <Callout>{t.storage.browserHint}</Callout>}
    </CardBody></Card>
  </div>
}

export function StorageSettings({ ctx, bucket, canWrite }: StorageBucketProps) {
  const t = useT()
  const refresh = useStorageRefresh(ctx)
  const [publishing, setPublishing] = React.useState(false)
  const [cors, setCors] = React.useState(JSON.stringify(bucket.cors ?? [], null, 2))
  const [hostname, setHostname] = React.useState('')
  const [removeID, setRemoveID] = React.useState('')
  const corsRules = parseCors(cors)
  const domains = useQuery({ queryKey: [...storageKey(ctx), 'domains', bucket.id], queryFn: () => storageApi.domains(ctx, bucket.name), retry: false, refetchInterval: (q) => q.state.data?.items.some((d) => ['pending', 'issuing', 'deploying'].includes(d.cert_status)) ? 5_000 : false })
  const access = useMutation({ mutationFn: (isPublic: boolean) => storageApi.updateBucket(ctx, bucket.id, { public: isPublic }), onSuccess: () => { setPublishing(false); refresh(); toast(t.storage.saved) }, onError: (e) => toastError(t, e) })
  const saveCors = useMutation({ mutationFn: () => storageApi.updateBucket(ctx, bucket.id, { cors: corsRules! }), onSuccess: () => { refresh(); toast(t.storage.saved) }, onError: (e) => toastError(t, e) })
  const domain = useMutation({ mutationFn: () => storageApi.addDomain(ctx, bucket.id, hostname.trim()), onSuccess: () => { setHostname(''); refresh(); toast(t.storage.saved) } })
  const remove = useMutation({ mutationFn: () => storageApi.removeDomain(ctx, removeID), onSuccess: () => { setRemoveID(''); refresh() }, onError: (e) => toastError(t, e) })
  return <div className="flex min-w-0 flex-col gap-8" data-testid="storage-settings">
    <Card><CardHeader className={SEC_HEAD} title={t.storage.access} /><CardBody className={SEC_BODY}>
      <fieldset aria-label={t.storage.access} disabled={!canWrite || access.isPending} className="grid gap-2 sm:grid-cols-2">
        {([[false, t.storage.private, t.storage.privateHint, LockKeyhole], [true, t.storage.public, t.storage.publicHint, Globe]] as const).map(([value, label, hint, Icon]) =>
          <label key={label} className="flex cursor-pointer items-start gap-3 rounded-lg border border-border-light p-3 transition-colors duration-100 hover:border-border hover:bg-fill-weak has-[:checked]:border-primary has-[:checked]:bg-fill-weak has-[:disabled]:cursor-default has-[:focus-visible]:shadow-[0_0_0_2px_var(--bg),0_0_0_4px_var(--focus)]">
            <Radio name={`access-${bucket.id}`} checked={bucket.public === value} aria-labelledby={`access-${bucket.id}-${value}-label`} aria-describedby={`access-${bucket.id}-${value}`}
              onChange={() => value ? setPublishing(true) : access.mutate(false)} className="mt-0.5 focus-visible:shadow-none" />
            <span className="flex min-w-0 flex-col gap-0.5">
              <span id={`access-${bucket.id}-${value}-label`} className="flex items-center gap-1.5 text-base font-medium text-title"><Icon aria-hidden className="size-3.5 text-description" />{label}</span>
              <span id={`access-${bucket.id}-${value}`} className="font-desc text-sm text-description">{hint}</span>
            </span>
          </label>)}
      </fieldset>
    </CardBody></Card>
    <Card><CardHeader className={SEC_HEAD} title={t.storage.cors} description={t.storage.corsHint} /><CardBody className={`${SEC_BODY} flex min-w-0 flex-col gap-3`}>
      <CodeEditor value={cors} onChange={setCors} language="json" aria-label={t.storage.cors} readOnly={!canWrite} />
      {!corsRules && <p role="alert" className="font-desc text-sm text-danger-fg">{t.storage.corsInvalid}</p>}
      {canWrite && <div className="flex flex-wrap gap-2"><Button variant="primary" disabled={!corsRules} loading={saveCors.isPending} onClick={() => saveCors.mutate()}>{t.common.save}</Button><Button onClick={() => setCors(JSON.stringify([{ AllowedOrigins: [window.location.origin], AllowedMethods: ['GET', 'HEAD', 'PUT'], AllowedHeaders: ['Content-Type', 'x-amz-*'], ExposeHeaders: ['ETag'], MaxAgeSeconds: 3600 }], null, 2))}>{t.storage.corsPreset}</Button></div>}
      <p className="font-desc text-xs text-description">{t.storage.corsPresetHint}</p>
    </CardBody></Card>
    <Card><CardHeader className={SEC_HEAD} title={t.storage.domains} description={t.storage.domainsHint} /><CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
      {domains.isError ? <ErrorState error={domains.error} onRetry={() => domains.refetch()} /> : domains.isPending ? <Skeleton className="h-12" /> : domains.data.items.length ? <ul className="divide-y divide-border-light border-y border-border-light">{domains.data.items.map((d) => <li key={d.id} className="flex flex-wrap items-center gap-2 py-2.5"><span className="min-w-0 flex-1 break-all font-mono text-sm text-title">{d.hostname}</span>{d.storage_endpoint && <Badge tone="outline">{t.storage.defaultDomain}</Badge>}<Badge tone={d.cert_status === 'issued' ? 'ok' : d.cert_status === 'failed' ? 'danger' : 'warn'}>{t.certStatus[d.cert_status]}</Badge><CopyButton value={`https://${d.hostname}`} />{bucket.public && !d.storage_endpoint && <Button size="icon-sm" variant="ghost" asChild><a href={`https://${d.hostname}`} target="_blank" rel="noopener noreferrer" aria-label={`${t.storage.download} ${d.hostname}`}><ExternalLink /></a></Button>}{canWrite && !d.generated && !d.storage_endpoint && <Button size="icon-sm" variant="danger-ghost" aria-label={`${t.common.delete} ${d.hostname}`} title={t.common.delete} onClick={() => setRemoveID(d.id)}><Trash2 /></Button>}{d.cert_error && <p className="w-full break-words font-desc text-xs text-danger-fg">{d.cert_error}</p>}</li>)}</ul> : <p className="font-desc text-sm text-description">{t.storage.noDomains}</p>}
      {canWrite && <form className="flex flex-col gap-3" onSubmit={(e) => { e.preventDefault(); if (hostname.trim()) domain.mutate() }}><Field label={t.storage.domain} htmlFor="storage-hostname"><Input id="storage-hostname" value={hostname} onChange={(e) => setHostname(e.target.value)} placeholder="files.example.com" autoComplete="off" spellCheck={false} required /></Field>{domain.error && <Callout tone="danger">{errorText(t, domain.error)}</Callout>}<Button variant="primary" type="submit" className="self-start" loading={domain.isPending} disabled={!hostname.trim()}>{t.storage.addDomain}</Button></form>}
    </CardBody></Card>
    <ConfirmDialog open={publishing} onOpenChange={setPublishing} title={t.storage.publicTitle} body={t.storage.publicHint} confirmLabel={t.storage.publicConfirm} loading={access.isPending} onConfirm={() => access.mutate(true)} />
    <ConfirmDialog open={!!removeID} onOpenChange={(v) => !v && setRemoveID('')} title={t.storage.domainRemove} body={t.storage.domainRemoveHint} confirmLabel={t.common.delete} loading={remove.isPending} onConfirm={() => remove.mutate()} />
  </div>
}

export function StorageReplicas(props: StorageBucketProps) {
  const { ctx, bucket, view, canWrite } = props
  const t = useT()
  const lang = useLang()
  const refresh = useStorageRefresh(ctx)
  const [creating, setCreating] = React.useState(false)
  const [removing, setRemoving] = React.useState('')
  const replicas = view.replicas.filter((r) => r.source_bucket === bucket.id)
  const sync = useMutation({ mutationFn: (id: string) => storageApi.sync(ctx, id), onSuccess: () => { refresh(); toast(t.storage.syncQueued) }, onError: (e) => toastError(t, e) })
  const remove = useMutation({ mutationFn: () => storageApi.removeReplica(ctx, removing), onSuccess: () => { setRemoving(''); refresh() }, onError: (e) => toastError(t, e) })
  return <div className="flex min-w-0 flex-col gap-4" data-testid="storage-replicas">
    <Callout>{t.storage.replicaHint}</Callout>
    {canWrite && <Button variant="primary" className="self-start" onClick={() => setCreating(true)}><Plus />{t.storage.addReplica}</Button>}
    {!replicas.length && <p className="py-6 text-center font-desc text-description">{t.storage.noReplicas}</p>}
    {replicas.map((r) => <Card key={r.id}><CardHeader className={SEC_HEAD} title={<span className="break-all">{r.mode === 'node' ? `${t.storage.nodeReplica} · ${r.node_id ?? ''}` : r.endpoint}</span>} actions={<Badge tone={r.status === 'failed' ? 'danger' : r.status === 'running' || r.status === 'syncing' ? 'progress' : 'outline'}>{t.storage.statuses[r.status as keyof typeof t.storage.statuses] ?? r.status}</Badge>} /><CardBody className={`${SEC_BODY} flex flex-col gap-3`}>
      <dl className="grid gap-3 rounded-lg bg-fill-weak p-3.5 font-desc text-sm sm:grid-cols-2"><div><dt className="text-description">{t.storage.targetBucket}</dt><dd className="break-all font-mono text-title">{r.bucket || bucket.name}</dd></div><div><dt className="text-description">{t.storage.lastSync}</dt><dd className="text-title">{r.last_success_at ? fmtDateTime(lang, r.last_success_at) : t.storage.never}</dd></div><div><dt className="text-description">{t.storage.interval}</dt><dd className="text-title">{r.interval_seconds}</dd></div><div><dt className="text-description">{t.storage.targetPrefix}</dt><dd className="break-all font-mono text-title">{r.prefix || '—'}</dd></div><div className="text-description sm:col-span-2">{t.storage.copied(r.objects_copied || 0, fmtBytes(r.bytes_copied || 0))}</div></dl>
      {r.error && <Callout tone="danger">{r.error}</Callout>}
      {canWrite && <div className="flex flex-wrap gap-2"><Button size="sm" loading={sync.isPending && sync.variables === r.id} disabled={r.status === 'running' || r.status === 'syncing'} onClick={() => sync.mutate(r.id)}><RefreshCw />{t.storage.sync}</Button><Button size="sm" variant="danger-ghost" onClick={() => setRemoving(r.id)}><Trash2 />{t.common.delete}</Button></div>}
    </CardBody></Card>)}
    {creating && <ReplicaForm {...props} onClose={() => setCreating(false)} />}
    <ConfirmDialog open={!!removing} onOpenChange={(v) => !v && setRemoving('')} title={t.storage.removeReplica} body={t.storage.removeReplicaHint} confirmLabel={t.common.delete} loading={remove.isPending} onConfirm={() => remove.mutate()} />
  </div>
}

function ReplicaForm({ ctx, bucket, view, onClose }: StorageBucketProps & { onClose: () => void }) {
  const t = useT()
  const restoreFocus = useStorageReturnFocus()
  const refresh = useStorageRefresh(ctx)
  const [mode, setMode] = React.useState<'node' | 's3'>('node')
  const [node, setNode] = React.useState('')
  const [endpoint, setEndpoint] = React.useState('')
  const [region, setRegion] = React.useState('us-east-1')
  const [targetBucket, setTargetBucket] = React.useState('')
  const [prefix, setPrefix] = React.useState('')
  const [access, setAccess] = React.useState('')
  const [secret, setSecret] = React.useState('')
  const [interval, setInterval] = React.useState('300')
  const [invalid, setInvalid] = React.useState('')
  const available = (view.replica_nodes ?? []).filter((n) => n.id !== view.node_id && !view.replicas.some((r) => r.source_bucket === bucket.id && r.node_id === n.id))
  const m = useMutation({ gcTime: 0, mutationFn: (body: StorageReplicaInput) => storageApi.addReplica(ctx, body), onSuccess: () => { setAccess(''); setSecret(''); refresh(); onClose() } })
  React.useEffect(() => () => m.reset(), [])
  function submit(e: React.FormEvent) {
    e.preventDefault()
    setInvalid('')
    const secs = Number(interval)
    if (!Number.isSafeInteger(secs) || secs < 30 || secs > 86400) { setInvalid(t.storage.invalidInterval); return }
    if (mode === 's3') {
      try { const url = new URL(httpUrl(endpoint)); if (url.protocol !== 'https:' || url.pathname !== '/' || url.search || url.hash) throw new Error() } catch { setInvalid(t.storage.invalidEndpoint); return }
    }
    const body: StorageReplicaInput = mode === 'node' ? { source_bucket: bucket.id, mode, node_id: node, prefix, interval_seconds: secs } : { source_bucket: bucket.id, mode, endpoint, region, bucket: targetBucket, prefix, access_key: access, secret_key: secret, interval_seconds: secs }
    m.mutate(body)
  }
  return <Dialog open onOpenChange={(v) => !v && !m.isPending && onClose()}><DialogContent onCloseAutoFocus={restoreFocus} title={t.storage.addReplica} className="sm:max-w-xl" footer={<><Button onClick={onClose} disabled={m.isPending}>{t.common.cancel}</Button><Button type="submit" form="storage-replica" variant="primary" loading={m.isPending}>{t.common.create}</Button></>}>
    <form id="storage-replica" className="flex flex-col gap-4" onSubmit={submit}>
      <Field label={t.storage.target} htmlFor="replica-mode"><NativeSelect id="replica-mode" value={mode} onChange={(e) => setMode(e.target.value as typeof mode)}><option value="node">{t.storage.nodeReplica}</option><option value="s3">{t.storage.externalReplica}</option></NativeSelect></Field>
      {mode === 'node' ? <Field label={t.storage.node} htmlFor="replica-node"><NativeSelect id="replica-node" required value={node} onChange={(e) => setNode(e.target.value)}><option value="">{t.storage.choose}</option>{available.map((n) => <option key={n.id} value={n.id}>{n.name}</option>)}</NativeSelect></Field> : <>
        <Field label={t.storage.endpoint} htmlFor="replica-endpoint"><Input id="replica-endpoint" type="url" required value={endpoint} onChange={(e) => setEndpoint(e.target.value)} placeholder="https://s3.example.com" /></Field>
        <div className="grid gap-3 sm:grid-cols-2"><Field label={t.storage.region} htmlFor="replica-region"><Input id="replica-region" required value={region} onChange={(e) => setRegion(e.target.value)} /></Field><Field label={t.storage.targetBucket} htmlFor="replica-bucket"><Input id="replica-bucket" required value={targetBucket} onChange={(e) => setTargetBucket(e.target.value)} /></Field></div>
        <div className="grid gap-3 sm:grid-cols-2"><Field label={t.storage.accessKey} htmlFor="replica-access"><Input id="replica-access" required autoComplete="off" value={access} onChange={(e) => setAccess(e.target.value)} /></Field><Field label={t.storage.secretKey} htmlFor="replica-secret"><Input id="replica-secret" required type={'pass' + 'word'} autoComplete="off" value={secret} onChange={(e) => setSecret(e.target.value)} /></Field></div>
        <p className="font-desc text-xs text-description">{t.storage.syncCredentials}</p>
      </>}
      <Field label={t.storage.targetPrefix} htmlFor="replica-prefix"><Input id="replica-prefix" value={prefix} onChange={(e) => setPrefix(e.target.value)} placeholder="uploads/" /></Field>
      <Field label={t.storage.interval} htmlFor="replica-interval" hint={t.storage.intervalHint}><Input id="replica-interval" type="number" min={30} max={86400} step={1} required value={interval} onChange={(e) => setInterval(e.target.value)} /></Field>
      {(invalid || m.error) && <Callout tone="danger">{invalid || errorText(t, m.error)}</Callout>}
    </form>
  </DialogContent></Dialog>
}
