import * as React from 'react'
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ArrowUp, Download, Ellipsis, Eye, File, Folder, FolderPlus, Globe, HardDrive, LockKeyhole, Plus, Power, RefreshCw, Search, Trash2, Upload } from 'lucide-react'
import { qk } from '@/lib/queries'
import { canPreviewObject, parentPrefix, prefixBreadcrumbs, storageApi, storageKey, type StorageBucket, type StorageContext, type StorageObject, type StorageSetup, type StorageView } from '@/lib/storage'
import { storagePollMs } from '@/lib/storage-cluster'
import { fmtBytes } from '@/lib/utils'
import { errorText, fmtDateTime, useLang, useT } from '@/i18n'
import { toastError } from './toast-error'
import { CopyButton, Dot, ErrorState } from './common'
import { CapabilityViews } from './capability-views'
import { ConfirmDialog } from './confirm'
import { CreateStorageFolder, UploadObjects } from './storage-upload'
import { StorageConnections, StorageDocs, StorageReplicas, StorageSettings } from './storage-settings'
import { StorageCluster } from './storage-cluster'
import { StorageEdgeHosts } from './storage-edge'
import { StorageEndpointDomains } from './storage-domains'
import { Button, Spinner } from './ui/button'
import { Card } from './ui/card'
import { DataTable, TableSkeleton, columnHelper } from './ui/data-table'
import { Dialog, DialogContent, DialogTrigger } from './ui/dialog'
import { Callout, EmptyState, Skeleton, toast } from './ui/feedback'
import { Menu, MenuContent, MenuItem, MenuTrigger } from './ui/menu'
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

export function StorageManager({ ctx, canWrite, isOwner = false }: StorageProps & { isOwner?: boolean }) {
  const t = useT()
  const refresh = useStorageRefresh(ctx)
  const data = useQuery({ queryKey: [...storageKey(ctx), 'view'], queryFn: () => storageApi.view(ctx), retry: false, refetchInterval: (q) => storagePollMs(q.state.data) })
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
  const statusTone = view.status === 'ready' ? 'ok' : view.status === 'failed' ? 'danger' : view.status === 'provisioning' ? 'progress' : 'neutral'
  return <div className="flex min-w-0 flex-col gap-6" data-testid="storage-page">
    {!canWrite && <Callout>{t.storage.readonly}</Callout>}
    <section aria-labelledby="storage-instance" className="flex min-w-0 flex-col gap-3 rounded-xl border border-border-light bg-fill-weak p-4 max-sm:p-3">
      <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-2">
        <div className="flex min-w-0 flex-1 flex-wrap items-center gap-x-2 gap-y-1">
          <HardDrive aria-hidden className="size-4 shrink-0 text-description" />
          <h2 id="storage-instance" className="text-md font-medium text-title">VaultS3</h2>
          <span className="inline-flex items-center gap-1.5 whitespace-nowrap text-sm text-description"><Dot tone={statusTone} pulse={view.status === 'provisioning'} />{t.storage.status[view.status]}</span>
        </div>
        <div className="flex shrink-0 items-center gap-1">
          {view.enabled && view.service_id && <Dialog open={showDomains} onOpenChange={setShowDomains}>
            <DialogTrigger asChild><Button size="sm" variant="ghost">{t.storage.manageEndpointDomains}</Button></DialogTrigger>
            <DialogContent title={t.storage.endpointDomains} description={t.storage.endpointDomainsHint} className="sm:max-w-2xl">
              <StorageEndpointDomains key={`${ctx.project}/${ctx.environment}`} ctx={ctx} canWrite={canWrite} />
            </DialogContent>
          </Dialog>}
          <Button size="icon-sm" variant="ghost" aria-label={t.storage.refresh} title={t.storage.refresh} onClick={() => refresh()}><RefreshCw /></Button>
          {canWrite && view.enabled && !view.owner_service_id && <Menu>
            <MenuTrigger asChild><Button size="icon-sm" variant="ghost" aria-label={t.storage.moreActions} title={t.storage.moreActions}><Ellipsis /></Button></MenuTrigger>
            <MenuContent align="end">
              {!view.owner_service_id && <MenuItem className="text-danger-fg data-[highlighted]:bg-danger-bg [&_svg]:text-danger-fg" onSelect={() => setDisabling(true)}><Power />{t.storage.disable}</MenuItem>}
            </MenuContent>
          </Menu>}
        </div>
      </div>
      {view.endpoint && <div className="flex min-w-0 items-center gap-3 rounded-lg border border-border-light bg-surface py-1 pl-3 pr-1">
        <span className="shrink-0 text-sm text-description max-sm:sr-only">{t.storage.endpoint}</span>
        <code className="min-w-0 flex-1 truncate font-mono text-sm text-title" title={view.endpoint}>{view.endpoint}</code>
        <CopyButton value={view.endpoint} />
      </div>}
      {(!view.enabled || view.status === 'failed') && !view.cluster ? <StorageSetupForm ctx={ctx} view={view} canWrite={canWrite} /> : view.status === 'provisioning' ? <Callout action={<Spinner />}>{t.storage.provisionHint}</Callout> : <p className="font-desc text-sm text-description">{t.storage.endpointHint}</p>}
    </section>
    <StorageCluster ctx={ctx} view={view} canWrite={canWrite} isOwner={isOwner} />
    {view.enabled && !!view.edge_hosts?.length && <StorageEdgeHosts hosts={view.edge_hosts} />}
    {view.enabled && view.status === 'ready' && <section aria-labelledby="storage-bucket-label" className="flex min-w-0 flex-col gap-4">
      <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-2" data-testid="bucket-toolbar">
        <label id="storage-bucket-label" htmlFor="storage-bucket" className="shrink-0 text-md font-medium text-title">{t.storage.bucket}</label>
        <NativeSelect id="storage-bucket" inputSize="md" className="w-64 min-w-0 max-sm:flex-1" value={bucket?.id ?? ''} onChange={(e) => setBucketID(e.target.value)}><option value="" disabled>{t.storage.choose}</option>{view.buckets.map((b) => <option key={b.id} value={b.id}>{b.name}</option>)}</NativeSelect>
        {bucket && <span className="inline-flex items-center gap-1.5 whitespace-nowrap text-sm text-description">{bucket.public ? <Globe aria-hidden className="size-3.5" /> : <LockKeyhole aria-hidden className="size-3.5" />}{bucket.public ? t.storage.public : t.storage.private}</span>}
        {canWrite && <Button className="ml-auto" onClick={() => setCreating(true)}><Plus />{t.storage.createBucket}</Button>}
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
    </section>}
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

type StorageRow = { key: string; object?: StorageObject }
const objectCol = columnHelper<StorageRow>()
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
  const [signedLink, setSignedLink] = React.useState<{ key: string; url: string; expires: string }>()
  const copySignedLink = async (key: string) => {
    try {
      const signed = await storageApi.presign(ctx, bucket.id, { key, method: 'GET', expires_seconds: 900 })
      setSignedLink({ key, url: signed.url, expires: signed.expires_at })
      return signed.url
    } catch (error) {
      toastError(t, error)
      return undefined
    }
  }
  const navigate = (next: string) => { setInput(next); setPrefix(next); setSelected([]) }
  React.useEffect(() => {
    if (input === prefix) return
    const timer = setTimeout(() => { setPrefix(input); setSelected([]) }, 250)
    return () => clearTimeout(timer)
  }, [input, prefix])
  const objects = useInfiniteQuery({ queryKey: [...storageKey(ctx), 'objects', bucket.id, prefix], queryFn: ({ pageParam }) => storageApi.objects(ctx, bucket.id, prefix, pageParam || undefined), initialPageParam: '', getNextPageParam: (last) => last.next || undefined, retry: false })
  const items = objects.data?.pages.flatMap((p) => p.items) ?? []
  const prefixes = [...new Set(objects.data?.pages.flatMap((p) => p.prefixes) ?? [])]
  const remove = useMutation({ mutationFn: () => storageApi.deleteObjects(ctx, bucket.id, deleting), onSuccess: () => { setDeleting([]); setSelected([]); refresh(); toast(t.storage.deleted) }, onError: (e) => toastError(t, e) })
  const openObject = (object: StorageObject, preview: boolean) => setDownload({ object, url: storageApi.contentUrl(ctx, bucket.id, object.key, preview), preview })
  const rows: StorageRow[] = [...prefixes.map((key) => ({ key })), ...items.map((object) => ({ key: object.key, object }))]
  const columns = [
    ...(canWrite ? [objectCol.display({ id: 'selected', header: () => <span className="sr-only">{t.storage.selected(selected.length)}</span>, cell: (c) => c.row.original.object ? <Checkbox type="checkbox" aria-label={t.storage.selectObject(c.row.original.key)} checked={selected.includes(c.row.original.key)} onChange={(e) => setSelected((s) => e.target.checked ? [...s, c.row.original.key] : s.filter((k) => k !== c.row.original.key))} /> : <Checkbox type="checkbox" disabled aria-label={t.storage.folderNavigationOnly(c.row.original.key)} title={t.storage.folderNavigationOnly(c.row.original.key)} /> })] : []),
    objectCol.accessor('key', { header: t.storage.key, cell: (c) => {
      const row = c.row.original
      const name = row.key.slice(prefix.lastIndexOf('/') + 1)
      return row.object ? <span className="flex min-w-0 items-center gap-2 font-mono text-sm text-title" title={row.key}><File aria-hidden className="size-4 shrink-0 text-description" /><span className="truncate">{name}</span></span> : <button type="button" className="flex min-h-10 w-full min-w-0 items-center gap-2 rounded text-left font-mono text-sm text-title hover:bg-fill-weak focus-visible:ring-2 focus-visible:ring-focus" title={row.key} onClick={() => navigate(row.key)}><Folder aria-hidden className="size-4 shrink-0 text-description" /><span className="truncate">{name}</span></button>
    } }),
    objectCol.display({ id: 'size', header: t.storage.size, cell: (c) => <span className="whitespace-nowrap text-sm tabular-nums text-description">{c.row.original.object ? fmtBytes(c.row.original.object.size) : '—'}</span> }),
    objectCol.display({ id: 'last_modified', header: t.storage.modified, cell: (c) => <span className="whitespace-nowrap text-sm text-description">{c.row.original.object ? fmtDateTime(lang, c.row.original.object.last_modified) : '—'}</span> }),
    ...(canWrite ? [objectCol.display({ id: 'actions', header: () => <span className="sr-only">{t.common.edit}</span>, cell: (c) => {
      const object = c.row.original.object
      return object ? <div className="flex justify-end gap-0.5">
        {canPreviewObject(object) && <Button size="icon-sm" variant="ghost" aria-label={`${t.storage.preview} ${object.key}`} onClick={() => openObject(object, true)}><Eye /></Button>}
        <Button size="icon-sm" variant="ghost" aria-label={`${t.storage.download} ${object.key}`} onClick={() => openObject(object, false)}><Download /></Button>
        <CopyButton ariaLabel={`${t.storage.copyLink} ${object.key}`} value={() => copySignedLink(object.key)} />
        <Button size="icon-sm" variant="ghost" aria-label={`${t.common.delete} ${object.key}`} onClick={() => setDeleting([object.key])}><Trash2 /></Button>
      </div> : null
    } })] : []),
  ]
  return <section className="flex min-w-0 flex-col gap-3" data-testid="storage-files">
    <div className="flex min-w-0 flex-wrap items-center gap-2">
      <IconInput icon={<Search />} inputSize="md" value={input} onChange={(e) => setInput(e.target.value)} placeholder={t.storage.prefix} aria-label={t.storage.prefix} wrapperClassName="min-w-0 basis-56 flex-1 sm:max-w-sm" />
      {canWrite && <div className="ml-auto flex flex-wrap items-center gap-2 max-sm:w-full max-sm:[&>*]:flex-1">
        <Button variant="ghost" onClick={() => setCreatingFolder(true)}><FolderPlus />{t.storage.createFolder}</Button>
        <Button variant="outline" onClick={() => setUploading('folder')}><Folder />{t.storage.uploadFolder}</Button>
        <Button variant="primary" onClick={() => setUploading('files')}><Upload />{t.storage.upload}</Button>
      </div>}
    </div>
    {prefix && <nav aria-label={t.storage.prefix} className="flex min-w-0 items-center gap-1 overflow-x-auto whitespace-nowrap font-mono text-sm">
      <Button size="icon-sm" variant="ghost" className="mr-1" aria-label={t.storage.up} title={t.storage.up} onClick={() => navigate(parentPrefix(prefix))}><ArrowUp /></Button>
      <button type="button" className="shrink-0 rounded px-1 text-description hover:text-title focus-visible:ring-2 focus-visible:ring-focus" onClick={() => navigate('')}>{bucket.name}</button>
      {prefixBreadcrumbs(prefix).map((part, index, parts) => <React.Fragment key={index}><span aria-hidden className="text-helper">/</span><button type="button" className="max-w-60 shrink-0 truncate rounded px-1 text-description hover:text-title aria-[current=location]:text-title focus-visible:ring-2 focus-visible:ring-focus" title={part.prefix} aria-current={index === parts.length - 1 ? 'location' : undefined} onClick={() => navigate(part.prefix)}>{part.label}</button></React.Fragment>)}
    </nav>}
    {selected.length > 0 && <div className="flex items-center justify-between gap-2"><span className="font-desc text-sm text-description">{t.storage.selected(selected.length)}</span><Button size="sm" variant="danger" onClick={() => setDeleting(selected)}>{t.storage.deleteSelected}</Button></div>}
    {objects.isError ? <ErrorState error={objects.error} onRetry={() => objects.refetch()} /> : <Card>
      {objects.isPending ? <TableSkeleton rows={5} /> : <>
        {rows.length === 0 ? <p className="px-4 py-10 text-center font-desc text-description">{t.storage.empty}</p> : <DataTable columns={columns} data={rows} getRowId={(row) => `${row.object ? 'file' : 'folder'}:${row.key}`} meta={{ selected: { className: 'w-0' }, key: { className: 'w-full max-w-0' }, size: { hideOnMobile: true, className: 'text-right' }, last_modified: { hideOnMobile: true }, actions: { className: 'w-0' } }} />}
        <div className="flex min-h-12 items-center justify-between gap-2 border-t border-border-light py-2"><span className="font-desc text-sm text-description">{t.storage.browserCount(items.length, prefixes.length)}</span>{objects.hasNextPage && <Button size="sm" loading={objects.isFetchingNextPage} onClick={() => objects.fetchNextPage()}>{t.storage.more}</Button>}</div>
      </>}
    </Card>}
    {uploading && <UploadObjects ctx={ctx} bucket={bucket} prefix={prefix} mode={uploading} onClose={() => setUploading(undefined)} />}
    {creatingFolder && <CreateStorageFolder ctx={ctx} bucket={bucket} prefix={prefix} onCreated={(key) => { navigate(key); setCreatingFolder(false) }} onClose={() => setCreatingFolder(false)} />}
    {signedLink && <Dialog open onOpenChange={(v) => !v && setSignedLink(undefined)}><DialogContent title={t.storage.temporaryLink} description={signedLink.key}>
      <p className="font-desc text-sm text-description">{t.storage.linkExpiry(fmtDateTime(lang, signedLink.expires))}</p>
      <p className="font-desc text-sm text-description">{t.storage.linkHint}</p>
      <Field label={t.storage.temporaryLink} htmlFor="storage-signed-url"><div className="flex min-w-0 items-center gap-2"><Input id="storage-signed-url" readOnly value={signedLink.url} onFocus={(event) => event.target.select()} /><CopyButton value={signedLink.url} ariaLabel={t.storage.copyLink} /></div></Field>
    </DialogContent></Dialog>}
    {download && <Dialog open onOpenChange={(v) => !v && setDownload(undefined)}><DialogContent title={download.preview ? t.storage.preview : t.storage.downloadReady} description={download.object.key} footer={<Button variant="primary" asChild><a href={storageApi.contentUrl(ctx, bucket.id, download.object.key)} target="_blank" rel="noopener noreferrer" referrerPolicy="no-referrer" download={download.object.key.split('/').pop()}>{t.storage.download}</a></Button>}>
      {download.preview && <img src={download.url} alt={download.object.key} referrerPolicy="no-referrer" className="max-h-[60vh] w-full rounded-lg object-contain" />}
      <p className="font-desc text-sm text-description">{t.storage.downloadHint}</p>
    </DialogContent></Dialog>}
    <ConfirmDialog open={deleting.length > 0} onOpenChange={(v) => !v && setDeleting([])} title={deleting.length === 1 ? t.storage.deleteTitle(deleting[0]!) : t.storage.deleteMany(deleting.length)} body={t.storage.deleteHint} confirmLabel={t.common.delete} danger loading={remove.isPending} onConfirm={() => remove.mutate()} />
  </section>
}
