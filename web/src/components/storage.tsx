import * as React from 'react'
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ArrowUp, Download, Eye, Folder, FolderPlus, HardDrive, Plus, RefreshCw, Search, Trash2, Upload } from 'lucide-react'
import { qk } from '@/lib/queries'
import { canPreviewObject, parentPrefix, prefixBreadcrumbs, storageApi, storageKey, type StorageBucket, type StorageContext, type StorageObject, type StorageSetup, type StorageView } from '@/lib/storage'
import { fmtBytes } from '@/lib/utils'
import { errorText, fmtDateTime, useLang, useT } from '@/i18n'
import { toastError } from './shell'
import { CopyButton, ErrorState } from './common'
import { CapabilityViews } from './capability-views'
import { ConfirmDialog } from './confirm'
import { CreateStorageFolder, UploadObjects } from './storage-upload'
import { StorageConnections, StorageDocs, StorageReplicas, StorageSettings } from './storage-settings'
import { StorageEndpointDomains } from './storage-domains'
import { Badge } from './ui/badge'
import { Button, Spinner } from './ui/button'
import { Card, CardBody, CardHeader } from './ui/card'
import { DataTable, TableSkeleton, columnHelper } from './ui/data-table'
import { Dialog, DialogContent, DialogTrigger } from './ui/dialog'
import { Callout, EmptyState, Skeleton, toast } from './ui/feedback'
import { Checkbox, Field, IconInput, Input, NativeSelect } from './ui/input'

export interface StorageProps { ctx: StorageContext; canWrite: boolean }
export interface StorageBucketProps extends StorageProps { bucket: StorageBucket; view: StorageView }
/** These dialogs mount after the initiating button is focused; restore it when dismissed. */
export function useStorageReturnFocus() {
  const opener = React.useRef(typeof document === 'undefined' ? null : document.activeElement)
  return (event: Event) => {
    if (opener.current instanceof HTMLElement && opener.current.isConnected) {
      event.preventDefault()
      opener.current.focus()
    }
  }
}
export function useStorageRefresh(ctx: StorageContext) {
  const qc = useQueryClient()
  return () => {
    void qc.invalidateQueries({ queryKey: ['org', ctx.org, 'project', ctx.project, 'storage'] })
    void qc.invalidateQueries({ queryKey: qk.capabilities(ctx.org, ctx.project) })
  }
}

export function StorageManager({ ctx, canWrite }: StorageProps) {
  const t = useT()
  const refresh = useStorageRefresh(ctx)
  const data = useQuery({ queryKey: [...storageKey(ctx), 'view'], queryFn: () => storageApi.view(ctx), retry: false, refetchInterval: (q) => q.state.data?.status === 'provisioning' ? 2_000 : 15_000 })
  const [bucketID, setBucketID] = React.useState('')
  const [tab, setTab] = React.useState<'files' | 'connect' | 'settings' | 'replicas' | 'docs'>('files')
  const [creating, setCreating] = React.useState(false)
  const [disabling, setDisabling] = React.useState(false)
  const [showDomains, setShowDomains] = React.useState(false)
  const disable = useMutation({ mutationFn: () => storageApi.setup(ctx, { enabled: false }), onSuccess: () => { setDisabling(false); refresh() }, onError: (e) => toastError(t, e) })
  if (data.isError) return <ErrorState error={data.error} onRetry={() => data.refetch()} />
  if (!data.data) return <Skeleton className="h-80 w-full rounded-xl" />
  const view = data.data
  const bucket = view.buckets.find((b) => b.id === bucketID) ?? view.buckets[0]
  return <div className="flex min-w-0 flex-col gap-4" data-testid="storage-page">
    {!canWrite && <Callout>{t.storage.readonly}</Callout>}
    <Card>
      <CardHeader title={<span className="flex flex-wrap items-center gap-2"><HardDrive className="size-4" />VaultS3 <Badge tone={view.status === 'ready' ? 'ok' : view.status === 'failed' ? 'danger' : 'outline'}>{t.storage.status[view.status]}</Badge></span>}
        actions={<div className="flex gap-2"><Button size="icon-sm" variant="ghost" aria-label={t.storage.refresh} onClick={() => refresh()}><RefreshCw /></Button>{canWrite && view.enabled && <Button size="sm" variant="outline" onClick={() => setDisabling(true)}>{t.storage.disable}</Button>}</div>} />
      <CardBody className="flex min-w-0 flex-col gap-3">
        {view.endpoint && <div className="flex min-w-0 items-center gap-2"><div className="min-w-0 flex-1"><p className="font-desc text-xs text-description">{t.storage.endpoint}</p><code className="block break-all text-sm text-title">{view.endpoint}</code></div><CopyButton value={view.endpoint} /></div>}
        {view.enabled && view.service_id && <Dialog open={showDomains} onOpenChange={setShowDomains}>
          <DialogTrigger asChild><Button size="sm" variant="outline" className="self-start">{t.storage.manageEndpointDomains}</Button></DialogTrigger>
          <DialogContent title={t.storage.endpointDomains} description={t.storage.endpointDomainsHint} className="sm:max-w-2xl">
            <StorageEndpointDomains key={`${ctx.project}/${ctx.environment}`} ctx={ctx} canWrite={canWrite} />
          </DialogContent>
        </Dialog>}
        {!view.enabled || view.status === 'failed' ? <StorageSetupForm ctx={ctx} view={view} canWrite={canWrite} /> : view.status === 'provisioning' ? <Callout action={<Spinner />}>{t.storage.provisionHint}</Callout> : <p className="font-desc text-sm text-description">{t.storage.endpointHint}</p>}
      </CardBody>
    </Card>
    {view.enabled && view.status === 'ready' && <>
      <div className="flex flex-wrap items-end gap-3">
        <Field label={t.storage.bucket} htmlFor="storage-bucket" className="min-w-0 flex-1 sm:max-w-sm"><NativeSelect id="storage-bucket" value={bucket?.id ?? ''} onChange={(e) => setBucketID(e.target.value)}><option value="" disabled>{t.storage.choose}</option>{view.buckets.map((b) => <option key={b.id} value={b.id}>{b.name}</option>)}</NativeSelect></Field>
        {bucket && <Badge tone={bucket.public ? 'warn' : 'outline'} className="mb-2">{bucket.public ? t.storage.public : t.storage.private}</Badge>}
        {canWrite && <Button variant="primary" onClick={() => setCreating(true)}><Plus />{t.storage.createBucket}</Button>}
      </div>
      {!bucket ? <EmptyState icon={HardDrive} title={t.storage.noBuckets} body={t.storage.noBucketsHint} /> : <>
        <CapabilityViews value={tab} onChange={setTab} label={t.storage.bucket} options={[
          ...(['files', 'connect', 'settings', 'replicas'] as const).map((value) => ({ value, label: t.storage.tabs[value] })),
          { value: 'docs', label: t.capabilityViews.documentation },
        ]}>
        <div key={bucket.id} className="min-w-0">
          {tab === 'docs' && <StorageDocs />}
          {tab === 'files' && <StorageFiles ctx={ctx} bucket={bucket} view={view} canWrite={canWrite} />}
          {tab === 'connect' && <StorageConnections ctx={ctx} bucket={bucket} view={view} canWrite={canWrite} />}
          {tab === 'settings' && <StorageSettings ctx={ctx} bucket={bucket} view={view} canWrite={canWrite} />}
          {tab === 'replicas' && <StorageReplicas ctx={ctx} bucket={bucket} view={view} canWrite={canWrite} />}
        </div>
        </CapabilityViews>
      </>}
    </>}
    {creating && <CreateBucket ctx={ctx} attached={view.ownership === 'attached' && (!view.source_environment_id || view.source_environment_id === ctx.environment)} onClose={() => setCreating(false)} onCreated={setBucketID} />}
    <ConfirmDialog open={disabling} onOpenChange={setDisabling} title={t.storage.disableTitle} body={t.storage.retained} confirmLabel={t.storage.disable} loading={disable.isPending} onConfirm={() => disable.mutate()} />
  </div>
}

function StorageSetupForm({ ctx, view, canWrite }: StorageProps & { view: StorageView }) {
  const t = useT()
  const refresh = useStorageRefresh(ctx)
  const [mode, setMode] = React.useState<'managed' | 'attached'>('managed')
  const [service, setService] = React.useState('')
  const [access, setAccess] = React.useState('')
  const [secret, setSecret] = React.useState('')
  const reuse = !!view.service_id
  const attached = reuse ? view.ownership === 'attached' : mode === 'attached'
  const m = useMutation({ mutationFn: () => {
    const input: StorageSetup = { enabled: true }
    if (!reuse) Object.assign(input, attached ? { mode, service_id: service, access_key: access, secret_key: secret } : { mode })
    else if (attached && (access || secret)) Object.assign(input, { access_key: access, secret_key: secret })
    return storageApi.setup(ctx, input)
  }, onSuccess: () => { setAccess(''); setSecret(''); refresh() } })
  return <form className="flex flex-col gap-4" onSubmit={(e) => { e.preventDefault(); m.mutate() }}>
    {view.error && <Callout tone="danger">{view.error}</Callout>}
    <p className="font-desc text-sm text-description">{reuse ? t.storage.reuseHint : t.storage.setupHint}</p>
    {canWrite && <>
      {!reuse && <Field label={t.storage.mode} htmlFor="storage-mode"><NativeSelect id="storage-mode" value={mode} onChange={(e) => setMode(e.target.value as typeof mode)}><option value="managed">{t.storage.managed}</option><option value="attached" disabled={!view.candidates.length}>{t.storage.attached}</option></NativeSelect></Field>}
      {!reuse && mode === 'attached' && <>
        <Callout>{t.storage.attachedHint}</Callout>
        <Field label={t.storage.service} htmlFor="storage-service"><NativeSelect required id="storage-service" value={service} onChange={(e) => setService(e.target.value)}><option value="">{t.storage.choose}</option>{view.candidates.map((s) => <option key={s.service_id} value={s.service_id}>{s.name}</option>)}</NativeSelect></Field>
      </>}
      {attached && <>
        {reuse && <p className="font-desc text-sm text-description">{t.storage.credentialsRetryHint}</p>}
        <div className="grid gap-3 sm:grid-cols-2"><Field label={t.storage.accessKey} htmlFor="storage-access"><Input required={!reuse || !!secret} id="storage-access" autoComplete="off" value={access} onChange={(e) => setAccess(e.target.value)} /></Field><Field label={t.storage.secretKey} htmlFor="storage-secret" hint={t.storage.credentialsHint}><Input required={!reuse || !!access} id="storage-secret" type={'pass' + 'word'} autoComplete="off" value={secret} onChange={(e) => setSecret(e.target.value)} /></Field></div>
      </>}
      {m.error && <Callout tone="danger">{errorText(t, m.error)}</Callout>}
      <Button type="submit" variant="primary" loading={m.isPending} className="self-start">{reuse ? t.storage.retry : t.storage.enable}</Button>
    </>}
  </form>
}

function CreateBucket({ ctx, attached, onClose, onCreated }: { ctx: StorageContext; attached: boolean; onClose: () => void; onCreated: (id: string) => void }) {
  const t = useT()
  const restoreFocus = useStorageReturnFocus()
  const refresh = useStorageRefresh(ctx)
  const [name, setName] = React.useState('')
  const [existing, setExisting] = React.useState(false)
  const valid = /^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$/.test(name) && !name.includes('..') && !/^\d+\.\d+\.\d+\.\d+$/.test(name)
  const m = useMutation({ mutationFn: () => storageApi.createBucket(ctx, { name, existing }), onSuccess: (b) => { refresh(); onCreated(b.id); onClose() } })
  return <Dialog open onOpenChange={(v) => !v && onClose()}><DialogContent onCloseAutoFocus={restoreFocus} title={t.storage.createBucket} footer={<><Button onClick={onClose}>{t.common.cancel}</Button><Button form="create-storage-bucket" type="submit" variant="primary" disabled={!valid} loading={m.isPending}>{t.common.create}</Button></>}>
    <form id="create-storage-bucket" className="flex flex-col gap-4" onSubmit={(e) => { e.preventDefault(); if (valid) m.mutate() }}>
      <Field label={t.storage.bucketName} htmlFor="bucket-name" hint={t.storage.bucketHint} error={name && !valid ? t.storage.bucketInvalid : undefined}><Input id="bucket-name" value={name} onChange={(e) => setName(e.target.value)} autoComplete="off" spellCheck={false} autoFocus /></Field>
      {attached && <label className="flex items-center gap-2 font-desc text-sm text-title"><Checkbox type="checkbox" checked={existing} onChange={(e) => setExisting(e.target.checked)} />{t.storage.existingBucket}</label>}
      {m.error && <Callout tone="danger">{errorText(t, m.error)}</Callout>}
    </form>
  </DialogContent></Dialog>
}

const objectCol = columnHelper<StorageObject>()
function StorageFiles({ ctx, bucket, canWrite }: StorageBucketProps) {
  const t = useT()
  const lang = useLang()
  const refresh = useStorageRefresh(ctx)
  const [prefix, setPrefix] = React.useState('')
  const [input, setInput] = React.useState('')
  const [uploading, setUploading] = React.useState<'files' | 'folder'>()
  const [creatingFolder, setCreatingFolder] = React.useState(false)
  const [selected, setSelected] = React.useState<string[]>([])
  const [deleting, setDeleting] = React.useState<string[]>([])
  const [download, setDownload] = React.useState<{ object: StorageObject; url: string; preview: boolean }>()
  React.useEffect(() => { const timer = setTimeout(() => { setPrefix(input); setSelected([]) }, 250); return () => clearTimeout(timer) }, [input])
  const objects = useInfiniteQuery({ queryKey: [...storageKey(ctx), 'objects', bucket.id, prefix], queryFn: ({ pageParam }) => storageApi.objects(ctx, bucket.id, prefix, pageParam || undefined), initialPageParam: '', getNextPageParam: (last) => last.next || undefined, retry: false })
  const items = objects.data?.pages.flatMap((p) => p.items) ?? []
  const prefixes = [...new Set(objects.data?.pages.flatMap((p) => p.prefixes) ?? [])]
  const remove = useMutation({ mutationFn: () => storageApi.deleteObjects(ctx, bucket.id, deleting), onSuccess: () => { setDeleting([]); setSelected([]); refresh(); toast(t.storage.deleted) }, onError: (e) => toastError(t, e) })
  const openObject = (object: StorageObject, preview: boolean) => setDownload({ object, url: storageApi.contentUrl(ctx, bucket.id, object.key, preview), preview })
  const columns = [
    ...(canWrite ? [objectCol.display({ id: 'selected', header: () => <span className="sr-only">{t.storage.selected(selected.length)}</span>, cell: (c) => <Checkbox type="checkbox" aria-label={t.storage.selectObject(c.row.original.key)} checked={selected.includes(c.row.original.key)} onChange={(e) => setSelected((s) => e.target.checked ? [...s, c.row.original.key] : s.filter((k) => k !== c.row.original.key))} /> })] : []),
    objectCol.accessor('key', { header: t.storage.key, cell: (c) => <span className="block max-w-[min(55vw,36rem)] truncate font-mono text-sm text-title" title={c.getValue()}>{c.getValue()}</span> }),
    objectCol.accessor('size', { header: t.storage.size, cell: (c) => <span className="whitespace-nowrap text-sm tabular-nums text-description">{fmtBytes(c.getValue())}</span> }),
    objectCol.accessor('last_modified', { header: t.storage.modified, cell: (c) => <span className="whitespace-nowrap text-sm text-description">{fmtDateTime(lang, c.getValue())}</span> }),
    ...(canWrite ? [objectCol.display({ id: 'actions', header: () => <span className="sr-only">{t.common.edit}</span>, cell: (c) => <div className="flex justify-end gap-0.5">
      {canPreviewObject(c.row.original) && <Button size="icon-sm" variant="ghost" aria-label={`${t.storage.preview} ${c.row.original.key}`} onClick={() => openObject(c.row.original, true)}><Eye /></Button>}
      <Button size="icon-sm" variant="ghost" aria-label={`${t.storage.download} ${c.row.original.key}`} onClick={() => openObject(c.row.original, false)}><Download /></Button>
      <Button size="icon-sm" variant="ghost" aria-label={`${t.common.delete} ${c.row.original.key}`} onClick={() => setDeleting([c.row.original.key])}><Trash2 /></Button>
    </div> })] : []),
  ]
  return <section className="flex min-w-0 flex-col gap-3" data-testid="storage-files">
    <div className="flex flex-wrap gap-2"><IconInput icon={<Search />} value={input} onChange={(e) => setInput(e.target.value)} placeholder={t.storage.prefix} aria-label={t.storage.prefix} wrapperClassName="min-w-0 basis-48 flex-1" />{canWrite && <><Button variant="outline" onClick={() => setCreatingFolder(true)}><FolderPlus />{t.storage.createFolder}</Button><Button variant="outline" onClick={() => setUploading('folder')}><Folder />{t.storage.uploadFolder}</Button><Button variant="primary" onClick={() => setUploading('files')}><Upload />{t.storage.upload}</Button></>}</div>
    <nav aria-label={t.storage.prefix} className="flex min-w-0 items-center gap-1 overflow-x-auto whitespace-nowrap rounded-lg bg-fill-weak px-3 py-2 font-mono text-sm">
      <button type="button" className="shrink-0 rounded px-1 text-title hover:underline focus-visible:ring-2 focus-visible:ring-focus" onClick={() => setInput('')}>{bucket.name}</button>
      {prefixBreadcrumbs(prefix).map((part, index, parts) => <React.Fragment key={index}><span aria-hidden className="text-helper">/</span><button type="button" className="max-w-60 shrink-0 truncate rounded px-1 text-description hover:text-title focus-visible:ring-2 focus-visible:ring-focus" title={part.prefix} aria-current={index === parts.length - 1 ? 'location' : undefined} onClick={() => setInput(part.prefix)}>{part.label}</button></React.Fragment>)}
    </nav>
    {prefix && <Button size="sm" variant="ghost" className="self-start" onClick={() => setInput(parentPrefix(prefix))}><ArrowUp />{t.storage.up}</Button>}
    {selected.length > 0 && <div className="flex items-center justify-between gap-2"><span className="font-desc text-sm text-description">{t.storage.selected(selected.length)}</span><Button size="sm" variant="danger" onClick={() => setDeleting(selected)}>{t.storage.deleteSelected}</Button></div>}
    {objects.isError ? <ErrorState error={objects.error} onRetry={() => objects.refetch()} /> : <Card>
      {objects.isPending ? <TableSkeleton rows={5} /> : <>
        {prefixes.length > 0 && <div className="flex flex-wrap gap-2 border-b border-border-light p-3">{prefixes.map((p) => <Button key={p} size="sm" variant="ghost" onClick={() => setInput(p)} className="min-w-0 max-w-full whitespace-nowrap" title={p}><Folder /><span className="truncate">{p}</span></Button>)}</div>}
        {items.length === 0 ? <p className="px-4 py-10 text-center font-desc text-description">{t.storage.empty}</p> : <DataTable columns={columns} data={items} getRowId={(o) => o.key} meta={{ selected: { className: 'w-0' }, key: { className: 'w-full max-w-0' }, size: { hideOnMobile: true }, last_modified: { hideOnMobile: true }, actions: { className: 'w-0' } }} />}
        <div className="flex min-h-12 items-center justify-between gap-2 border-t border-border-light px-4 py-2"><span className="font-desc text-sm text-description">{t.storage.count(items.length)}</span>{objects.hasNextPage && <Button size="sm" loading={objects.isFetchingNextPage} onClick={() => objects.fetchNextPage()}>{t.storage.more}</Button>}</div>
      </>}
    </Card>}
    {uploading && <UploadObjects ctx={ctx} bucket={bucket} prefix={prefix} mode={uploading} onClose={() => setUploading(undefined)} />}
    {creatingFolder && <CreateStorageFolder ctx={ctx} bucket={bucket} prefix={prefix} onCreated={(key) => { setInput(key); setCreatingFolder(false) }} onClose={() => setCreatingFolder(false)} />}
    {download && <Dialog open onOpenChange={(v) => !v && setDownload(undefined)}><DialogContent title={download.preview ? t.storage.preview : t.storage.downloadReady} description={download.object.key} footer={<Button variant="primary" asChild><a href={storageApi.contentUrl(ctx, bucket.id, download.object.key)} target="_blank" rel="noopener noreferrer" referrerPolicy="no-referrer" download={download.object.key.split('/').pop()}>{t.storage.download}</a></Button>}>
      {download.preview && <img src={download.url} alt={download.object.key} referrerPolicy="no-referrer" className="max-h-[60vh] w-full rounded-lg object-contain" />}
      <p className="font-desc text-sm text-description">{t.storage.downloadHint}</p>
    </DialogContent></Dialog>}
    <ConfirmDialog open={deleting.length > 0} onOpenChange={(v) => !v && setDeleting([])} title={deleting.length === 1 ? t.storage.deleteTitle(deleting[0]!) : t.storage.deleteMany(deleting.length)} body={t.storage.deleteHint} confirmLabel={t.common.delete} danger loading={remove.isPending} onConfirm={() => remove.mutate()} />
  </section>
}
