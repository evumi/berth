import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ArrowDown, ArrowUp, ArrowUpDown, HardDrive, RefreshCw } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { NodeStorage, OrphanVolume, ServiceStorage, StorageCategory, StorageCleanupRequest, StorageCleanupResult, StorageCleanupView, StorageKind, SystemStorage as Storage } from '@/lib/types'
import { cn, fmtBytes } from '@/lib/utils'
import { errorText, fmtDateTime, useLang, useT } from '@/i18n'
import { systemStorageEn, systemStorageZh } from '@/i18n/system-storage'
import { ErrorState } from './common'
import { SEC_BODY, SEC_HEAD } from './project-settings'
import { SettingsSkeleton } from './settings-skeleton'
import { Card, CardBody, CardHeader } from './ui/card'
import { Button } from './ui/button'
import { Checkbox, Field, Input } from './ui/input'
import { Callout, EmptyState, toast } from './ui/feedback'
import { StatusPill } from './ui/badge'
import { Dialog, DialogContent } from './ui/dialog'
import { DataTable, columnHelper } from './ui/data-table'

/*
 * System settings → Storage. Eleven categories fold into four colored groups (the app's
 * validated --chart-1..4 order) plus a neutral "other"; the table under each bar lists every
 * category with what cleanup can reclaim.
 */
const GROUPS = ['images', 'builds', 'volumes', 'logs', 'other'] as const
type Group = (typeof GROUPS)[number]
const GROUP_OF: Record<StorageKind, Group> = {
  images_in_use: 'images', images_unused: 'images', images_dangling: 'images',
  build_cache: 'builds', temp: 'builds',
  volumes_service: 'volumes', volumes_orphaned: 'volumes', volumes_platform: 'volumes',
  containers: 'logs', container_logs: 'logs',
  other: 'other',
}
const GROUP_COLOR: Record<Group, string | undefined> = {
  images: 'var(--chart-1)', builds: 'var(--chart-2)', volumes: 'var(--chart-3)', logs: 'var(--chart-4)', other: undefined,
}
const KIND_ORDER: StorageKind[] = ['images_in_use', 'images_unused', 'images_dangling', 'build_cache', 'temp', 'volumes_service', 'volumes_orphaned', 'volumes_platform', 'containers', 'container_logs', 'other']

function useSystemStorageText() {
  return useLang() === 'zh' ? systemStorageZh : systemStorageEn
}

type Scope = { kind: 'all' } | { kind: 'node'; nodeId: string; name: string } | { kind: 'service'; row: ServiceStorage; name: string }

export function SystemStorageSettings() {
  const state = useQuery({
    ...q.systemStorage(),
    // Measurements the panel runs in the background: follow them until they finish.
    refetchInterval: (query) => query.state.data?.nodes.some((n) => n.refreshing) && !query.state.error ? 3_000 : false,
  })
  if (state.isPending) return <SettingsSkeleton />
  if (state.isError) return <ErrorState error={state.error} onRetry={() => state.refetch()} />
  return <StorageView data={state.data} />
}

function StorageView({ data }: { data: Storage }) {
  const s = useSystemStorageText()
  const t = useT()
  const qc = useQueryClient()
  const nodes = useQuery({ ...q.nodes(), refetchInterval: false })
  const nodeName = (id: string) => nodes.data?.items.find((n) => n.id === id)?.name ?? id
  const [cleanup, setCleanup] = React.useState<Scope | null>(null)
  const [deleting, setDeleting] = React.useState<{ node: string; volume: OrphanVolume } | null>(null)
  const refresh = useMutation({
    mutationFn: () => api.systemStorage(true),
    onSuccess: (d) => qc.setQueryData(qk.systemStorage, d),
    onError: (e) => toast(errorText(t, e), 'danger'),
  })
  return <div className="flex flex-col gap-8">
    <Card>
      <CardHeader className={SEC_HEAD} description={s.subtitle} actions={<div className="flex flex-wrap gap-2">
        <Button size="sm" variant="secondary" loading={refresh.isPending} onClick={() => refresh.mutate()}><RefreshCw />{s.refresh}</Button>
        <Button size="sm" variant="primary" disabled={!data.nodes.some((n) => n.status === 'ok')} onClick={() => setCleanup({ kind: 'all' })}>{s.cleanupAll}</Button>
      </div>} />
      <CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
        <Schedule data={data} />
        {!data.nodes.length && <p className="font-desc text-sm text-description">{s.noNodes}</p>}
        {data.nodes.map((n) => <NodePanel key={n.node_id} node={n} name={nodeName(n.node_id)} onCleanup={() => setCleanup({ kind: 'node', nodeId: n.node_id, name: nodeName(n.node_id) })} onDelete={(volume) => setDeleting({ node: n.node_id, volume })} />)}
      </CardBody>
    </Card>
    <ServiceTable rows={data.services} onCleanup={(row, name) => setCleanup({ kind: 'service', row, name })} />
    {cleanup && <CleanupDialog scope={cleanup} data={data} nodeName={nodeName} onClose={() => setCleanup(null)} />}
    {deleting && <DeleteVolumeDialog node={deleting.node} nodeName={nodeName(deleting.node)} volume={deleting.volume} onClose={() => setDeleting(null)} />}
  </div>
}

function Schedule({ data }: { data: Storage }) {
  const s = useSystemStorageText()
  const sc = data.schedule
  const time = `${String(sc.hour).padStart(2, '0')}:${String(sc.minute).padStart(2, '0')}`
  const when = sc.weekdays.length ? s.weekly(sc.weekdays.map((d) => s.days[d]).join(', '), time) : s.daily(time)
  return <div className="flex flex-wrap items-center justify-between gap-2 rounded-md bg-fill-weak px-3 py-2 text-sm">
    <span className="text-subtitle">{s.schedule}: <span className="text-title">{sc.enabled ? s.scheduleOn(when, sc.timezone) : s.scheduleOff}</span></span>
    <Link from="/o/$org/settings/system" to="/o/$org/settings/system" search={{ section: 'maintenance' }} className="text-sm text-title underline decoration-border underline-offset-4 hover:decoration-current">{s.scheduleLink}</Link>
  </div>
}

function byKind(cs: StorageCategory[]): Map<StorageKind, StorageCategory> {
  return new Map(cs.map((c) => [c.kind, c]))
}

function NodePanel({ node: n, name, onCleanup, onDelete }: { node: NodeStorage; name: string; onCleanup: () => void; onDelete: (v: OrphanVolume) => void }) {
  const s = useSystemStorageText()
  const t = useT()
  const lang = useLang()
  const cats = byKind(n.categories)
  const ok = n.status === 'ok'
  const known = n.disk_total_bytes > 0
  const counted = n.categories.reduce((a, c) => a + Math.max(c.bytes, 0), 0)
  const track = known ? n.disk_total_bytes : Math.max(counted, 1)
  const groupBytes = (g: Group) => n.categories.filter((c) => GROUP_OF[c.kind] === g).reduce((a, c) => a + Math.max(c.bytes, 0), 0)
  return <div className="flex min-w-0 flex-col gap-3 rounded-lg bg-fill-weak p-4" data-testid="storage-node">
    <div className="flex flex-wrap items-center justify-between gap-2">
      <div className="flex min-w-0 flex-wrap items-center gap-2"><h3 className="break-all font-medium text-title">{name}</h3>
        <StatusPill tone={ok ? 'live' : n.status === 'failed' ? 'failed' : n.status === 'measuring' ? 'building' : 'idle'}>{s.status[n.status]}</StatusPill>
        {ok && n.refreshing && <span className="font-desc text-xs text-description">{s.refreshing}</span>}</div>
      {ok && <Button size="sm" variant="secondary" onClick={onCleanup}>{s.cleanupNode}</Button>}
    </div>
    {n.status === 'failed' && n.error && <Callout tone="danger">{n.error}</Callout>}
    {ok && n.refresh_error && <Callout tone="warn" title={s.refreshFailed}>{n.refresh_error}</Callout>}
    {ok && <>
      <div className="flex flex-col gap-1.5">
        <div role="img" aria-label={known ? s.used(fmtBytes(n.disk_used_bytes), fmtBytes(n.disk_total_bytes)) : s.diskUnknown} className="flex h-2.5 w-full gap-px overflow-hidden rounded-full bg-fill">
          {GROUPS.map((g) => {
            const b = groupBytes(g)
            return b > 0 ? <span key={g} className={cn('h-full', !GROUP_COLOR[g] && 'bg-description opacity-40')} style={{ width: `${Math.min(100, (b / track) * 100)}%`, background: GROUP_COLOR[g] }} /> : null
          })}
        </div>
        <div className="flex flex-wrap justify-between gap-x-4 gap-y-1 font-desc text-xs tabular-nums text-description">
          <span>{known ? s.used(fmtBytes(n.disk_used_bytes), fmtBytes(n.disk_total_bytes)) : s.diskUnknown}</span>
          {known && <span>{s.free(fmtBytes(n.disk_free_bytes))}</span>}
          {n.measured_at && <span>{s.measured(fmtDateTime(lang, n.measured_at))}</span>}
        </div>
        <ul className="flex flex-wrap gap-x-4 gap-y-1 text-xs text-subtitle">
          {GROUPS.map((g) => <li key={g} className="flex items-center gap-1.5"><span aria-hidden className={cn('size-2 shrink-0 rounded-[2px]', !GROUP_COLOR[g] && 'bg-description opacity-40')} style={{ background: GROUP_COLOR[g] }} />{s.groups[g]} <span className="tabular-nums text-description">{fmtBytes(groupBytes(g))}</span></li>)}
        </ul>
      </div>
      <table className="w-full font-desc text-sm">
        <thead><tr className="text-left text-xs text-description"><th className="py-1 font-medium">{s.category}</th><th className="py-1 text-right font-medium">{s.size}</th><th className="py-1 text-right font-medium">{s.reclaimable}</th></tr></thead>
        <tbody>{KIND_ORDER.filter((k) => cats.has(k)).map((k) => {
          const c = cats.get(k)!
          return <tr key={k} className="border-t border-border-light"><td className="py-1.5 pr-2 text-title">{s.kinds[k]}{c.count > 0 && <span className="ml-1 text-xs text-description">({c.count})</span>}</td>
            <td className="py-1.5 text-right tabular-nums text-title">{fmtBytes(c.bytes)}</td>
            <td className="py-1.5 text-right tabular-nums text-description">{c.reclaimable_bytes > 0 ? fmtBytes(c.reclaimable_bytes) : '—'}</td></tr>
        })}</tbody>
      </table>
    </>}
    {n.warnings.map((w, i) => <Callout key={i} tone="warn">{w}</Callout>)}
    {n.orphan_volumes.length > 0 && <div className="flex flex-col gap-2 border-t border-border-light pt-3">
      <h4 className="font-medium text-title">{s.orphans}</h4><p className="font-desc text-sm text-description">{s.orphanHint}</p>
      {n.orphan_volumes.map((v) => <div key={v.name} className="flex flex-wrap items-center justify-between gap-3"><div className="min-w-0">
        <p className="break-all font-mono text-sm text-title">{v.name}</p>
        <p className="font-desc text-xs text-description">{v.size_bytes < 0 ? s.unknownSize : fmtBytes(v.size_bytes)} · {fmtDateTime(lang, v.created_at)}</p></div>
        <Button variant="danger-ghost" size="sm" disabled={!ok} onClick={() => onDelete(v)}>{t.common.delete}</Button></div>)}
    </div>}
  </div>
}

type SortKey = 'name' | 'image_bytes' | 'volume_bytes' | 'log_bytes' | 'container_bytes' | 'total' | 'reclaimable_bytes'
const total = (r: ServiceStorage) => r.image_bytes + r.volume_bytes + r.log_bytes + r.container_bytes

function ServiceTable({ rows, onCleanup }: { rows: ServiceStorage[]; onCleanup: (row: ServiceStorage, name: string) => void }) {
  const s = useSystemStorageText()
  const [sort, setSort] = React.useState<{ key: SortKey; desc: boolean }>({ key: 'total', desc: true })
  const label = React.useCallback((r: ServiceStorage) => r.visible && !r.deleted && r.service_name ? r.service_name : r.service_id, [])
  const sorted = React.useMemo(() => {
    const value = (r: ServiceStorage): number | string => sort.key === 'name' ? label(r).toLowerCase() : sort.key === 'total' ? total(r) : r[sort.key]
    return [...rows].sort((a, b) => {
      const x = value(a), y = value(b)
      const c = x < y ? -1 : x > y ? 1 : 0
      return sort.desc ? -c : c
    })
  }, [rows, sort, label])
  const header = React.useCallback((key: SortKey, text: string, right = true) => {
    const active = sort.key === key
    const Icon = !active ? ArrowUpDown : sort.desc ? ArrowDown : ArrowUp
    return <button type="button" aria-label={s.sortBy(text)} aria-pressed={active} onClick={() => setSort((old) => ({ key, desc: old.key === key ? !old.desc : key !== 'name' }))}
      className={cn('inline-flex items-center gap-1 rounded-xs outline-none hover:text-title focus-visible:ring-2 focus-visible:ring-focus', right && 'flex-row-reverse', active && 'text-title')}>
      {text}<Icon aria-hidden className="size-3" /></button>
  }, [sort, s])
  const columns = React.useMemo(() => {
    const c = columnHelper<ServiceStorage>()
    const bytes = (n: number) => <span className="whitespace-nowrap tabular-nums">{fmtBytes(n)}</span>
    return [
      c.display({ id: 'name', header: () => header('name', s.service, false), cell: ({ row: { original: r } }) => <ServiceName row={r} /> }),
      c.display({ id: 'image_bytes', header: () => header('image_bytes', s.images), cell: ({ row }) => bytes(row.original.image_bytes) }),
      c.display({ id: 'volume_bytes', header: () => header('volume_bytes', s.volumes), cell: ({ row }) => bytes(row.original.volume_bytes) }),
      c.display({ id: 'log_bytes', header: () => header('log_bytes', s.logs), cell: ({ row }) => bytes(row.original.log_bytes) }),
      c.display({ id: 'container_bytes', header: () => header('container_bytes', s.containers), cell: ({ row }) => bytes(row.original.container_bytes) }),
      c.display({ id: 'total', header: () => header('total', s.total), cell: ({ row }) => <span className="whitespace-nowrap font-medium tabular-nums">{fmtBytes(total(row.original))}</span> }),
      c.display({ id: 'reclaimable_bytes', header: () => header('reclaimable_bytes', s.reclaimable), cell: ({ row }) => <span className="whitespace-nowrap tabular-nums text-description">{row.original.reclaimable_bytes > 0 ? fmtBytes(row.original.reclaimable_bytes) : '—'}</span> }),
      c.display({ id: 'actions', header: () => null, cell: ({ row: { original: r } }) => <Button size="xs" variant="ghost" aria-label={s.cleanupService(label(r))} onClick={() => onCleanup(r, label(r))}>{s.cleanup}</Button> }),
    ]
  }, [header, s, onCleanup, label])
  return <Card data-testid="storage-services">
    <CardHeader className={SEC_HEAD} title={s.services} description={s.servicesHint} />
    {rows.length === 0 ? <EmptyState icon={HardDrive} title={s.noServices} /> : <DataTable columns={columns} data={sorted} getRowId={(r) => r.org_id + '/' + r.service_id} meta={{
      name: { className: 'w-full max-w-0' },
      image_bytes: { hideOnMobile: true, className: 'text-right' },
      volume_bytes: { hideOnMobile: true, className: 'text-right' },
      log_bytes: { hideOnMobile: true, className: 'text-right' },
      container_bytes: { hideOnMobile: true, className: 'text-right' },
      total: { className: 'text-right' },
      reclaimable_bytes: { hideOnMobile: true, className: 'text-right' },
      actions: { className: 'w-0' },
    }} />}
  </Card>
}

function ServiceName({ row: r }: { row: ServiceStorage }) {
  const s = useSystemStorageText()
  if (!r.visible) return <div className="min-w-0"><p className="truncate text-title" title={s.hiddenHint}>{s.hiddenOrg}</p><p className="truncate font-mono text-xs text-description">{r.service_id}</p></div>
  if (r.deleted || !r.service_name) return <div className="min-w-0"><p className="truncate text-title">{s.deleted}</p><p className="truncate font-mono text-xs text-description">{r.org_name} · {r.service_id}</p></div>
  return <div className="min-w-0">
    <Link to="/o/$org/services/$service" params={{ org: r.org_id, service: r.service_id }} className="block truncate font-medium text-title hover:underline">{r.service_name}</Link>
    <p className="truncate text-xs text-description">{r.org_name}</p>
  </div>
}

type Steps = { images: boolean; build_cache: boolean; logs: boolean; temp_dirs: boolean }

const nodeBytes = (r: StorageCleanupResult) => r.image_bytes + r.build_cache_bytes + r.log_bytes + r.temp_bytes
// Something to remove even when it frees no bytes: unused images whose layers other images
// still share are removed (freeing their layers later) though their unique size is 0.
const nodeItems = (r: StorageCleanupResult) => r.images + r.log_files + r.temp_dirs + (r.build_cache_bytes > 0 ? 1 : 0)

function CleanupDialog({ scope, data, nodeName, onClose }: { scope: Scope; data: Storage; nodeName: (id: string) => string; onClose: () => void }) {
  const s = useSystemStorageText()
  const t = useT()
  const qc = useQueryClient()
  const service = scope.kind === 'service'
  const [steps, setSteps] = React.useState<Steps>({ images: true, build_cache: !service, logs: true, temp_dirs: !service })
  // A finished run that had failures or warnings: kept open so they are read before closing.
  const [done, setDone] = React.useState<StorageCleanupView | null>(null)
  const base: StorageCleanupRequest = {
    ...steps,
    ...(scope.kind === 'node' ? { node_id: scope.nodeId } : {}),
    ...(scope.kind === 'service' ? { org_id: scope.row.org_id, service_id: scope.row.service_id, build_cache: false, temp_dirs: false } : {}),
  }
  const any = steps.images || steps.logs || (!service && (steps.build_cache || steps.temp_dirs))
  const preview = useQuery({
    queryKey: ['platform', 'storage', 'preview', base],
    queryFn: () => api.previewStorageCleanup(base),
    enabled: any && !done,
    retry: false,
    staleTime: 0,
    gcTime: 0,
  })
  const run = useMutation({
    mutationFn: () => api.storageCleanup(base),
    onSuccess: (v) => {
      void qc.invalidateQueries({ queryKey: qk.systemStorage })
      if (v.results.every((r) => r.status === 'ok' && !r.warnings.length)) {
        toast(s.freed(fmtBytes(v.total_bytes)))
        onClose()
        return
      }
      setDone(v)
    },
  })
  const freeable = preview.data?.total_bytes ?? 0
  const items = preview.data?.results.reduce((n, r) => n + (r.status === 'ok' ? nodeItems(r) : 0), 0) ?? 0
  const sharedOnly = freeable <= 0 && items > 0
  const amount = sharedOnly ? s.sharedLayers : fmtBytes(freeable)
  const title = scope.kind === 'all' ? s.cleanupScopeAll : scope.kind === 'node' ? s.cleanupScopeNode(scope.name) : s.cleanupScopeService(scope.name)
  const stepList: (keyof Steps)[] = service ? ['images', 'logs'] : ['images', 'build_cache', 'logs', 'temp_dirs']
  const logsOff = data.log_days <= 0 && data.log_mb <= 0
  const hint = (k: keyof Steps) => k === 'images' ? s.stepHints.images(data.keep_deployments) : k === 'logs' ? (logsOff ? s.stepHints.logsOff : s.stepHints.logs(data.log_days, data.log_mb)) : s.stepHints[k]
  const busy = run.error instanceof ApiError && run.error.status === 409
  const failures = (v: StorageCleanupView) => v.results.filter((r) => r.status !== 'ok' || r.warnings.length > 0)
  if (done) return <Dialog open onOpenChange={(open) => { if (!open) onClose() }}>
    <DialogContent title={s.cleanupTitle} description={title} footer={<Button variant="primary" onClick={onClose}>{s.close}</Button>}>
      <div className="flex flex-col gap-3" data-testid="storage-cleanup-result">
        <p className="text-base font-medium text-title">{s.freed(fmtBytes(done.total_bytes))}</p>
        <Callout tone="warn" title={s.partial}>
          <ul className="flex flex-col gap-1">{failures(done).map((r) => <li key={r.node_id}>
            <span className="font-medium">{nodeName(r.node_id)}</span>: {r.status === 'ok' ? fmtBytes(nodeBytes(r)) : s.status[r.status]}{r.error ? ` (${r.error})` : ''}
            {r.warnings.map((w, i) => <p key={i} className="font-desc text-xs">{w}</p>)}
          </li>)}</ul>
        </Callout>
      </div>
    </DialogContent>
  </Dialog>
  return <Dialog open onOpenChange={(open) => { if (!open && !run.isPending) onClose() }}>
    <DialogContent title={s.cleanupTitle} description={title} dismissible={!run.isPending} className="sm:max-w-lg" footer={<>
      <Button disabled={run.isPending} onClick={onClose}>{t.common.cancel}</Button>
      <Button variant="primary" disabled={!any || !preview.data || (freeable <= 0 && items <= 0) || preview.isFetching} loading={run.isPending} onClick={() => run.mutate()}>{s.confirm(amount)}</Button>
    </>}>
      <div className="flex flex-col gap-4">
        <fieldset className="flex flex-col gap-3">
          {stepList.map((k) => <label key={k} className="flex cursor-pointer items-start gap-2.5 text-sm">
            <Checkbox className="mt-0.5" checked={steps[k]} disabled={run.isPending} onChange={(e) => setSteps((old) => ({ ...old, [k]: e.target.checked }))} />
            <span className="flex flex-col gap-0.5"><span className="font-medium text-title">{s.steps[k]}</span><span className="font-desc text-xs text-description">{hint(k)}</span></span>
          </label>)}
        </fieldset>
        {service && <p className="font-desc text-xs text-description">{s.serviceOnly}</p>}
        <div aria-live="polite" className="flex flex-col gap-2">
          {!any ? null : preview.isFetching ? <p className="font-desc text-sm text-description">{s.previewing}</p>
            : preview.isError ? <Callout tone="danger">{errorText(t, preview.error)}</Callout>
            : preview.data && (freeable > 0 || items > 0 ? <>
              <p className="text-base font-medium text-title" data-testid="storage-preview">{s.willFree(amount)}</p>
              {preview.data.results.length > 1 && <ul className="font-desc text-xs tabular-nums text-description">{preview.data.results.map((r) => <li key={r.node_id}>{s.nodeResult(nodeName(r.node_id), r.status === 'ok' ? fmtBytes(nodeBytes(r)) : s.status[r.status])}</li>)}</ul>}
              {steps.images && <p className="font-desc text-xs text-description">{s.estimate}</p>}
            </> : <p className="font-desc text-sm text-description">{s.nothing}</p>)}
          {preview.data?.results.flatMap((r) => r.warnings).map((w, i) => <Callout key={i} tone="warn">{w}</Callout>)}
        </div>
        {run.error && <Callout tone="danger">{busy ? s.busy : errorText(t, run.error)}</Callout>}
      </div>
    </DialogContent>
  </Dialog>
}

function DeleteVolumeDialog({ node, nodeName, volume, onClose }: { node: string; nodeName: string; volume: OrphanVolume; onClose: () => void }) {
  const s = useSystemStorageText()
  const t = useT()
  const qc = useQueryClient()
  const [typed, setTyped] = React.useState('')
  const preview = useQuery({ queryKey: ['platform', 'storage', 'volume', node, volume.name], queryFn: () => api.previewStorageVolume(node, volume.name), retry: false, staleTime: 0, gcTime: 0 })
  const del = useMutation({
    mutationFn: () => api.deleteStorageVolume(node, volume.name, typed),
    onSuccess: () => { toast(s.deleted_); void qc.invalidateQueries({ queryKey: qk.systemStorage }); void qc.invalidateQueries({ queryKey: qk.nodeCleanup }); onClose() },
  })
  const gone = (e: unknown) => e instanceof ApiError && e.status === 409
  // The node answers -1 when it has no recent measurement; the listed size is the last one.
  const sizeOf = (fresh: number, listed: number) => fresh >= 0 ? fmtBytes(fresh) : listed >= 0 ? fmtBytes(listed) : s.unknownSize
  const ok = typed === volume.name && !!preview.data && !del.isPending
  const submit = () => { if (ok) del.mutate() }
  return <Dialog open onOpenChange={(open) => { if (!open && !del.isPending) onClose() }}>
    <DialogContent title={s.deleteTitle(volume.name)} description={nodeName} dismissible={!del.isPending} footer={<>
      <Button disabled={del.isPending} onClick={onClose}>{t.common.cancel}</Button>
      <Button variant="danger" disabled={!ok} loading={del.isPending} onClick={submit}>{s.deleteVolume}</Button>
    </>}>
      <form onSubmit={(e) => { e.preventDefault(); submit() }} className="flex flex-col gap-3">
        <Callout tone="danger" title={s.deleteWarning}>{s.deleteChecks}</Callout>
        {preview.isPending ? <p className="font-desc text-sm text-description">{s.previewing}</p>
          : preview.isError ? <Callout tone="warn">{gone(preview.error) ? s.notOrphan : errorText(t, preview.error)}</Callout>
          : <p className="text-base font-medium text-title" data-testid="storage-volume-preview">{s.deleteSize(sizeOf(preview.data.size_bytes, volume.size_bytes))}</p>}
        <Field label={t.common.typeToConfirm(volume.name)} htmlFor="storage-volume-confirm">
          <Input id="storage-volume-confirm" autoComplete="off" spellCheck={false} className="font-mono" value={typed} disabled={del.isPending || !preview.data} onChange={(e) => setTyped(e.target.value)} />
        </Field>
        {del.error && <Callout tone="danger">{gone(del.error) ? s.notOrphan : errorText(t, del.error)}</Callout>}
      </form>
    </DialogContent>
  </Dialog>
}
