// Queues page pieces: the queue list, create/edit/delete, the queue detail (chart, deliveries,
// dead letters), the environment's alarms (target, pending, failed), the test-message dialog
// and the usage snippets.
import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useInfiniteQuery, useMutation, useQuery, useQueryClient, type QueryKey } from '@tanstack/react-query'
import { defineChart, colorLegend, lineY } from '@tanstack/charts'
import { scaleLinear } from '@tanstack/charts/scales/linear'
import { crosshair } from '@tanstack/charts/crosshair'
import { Chart } from '@tanstack/charts/react'
import { AlarmClock, ArrowLeft, Cloud, Eye, KeyRound, ListOrdered, Pencil, Plus, RotateCcw, Send, Settings2, ShieldCheck, Skull, Target, Trash2, TriangleAlert, X } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { timeTooltip } from '@/lib/chart-tooltip'
import { q, qk, serviceStatusFor } from '@/lib/queries'
import type {
  AlarmTarget,
  ContentType,
  DeadLetter,
  DlqSelection,
  Environment,
  List,
  PendingAlarm,
  Queue,
  QueueCell,
  QueueDelivery,
  QueueDetail,
  QueueMessage,
  QueueMode,
  QueuePoint,
  ServiceWithStatus,
} from '@/lib/types'
import {
  QUEUE_DEFAULTS,
  QUEUE_LIMITS,
  RETENTION_OPTIONS,
  alarmSnippets,
  buildBody,
  checkQueueForm,
  intIn,
  parseDelay,
  queueBody,
  queueSnippets,
  resultTone,
  retentionParts,
  showBody,
  validPath,
  type QueueForm,
  type QueueFormField,
  type QueueNumberField,
  type Snippet,
} from '@/lib/queues'
import { cloudflareSnippets } from '@/lib/api-tokens'
import { isRegional } from '@/lib/valkey-cells'
import { cn, fmtBytes } from '@/lib/utils'
import { errorText, fmtDateTime, localeFor, pickLang, relTime, useLang, useT, type Lang } from '@/i18n'
import type { Messages } from '@/i18n/zh'
import { toastError } from './toast-error'
import { CopyButton, Dot, ErrorState, Mono, Segmented } from './common'
import { ConfirmDialog } from './confirm'
import { Badge, Chip } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardBody, CardHeader } from './ui/card'
import { DataTable, TableSkeleton, columnHelper } from './ui/data-table'
import { Dialog, DialogContent } from './ui/dialog'
import { Callout, EmptyState, Skeleton, toast } from './ui/feedback'
import { Checkbox, Field, Input, NativeSelect } from './ui/input'
import { SEC_BODY, SEC_HEAD, SwitchRow } from './project-settings'
import { CodeEditor } from './code-editor'
import { CodeBlock } from './code-block'
import { TabCount } from './ui/tabs'

const cellTone = { none: 'neutral', provisioning: 'progress', ready: 'ok', failed: 'danger', deleting: 'warn' } as const

export interface QueueCtx {
  org: string
  project: string
  env: Environment
  canWrite: boolean
  /** Regional projects: the Valkey cell queue data comes from ('' is the home cell, and the only one otherwise). */
  region?: string
}

const PAGE = 50
/** Deliveries shown before "show all". */
const SHORT = 15
const num = (n: number | undefined) => (n === undefined ? '—' : n.toLocaleString())

function fmtRetention(t: Messages, s: number) {
  const r = retentionParts(s)
  return r.unit === 'd' ? t.common.days(r.n) : t.common.hours(r.n)
}

function fmtMs(ms: number) {
  if (ms < 1000) return `${Math.round(ms)} ms`
  return `${(ms / 1000).toFixed(ms < 10_000 ? 2 : 1)} s`
}

/** 503 while the Valkey is not ready reads as a state, not an error. */
function DataError({ error, onRetry }: { error: unknown; onRetry: () => void }) {
  const t = useT()
  if (error instanceof ApiError && error.code === 'unavailable')
    return (
      <div className="py-3" data-testid="queue-unavailable">
        <Callout>{t.queues.unavailable}</Callout>
      </div>
    )
  return <ErrorState error={error} onRetry={onRetry} className="my-3" />
}

/** A service picker over the project's services that can take requests (no databases). */
function ServicePicker({ ctx, id, value, onChange, invalid }: { ctx: QueueCtx; id: string; value: string; onChange: (v: string) => void; invalid?: boolean }) {
  const t = useT()
  const services = useQuery(q.services(ctx.org, ctx.project))
  const consumers = (services.data?.items ?? []).filter((s) => s.source.type !== 'database')
  const deployed = (s: ServiceWithStatus) => !!serviceStatusFor(s, ctx.env.id)?.status
  return (
    <NativeSelect id={id} value={value} onChange={(e) => onChange(e.target.value)} aria-invalid={invalid || undefined}>
      <option value="">{t.queues.form.consumerPick}</option>
      {consumers.map((s) => (
        <option key={s.id} value={s.id}>
          {s.name}
          {deployed(s) ? '' : t.queues.form.consumerNotDeployed}
        </option>
      ))}
    </NativeSelect>
  )
}

function useHasConsumers(ctx: QueueCtx) {
  const services = useQuery(q.services(ctx.org, ctx.project))
  return services.isPending || (services.data?.items ?? []).some((s) => s.source.type !== 'database')
}

/** "Push → worker /jobs/emails" or "Pull". */
export function ModeLine({ queue, className }: { queue: Queue; className?: string }) {
  const t = useT()
  return (
    <span className={cn('flex min-w-0 items-center gap-1.5 font-desc text-xs text-description', className)}>
      <Badge tone={queue.mode === 'push' ? 'progress' : 'outline'}>{t.queues.mode[queue.mode]}</Badge>
      {queue.mode === 'push' ? (
        <span className="min-w-0 truncate" title={`${queue.consumer_service_name ?? ''} ${queue.path ?? ''}`}>
          → <span className="font-medium text-subtitle">{queue.consumer_service_name || t.queues.noConsumer}</span> <span className="font-mono">{queue.path}</span>
        </span>
      ) : (
        <span className="truncate">{t.queues.pullHint}</span>
      )}
    </span>
  )
}

function Num({ v, danger }: { v: number | undefined; danger?: boolean }) {
  return (
    <span className={cn('block whitespace-nowrap text-right text-sm tabular-nums', v === undefined ? 'text-helper' : danger && v > 0 ? 'font-semibold text-danger-fg' : 'text-title')}>
      {num(v)}
    </span>
  )
}

/** Number tiles: two across on phones, four from lg. */
function StatTiles({ items, loading, testId }: { items: { label: string; hint: string; value?: number; danger?: boolean }[]; loading: boolean; testId: string }) {
  return (
    <div className="grid grid-cols-2 gap-3 lg:grid-cols-4" data-testid={testId}>
      {items.map((x) => (
        <div key={x.label} className="flex min-w-0 flex-col gap-0.5 rounded-lg bg-fill-weak px-4 py-3">
          <span className="truncate text-sm font-medium text-subtitle">{x.label}</span>
          {loading ? (
            <Skeleton className="my-1.5 h-5 w-12" />
          ) : (
            <span className={cn('text-2xl font-medium tabular-nums', x.danger && (x.value ?? 0) > 0 ? 'text-danger-fg' : x.value === undefined ? 'text-helper' : 'text-title')}>{num(x.value)}</span>
          )}
          <span className="truncate font-desc text-xs text-description">{x.hint}</span>
        </div>
      ))}
    </div>
  )
}

// ---------- Queue list ----------

const col = columnHelper<Queue>()

export function QueueList({ ctx, onOpen }: { ctx: QueueCtx; onOpen: (name: string) => void }) {
  const t = useT()
  const { org, project, env, canWrite } = ctx
  const list = useQuery(q.queues(org, project, env.id, ctx.region))
  const [editing, setEditing] = React.useState<Queue | 'new'>()
  const [deleting, setDeleting] = React.useState<Queue>()
  const items = list.data?.items ?? []
  const columns = React.useMemo(
    () => [
      col.accessor('name', {
        header: t.queues.columns.name,
        cell: (c) => (
          <div className="flex min-w-0 flex-col gap-1 py-1">
            <span className="flex min-w-0 items-center gap-1.5">
              <span className="truncate font-mono text-sm font-medium text-title">{c.getValue()}</span>
              {!!c.row.original.warnings?.length && (
                <span className="shrink-0 text-warning-fg" role="img" aria-label={c.row.original.warnings.join(' ')} title={c.row.original.warnings.join('\n')} data-testid="queue-warning">
                  <TriangleAlert className="size-3.5" />
                </span>
              )}
            </span>
            <ModeLine queue={c.row.original} />
          </div>
        ),
      }),
      col.display({ id: 'ready', header: t.queues.columns.ready, cell: (c) => <Num v={c.row.original.stats?.ready} /> }),
      col.display({ id: 'in_flight', header: t.queues.columns.inFlight, cell: (c) => <Num v={c.row.original.stats?.in_flight} /> }),
      col.display({ id: 'delayed', header: t.queues.columns.delayed, cell: (c) => <Num v={c.row.original.stats?.delayed} /> }),
      col.display({ id: 'dead', header: t.queues.columns.dead, cell: (c) => <Num v={c.row.original.stats?.dead} danger /> }),
      col.display({
        id: 'hour',
        header: t.queues.columns.lastHour,
        cell: (c) => {
          const s = c.row.original.stats
          if (!s) return <span className="block text-right text-sm text-helper">—</span>
          return (
            <span className="block whitespace-nowrap text-right text-sm tabular-nums text-description" title={t.queues.lastHour(s.delivered_1h, s.failed_1h)}>
              <span className="text-success-fg">{s.delivered_1h.toLocaleString()}</span>
              {' / '}
              <span className={s.failed_1h ? 'text-danger-fg' : undefined}>{s.failed_1h.toLocaleString()}</span>
            </span>
          )
        },
      }),
      ...(canWrite
        ? [
            col.display({
              id: 'actions',
              header: () => <span className="sr-only">{t.common.edit}</span>,
              cell: (c) => (
                <div className="flex justify-end gap-0.5" onClick={(e) => e.stopPropagation()}>
                  <Button size="icon-sm" variant="ghost" aria-label={`${t.queues.edit} ${c.row.original.name}`} title={t.queues.edit} onClick={() => setEditing(c.row.original)}>
                    <Pencil />
                  </Button>
                  <Button size="icon-sm" variant="danger-ghost" aria-label={`${t.common.delete} ${c.row.original.name}`} title={t.common.delete} onClick={() => setDeleting(c.row.original)}>
                    <Trash2 />
                  </Button>
                </div>
              ),
            }),
          ]
        : []),
    ],
    [t, canWrite],
  )
  return (
    <section className="flex flex-col gap-3" aria-label={t.queues.title}>
      <Card data-testid="queue-list">
        {/* The page and its tab are already titled "Queues": the list starts with its count and action. */}
        <div className="flex min-h-9 flex-wrap items-center justify-between gap-3 pb-3">
          <span className="font-desc text-sm tabular-nums text-description">{list.data ? t.queues.count(items.length) : ''}</span>
          {canWrite && (
            <Button variant="primary" size="sm" onClick={() => setEditing('new')}>
              <Plus />
              {t.queues.create}
            </Button>
          )}
        </div>
        {list.isError ? (
          <ErrorState error={list.error} onRetry={() => list.refetch()} className="my-3" />
        ) : list.isPending ? (
          <TableSkeleton rows={3} />
        ) : items.length === 0 ? (
          <EmptyState icon={ListOrdered} title={t.queues.empty} body={t.queues.emptyHint} />
        ) : (
          <DataTable
            columns={columns}
            data={items}
            getRowId={(x) => x.name}
            onRowClick={(x) => onOpen(x.name)}
            meta={{
              name: { className: 'w-full max-w-0' },
              ready: { className: 'text-right' },
              in_flight: { hideOnMobile: true, className: 'text-right' },
              delayed: { hideOnMobile: true, className: 'text-right' },
              dead: { className: 'text-right' },
              hour: { hideOnMobile: true, className: 'text-right' },
              actions: { className: 'w-0' },
            }}
          />
        )}
      </Card>
      {editing && <QueueDialog ctx={ctx} queue={editing === 'new' ? undefined : editing} onClose={() => setEditing(undefined)} onCreated={onOpen} />}
      {deleting && <DeleteQueueDialog ctx={ctx} name={deleting.name} onClose={() => setDeleting(undefined)} />}
    </section>
  )
}

// ---------- Create / edit / delete ----------

function formOf(qu?: Queue): QueueForm {
  const n = (k: QueueNumberField) => String(qu?.[k] ?? QUEUE_DEFAULTS[k])
  return {
    name: qu?.name ?? '',
    mode: qu?.mode ?? 'push',
    consumer_service_id: qu?.consumer_service_id ?? '',
    binding_service_ids: qu?.binding_service_ids ?? [],
    path: qu?.path ?? '',
    max_batch_size: n('max_batch_size'),
    max_batch_timeout: n('max_batch_timeout'),
    concurrency: n('concurrency'),
    max_attempts: n('max_attempts'),
    timeout_seconds: n('timeout_seconds'),
    retention_seconds: qu?.retention_seconds ?? QUEUE_DEFAULTS.retention_seconds,
    route_to_consumers: qu?.route_to_consumers ?? false,
  }
}

const NUM_FIELDS: { k: QueueNumberField; label: keyof Messages['queues']['form']; hint: keyof Messages['queues']['form'] }[] = [
  { k: 'max_batch_size', label: 'maxBatchSize', hint: 'maxBatchSizeHint' },
  { k: 'max_batch_timeout', label: 'maxBatchTimeout', hint: 'maxBatchTimeoutHint' },
  { k: 'concurrency', label: 'concurrency', hint: 'concurrencyHint' },
  { k: 'max_attempts', label: 'maxAttempts', hint: 'maxAttemptsHint' },
  { k: 'timeout_seconds', label: 'timeout', hint: 'timeoutHint' },
]

export function QueueDialog({ ctx, queue, onClose, onCreated }: { ctx: QueueCtx; queue?: Queue; onClose: () => void; onCreated?: (name: string) => void }) {
  const t = useT()
  const qc = useQueryClient()
  const { org, project, env } = ctx
  const isNew = !queue
  const F = t.queues.form
  const bindingLang = useLang()
  const bindable = useQuery(q.services(ctx.org, ctx.project))
  const [f, setF] = React.useState<QueueForm>(() => formOf(queue))
  const [error, setError] = React.useState<{ field: QueueFormField | 'form'; text: string }>()
  const hasConsumers = useHasConsumers(ctx)
  // The setting only means something while the project's KV store is regional.
  const caps = useQuery(q.capabilities(org, project))
  const regional = isRegional(caps.data?.valkey)
  const set = <K extends keyof QueueForm>(k: K, v: QueueForm[K]) => setF((p) => ({ ...p, [k]: v }))
  const save = useMutation({
    mutationFn: () => {
      const body = queueBody(f, queue)
      return isNew ? api.createQueue(org, project, env.id, body) : api.updateQueue(org, project, env.id, queue.name, body)
    },
    onSuccess: (res) => {
      toast(isNew ? F.created : F.saved)
      // Show the answer at once (a reopened dialog must not show the old settings), then refetch.
      if (res)
        qc.setQueryData<List<Queue>>(q.queues(org, project, env.id, ctx.region).queryKey, (prev) =>
          prev ? { ...prev, items: isNew ? [...prev.items, res].sort((a, b) => a.name.localeCompare(b.name)) : prev.items.map((x) => (x.name === res.name ? res : x)) } : prev,
        )
      void qc.invalidateQueries({ queryKey: qk.queues(org, project, env.id) })
      onClose()
      if (isNew) onCreated?.(res?.name ?? f.name.trim())
    },
    onError: (e) => {
      if (e instanceof ApiError && e.code === 'conflict' && e.field === 'name') return setError({ field: 'name', text: F.errors.nameTaken })
      const fields: string[] = ['name', 'consumer_service_id', 'path', ...Object.keys(QUEUE_LIMITS)]
      if (e instanceof ApiError && e.code === 'invalid' && e.field && fields.includes(e.field)) return setError({ field: e.field as QueueFormField, text: errorText(t, e) })
      setError({ field: 'form', text: errorText(t, e) })
    },
  })
  const submit = () => {
    const bad = checkQueueForm(f, isNew)
    if (bad) {
      const text = bad.error === 'range' ? F.errors.range(...(QUEUE_LIMITS[bad.field as QueueNumberField] as readonly [number, number])) : F.errors[bad.error]
      return setError({ field: bad.field, text })
    }
    setError(undefined)
    save.mutate()
  }
  const err = (k: QueueFormField) => (error?.field === k ? error.text : undefined)
  return (
    <Dialog open onOpenChange={(v) => !v && onClose()}>
      <DialogContent
        title={isNew ? F.createTitle : F.editTitle(queue.name)}
        className="sm:max-w-[580px]"
        footer={
          <>
            <Button onClick={onClose}>{t.common.cancel}</Button>
            <Button variant="primary" loading={save.isPending} onClick={submit}>
              {isNew ? t.common.create : t.common.save}
            </Button>
          </>
        }
      >
        <form
          className="flex flex-col gap-4"
          noValidate
          onSubmit={(e) => {
            e.preventDefault()
            submit()
          }}
        >
          <fieldset className="flex flex-col gap-2">
            <legend className="text-base font-medium text-title">{pickLang(bindingLang, { zh: '绑定服务', en: 'Bound services', ja: 'バインドされたサービス', es: 'Servicios vinculados' })}</legend>
            <p className="font-desc text-xs text-description">{pickLang(bindingLang, {
              zh: '向所选服务注入队列连接信息。Push 仅投递给下方消费服务；Pull 由多个服务竞争消费，不广播。',
              en: 'Inject queue connection information into these services. Push uses one consumer below; pull consumers compete for messages, without broadcasting.',
              ja: '選択したサービスにキューの接続情報を注入します。Push は下の 1 つのコンシューマーにのみ配信し、Pull は複数サービス間で競合消費されブロードキャストされません。',
              es: 'Inyecta la información de conexión de la cola en estos servicios. Push entrega solo al consumidor indicado abajo; los consumidores Pull compiten por los mensajes sin difusión.',
            })}</p>
            {(bindable.data?.items ?? []).filter((s) => s.source.type !== 'database').length > 0 && (
              <div className="grid gap-1 rounded-lg bg-fill-weak p-2 sm:grid-cols-2">
                {(bindable.data?.items ?? []).filter((s) => s.source.type !== 'database').map((s) => (
                  <label key={s.id} className="flex min-h-8 cursor-pointer items-center gap-2 rounded-md px-2 py-1 text-sm text-title transition-colors hover:bg-fill">
                    <Checkbox
                      checked={f.binding_service_ids?.includes(s.id) ?? false}
                      onChange={(event) => set('binding_service_ids', event.target.checked ? [...(f.binding_service_ids ?? []), s.id] : (f.binding_service_ids ?? []).filter((id) => id !== s.id))}
                    />
                    <span className="min-w-0 truncate">{s.name}</span>
                  </label>
                ))}
              </div>
            )}
          </fieldset>
          {isNew && (

          <Field label={F.name} htmlFor="q-name" hint={F.nameHint} error={err('name')}>
              <Input
                id="q-name"
                value={f.name}
                onChange={(e) => set('name', e.target.value)}
                className="font-mono text-sm"
                placeholder="emails"
                autoComplete="off"
                spellCheck={false}
                autoFocus
                aria-invalid={!!err('name') || undefined}
              />
            </Field>
          )}
          <div className="flex flex-col gap-1.5">
            <span className="text-base font-medium text-title">{F.mode}</span>
            <Segmented<QueueMode>
              value={f.mode}
              onChange={(v) => set('mode', v)}
              options={[
                { value: 'push', label: t.queues.mode.push },
                { value: 'pull', label: t.queues.mode.pull },
              ]}
              className="self-start"
            />
            <p className="font-desc text-xs text-description">{f.mode === 'push' ? F.modePush : F.modePull}</p>
          </div>
          {f.mode === 'push' && (
            <div className="grid gap-4 sm:grid-cols-2">
              <Field label={F.consumer} htmlFor="q-consumer" hint={hasConsumers ? F.consumerHint : F.noServices} error={err('consumer_service_id')}>
                <ServicePicker ctx={ctx} id="q-consumer" value={f.consumer_service_id} onChange={(v) => set('consumer_service_id', v)} invalid={!!err('consumer_service_id')} />
              </Field>
              <Field label={F.path} htmlFor="q-path" hint={F.pathHint} error={err('path')}>
                <Input
                  id="q-path"
                  value={f.path}
                  onChange={(e) => set('path', e.target.value)}
                  placeholder="/jobs/emails"
                  className="font-mono text-sm"
                  autoComplete="off"
                  spellCheck={false}
                  aria-invalid={!!err('path') || undefined}
                />
              </Field>
            </div>
          )}
          <div className="grid grid-cols-2 gap-x-4 gap-y-4">
            {NUM_FIELDS.map(({ k, label, hint }) => (
              <Field key={k} label={F[label] as string} htmlFor={`q-${k}`} hint={F[hint] as string} error={err(k)}>
                <Input id={`q-${k}`} inputMode="numeric" value={f[k]} onChange={(e) => set(k, e.target.value)} className="tabular-nums" aria-invalid={!!err(k) || undefined} />
              </Field>
            ))}
            <Field label={F.retention} htmlFor="q-retention" hint={F.retentionHint}>
              <NativeSelect id="q-retention" value={String(f.retention_seconds)} onChange={(e) => set('retention_seconds', Number(e.target.value))}>
                {RETENTION_OPTIONS.map((s) => (
                  <option key={s} value={s}>
                    {fmtRetention(t, s)}
                  </option>
                ))}
                {!(RETENTION_OPTIONS as readonly number[]).includes(f.retention_seconds) && <option value={f.retention_seconds}>{fmtRetention(t, f.retention_seconds)}</option>}
              </NativeSelect>
            </Field>
          </div>
          {(regional || f.route_to_consumers) && (
            <SwitchRow id="q-route" label={F.routeToConsumers} hint={F.routeToConsumersHint} checked={f.route_to_consumers} onChange={(v) => set('route_to_consumers', v)} />
          )}
          {error?.field === 'form' && <Callout tone="danger">{error.text}</Callout>}
          <button type="submit" hidden />
        </form>
      </DialogContent>
    </Dialog>
  )
}

export function DeleteQueueDialog({ ctx, name, onClose, onDeleted }: { ctx: QueueCtx; name: string; onClose: () => void; onDeleted?: () => void }) {
  const t = useT()
  const qc = useQueryClient()
  const { org, project, env } = ctx
  const [typed, setTyped] = React.useState('')
  const del = useMutation({
    mutationFn: () => api.deleteQueue(org, project, env.id, name),
    onSuccess: () => {
      toast(t.queues.remove.deleted)
      qc.removeQueries({ queryKey: qk.queue(org, project, env.id, name) })
      void qc.invalidateQueries({ queryKey: qk.queues(org, project, env.id) })
      onClose()
      onDeleted?.()
    },
    onError: (e) => toastError(t, e),
  })
  const ok = typed === name
  return (
    <Dialog open onOpenChange={(v) => !v && onClose()}>
      <DialogContent
        title={t.queues.remove.title(name)}
        description={t.queues.remove.body}
        className="sm:max-w-md"
        footer={
          <>
            <Button onClick={onClose}>{t.common.cancel}</Button>
            <Button variant="danger" disabled={!ok} loading={del.isPending} onClick={() => del.mutate()}>
              {t.queues.remove.action}
            </Button>
          </>
        }
      >
        <form
          onSubmit={(e) => {
            e.preventDefault()
            if (ok) del.mutate()
          }}
        >
          <label htmlFor="q-delete-confirm" className="mb-1.5 block font-desc text-sm text-subtitle">
            {t.common.typeToConfirm(name)}
          </label>
          <Input id="q-delete-confirm" autoComplete="off" spellCheck={false} value={typed} onChange={(e) => setTyped(e.target.value)} placeholder={name} className="font-mono text-sm" />
        </form>
      </DialogContent>
    </Dialog>
  )
}

// ---------- Queue detail ----------

export function QueueDetailView({ ctx, name, onBack }: { ctx: QueueCtx; name: string; onBack: () => void }) {
  const t = useT()
  const qc = useQueryClient()
  const { org, project, env, canWrite } = ctx
  const region = ctx.region ?? ''
  const detail = useQuery(q.queue(org, project, env.id, name, region))
  const [tab, setTab] = React.useState<'deliveries' | 'dlq'>('deliveries')
  const [dialog, setDialog] = React.useState<'edit' | 'delete' | 'send'>()
  const back = (
    <Button variant="ghost" size="sm" onClick={onBack} className="-ml-2 self-start text-description">
      <ArrowLeft />
      {t.queues.detail.back}
    </Button>
  )
  if (detail.isError) {
    const gone = detail.error instanceof ApiError && detail.error.code === 'not_found'
    return (
      <section className="flex flex-col gap-3">
        {back}
        {gone ? (
          <Card>
            <EmptyState icon={ListOrdered} title={t.queues.detail.notFound(name)} body={t.queues.detail.notFoundHint} />
          </Card>
        ) : (
          <ErrorState error={detail.error} onRetry={() => detail.refetch()} />
        )}
      </section>
    )
  }
  const qu = detail.data
  const s = qu?.stats ?? undefined
  const S = t.queues.stats
  // A message, replay or purge changes this queue in this cell: its detail, deliveries and dead letters, and the list's numbers.
  const invalidate = () => {
    void qc.invalidateQueries({ queryKey: qk.queueCell(org, project, env.id, name, region) })
    void qc.invalidateQueries({ queryKey: qk.queuesCell(org, project, env.id, region) })
  }
  return (
    <section className="flex min-w-0 flex-col gap-3" aria-label={name} data-testid="queue-detail">
      {back}
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="flex min-w-0 flex-col gap-1.5">
          <h2 className="truncate font-mono text-2xl font-medium text-title">{name}</h2>
          {qu ? <ModeLine queue={qu} className="text-sm" /> : <Skeleton className="h-5 w-48" />}
        </div>
        {canWrite && qu && (
          <div className="flex flex-wrap items-center gap-2 max-sm:w-full max-sm:[&>*:not(:last-child)]:flex-1">
            <Button variant="primary" onClick={() => setDialog('send')}>
              <Send />
              {t.queues.send.action}
            </Button>
            <Button onClick={() => setDialog('edit')}>
              <Pencil />
              {t.queues.edit}
            </Button>
            <Button variant="danger-ghost" size="icon" aria-label={t.queues.remove.action} title={t.queues.remove.action} onClick={() => setDialog('delete')}>
              <Trash2 />
            </Button>
          </div>
        )}
      </div>
      {qu?.warnings?.map((w) => (
        <Callout key={w} tone="warn" title={t.kvCells.warningTitle}>
          <span data-testid="queue-cell-warning">{w}</span>
        </Callout>
      ))}
      <StatTiles
        testId="queue-stats"
        loading={!qu}
        items={[
          { label: S.ready, hint: S.readyHint, value: s?.ready },
          { label: S.in_flight, hint: S.in_flightHint, value: s?.in_flight },
          { label: S.delayed, hint: S.delayedHint, value: s?.delayed },
          { label: S.dead, hint: S.deadHint, value: s?.dead, danger: true },
        ]}
      />
      {!!qu?.cells?.length && <CellsList cells={qu.cells} current={region} />}
      <div className="grid gap-6 lg:grid-cols-[minmax(0,2fr)_minmax(0,1fr)]">
        <SeriesCard qu={qu} />
        <SettingsCard qu={qu} />
      </div>
      <Segmented aria-label={name} value={tab} onChange={setTab} className="self-start" options={(['deliveries', 'dlq'] as const).map((value) => ({ value, label: <>{t.queues.detail.tabs[value]}{value === 'dlq' && s ? <TabCount>{s.dead.toLocaleString()}</TabCount> : null}</> }))} />
      {tab === 'deliveries' ? (
        <Deliveries query={q.queueDeliveries(org, project, env.id, name, region)} testId="queue-deliveries" />
      ) : (
        <DeadList
          ctx={ctx}
          testId="queue-dlq"
          queryKey={[...qk.queueCell(org, project, env.id, name, region), 'dlq']}
          fetchPage={(cursor) => api.queueDlq(org, project, env.id, name, { cursor, limit: PAGE }, region)}
          replay={(b) => api.replayDlq(org, project, env.id, name, b, region).then((r) => r.replayed)}
          purge={(b) => api.purgeDlq(org, project, env.id, name, b, region).then((r) => r.purged)}
          message={(id) => api.queueMessage(org, project, env.id, name, id, region)}
          onChanged={invalidate}
          copy={{ empty: t.queues.dlq.empty, emptyHint: t.queues.dlq.emptyHint, replayTitle: t.queues.dlq.replayTitle, replayBody: t.queues.dlq.replayBody, replay: t.queues.dlq.replay, replaySelected: t.queues.dlq.replaySelected }}
        />
      )}
      {qu && dialog === 'edit' && <QueueDialog ctx={ctx} queue={qu} onClose={() => setDialog(undefined)} />}
      {dialog === 'delete' && <DeleteQueueDialog ctx={ctx} name={name} onClose={() => setDialog(undefined)} onDeleted={onBack} />}
      {dialog === 'send' && <SendDialog ctx={ctx} name={name} onClose={() => setDialog(undefined)} onSent={invalidate} />}
    </section>
  )
}

const chartVars = {
  '--ts-chart-tooltip-background': 'var(--surface-strong)',
  '--ts-chart-tooltip-border': '0.5px solid var(--border-light)',
  '--ts-chart-tooltip-border-radius': 'var(--r-sm)',
  '--ts-chart-tooltip-color': 'var(--text-body)',
  '--ts-chart-tooltip-font': '400 12px/16px var(--font-description)',
  '--ts-chart-tooltip-shadow': 'var(--shadow-popover)',
  '--ts-chart-tooltip-active-row-background': 'var(--fill-weak)',
  '--ts-chart-crosshair-label-halo': 'var(--surface-medium)',
  '--ts-chart-crosshair-marker-fill': 'var(--surface-medium)',
} as React.CSSProperties

/** Chart rows in palette order: published (blue), failed (orange), delivered (green). */
export function seriesRows(points: QueuePoint[], names: { published: string; delivered: string; failed: string }) {
  const rows: { t: number; series: string; v: number }[] = []
  for (const k of ['published', 'failed', 'delivered'] as const) for (const p of points) rows.push({ t: Date.parse(p.minute), series: names[k], v: p[k] })
  return rows
}

function timeFmt(lang: Lang) {
  const f = new Intl.DateTimeFormat(lang === 'en' ? 'en-GB' : localeFor(lang), { hour: '2-digit', minute: '2-digit', hour12: false })
  return (v: number) => f.format(v)
}

function SeriesCard({ qu }: { qu?: QueueDetail }) {
  const t = useT()
  const lang = useLang()
  const points = React.useMemo(() => qu?.series ?? [], [qu?.series])
  const has = points.some((p) => p.published || p.delivered || p.failed)
  const rows = React.useMemo(() => seriesRows(points, t.queues.detail), [points, t])
  const definition = React.useMemo(
    () =>
      defineChart({
        marks: [lineY(rows, { x: 't', y: 'v', z: 'series', strokeWidth: 2 }), crosshair({ x: true, y: false })],
        scales: {
          x: { scale: scaleLinear, axis: { ticks: { count: 4, format: timeFmt(lang), size: 0 } } },
          y: { scale: scaleLinear, nice: true, grid: true, axis: { ticks: { count: 3, format: (v: number) => String(Math.round(v)), size: 0 } } },
        },
        color: { legend: colorLegend({}) },
        focus: 'group-x',
        tooltip: timeTooltip(lang, (v: number) => String(Math.round(v))),
      }),
    [rows, lang],
  )
  const s = qu?.stats
  return (
    <Card data-testid="queue-chart" className="min-w-0">
      <div className="flex flex-wrap items-baseline justify-between gap-x-3 gap-y-1 pb-2 pt-1">
        <span className="text-sm font-medium text-subtitle">{t.queues.detail.chartTitle}</span>
        {s && <span className="font-desc text-sm tabular-nums text-description">{t.queues.lastHour(s.delivered_1h, s.failed_1h)}</span>}
      </div>
      {!qu ? (
        <Skeleton className="my-3 h-40 rounded-md" />
      ) : !has ? (
        <p className="py-10 text-center font-desc text-sm text-description">{qu.stats ? t.queues.detail.noSeries : t.queues.unavailable}</p>
      ) : (
        <div className="chart-host pb-2" style={chartVars}>
          <Chart definition={definition} height={180} initialWidth={560} ariaLabel={t.queues.detail.chartTitle} />
        </div>
      )}
    </Card>
  )
}

function SettingsCard({ qu }: { qu?: QueueDetail }) {
  const t = useT()
  const F = t.queues.form
  const rows: [string, React.ReactNode][] = qu
    ? [
        [t.queues.detail.consumer, qu.mode === 'push' ? <span className="font-mono text-xs">{`${qu.consumer_service_name || t.queues.noConsumer} ${qu.path ?? ''}`}</span> : t.queues.pullHint],
        [t.queues.detail.batch, t.queues.detail.batchValue(qu.max_batch_size, qu.max_batch_timeout)],
        [F.concurrency, qu.concurrency],
        [F.maxAttempts, qu.max_attempts],
        [F.timeout, qu.timeout_seconds],
        [F.retention, fmtRetention(t, qu.retention_seconds)],
      ]
    : []
  return (
    <div className="min-w-0 rounded-lg bg-fill-weak px-4 py-3.5">
      <div className="pb-1 text-sm font-medium text-subtitle">{t.queues.detail.settings}</div>
      <dl className="flex flex-col" data-testid="queue-settings">
        {qu
          ? rows.map(([k, v]) => (
              <div key={k} className="flex items-baseline justify-between gap-3 border-b border-border-light py-2 last:border-0">
                <dt className="shrink-0 font-desc text-sm text-description">{k}</dt>
                <dd className="min-w-0 truncate text-right font-desc text-sm tabular-nums text-title">{v}</dd>
              </div>
            ))
          : Array.from({ length: 6 }, (_, i) => <Skeleton key={i} className="my-2.5 h-4 w-full" />)}
      </dl>
    </div>
  )
}

/** A regional queue in every cell: its numbers there and whether a consumer runs on the nodes that use it. */
function CellsList({ cells, current }: { cells: QueueCell[]; current: string }) {
  const t = useT()
  const K = t.kvCells
  return (
    <section aria-label={K.cellsTitle} data-testid="queue-cells">
      <h3 className="text-md font-medium text-title">{K.cellsTitle}</h3>
      <ul className="mt-2 divide-y divide-border-light border-y border-border-light">
        {cells.map((c) => {
          const key = c.home ? '' : c.region
          const s = c.stats
          return (
            <li key={key || 'home'} className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1 py-2.5" data-testid={`queue-cell-${c.region || 'home'}`} aria-current={key === current ? 'true' : undefined}>
              <div className="min-w-0">
                <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
                  <Dot tone={cellTone[c.status]} pulse={c.status === 'provisioning'} />
                  <Mono className={cn('text-base', key === current ? 'font-medium text-title' : 'text-subtitle')}>{c.region || K.home}</Mono>
                  {c.home && !!c.region && <Chip>{K.home}</Chip>}
                </div>
                <p className="mt-0.5 font-desc text-sm tabular-nums text-description">{s ? K.cellStats(s.ready, s.in_flight, s.delayed, s.dead) : t.caps.valkeyStatus[c.status]}</p>
              </div>
              <span
                className={cn('flex items-center gap-1.5 font-desc text-sm', c.has_consumer === false ? 'text-warning-fg' : 'text-description')}
                data-testid={`queue-cell-consumer-${c.region || 'home'}`}
                data-consumer={c.has_consumer === null ? 'pull' : String(c.has_consumer)}
              >
                {c.has_consumer === null ? K.pull : c.has_consumer ? K.hasConsumer : K.noConsumer}
              </span>
            </li>
          )
        })}
      </ul>
    </section>
  )
}

// ---------- Deliveries (queues and alarms) ----------

const dcol = columnHelper<QueueDelivery>()

function Deliveries({ query, testId }: { query: ReturnType<typeof q.queueDeliveries>; testId: string }) {
  const t = useT()
  const lang = useLang()
  const d = useQuery(query)
  const columns = React.useMemo(
    () => [
      dcol.accessor('at', {
        header: t.queues.deliveries.columns.at,
        cell: (c) => (
          <span className="whitespace-nowrap text-sm tabular-nums text-description" title={c.getValue()}>
            {fmtDateTime(lang, c.getValue())}
          </span>
        ),
      }),
      dcol.accessor('result', {
        header: t.queues.deliveries.columns.result,
        cell: (c) => {
          const tone = resultTone(c.getValue())
          return <Badge tone={tone === 'neutral' ? 'outline' : tone}>{t.queues.deliveries.results[c.getValue()] ?? c.getValue()}</Badge>
        },
      }),
      dcol.accessor('status', {
        header: t.queues.deliveries.columns.status,
        cell: (c) => <span className="font-mono text-sm tabular-nums text-title">{c.getValue() || '—'}</span>,
      }),
      dcol.accessor('duration_ms', {
        header: t.queues.deliveries.columns.duration,
        cell: (c) => <span className="block whitespace-nowrap text-right text-sm tabular-nums text-description">{fmtMs(c.getValue())}</span>,
      }),
      dcol.accessor('attempt', {
        header: t.queues.deliveries.columns.attempt,
        cell: (c) => <span className="whitespace-nowrap text-sm tabular-nums text-description">{t.queues.deliveries.attempt(c.getValue())}</span>,
      }),
      dcol.accessor('message_id', {
        header: t.queues.deliveries.columns.message,
        cell: (c) => (
          <span className="block truncate font-mono text-xs text-subtitle" title={c.getValue()}>
            {c.getValue()}
          </span>
        ),
      }),
      dcol.accessor('error', {
        header: t.queues.deliveries.columns.error,
        cell: (c) => (
          c.getValue() ? <details className="min-w-0 font-mono text-xs text-danger-fg">
            <summary className="cursor-pointer truncate" title={c.getValue()}>{c.getValue()}</summary>
            <p className="mt-2 whitespace-pre-wrap [overflow-wrap:anywhere]">{c.getValue()}</p>
          </details> : null
        ),
      }),
    ],
    [t, lang],
  )
  const [all, setAll] = React.useState(false)
  const items = d.data?.items ?? []
  const shown = all ? items : items.slice(0, SHORT)
  return (
    <Card data-testid={testId}>
      {d.isError ? (
        <DataError error={d.error} onRetry={() => d.refetch()} />
      ) : d.isPending ? (
        <TableSkeleton rows={5} />
      ) : items.length === 0 ? (
        <EmptyState icon={Send} title={t.queues.deliveries.empty} body={t.queues.deliveries.hint} />
      ) : (
        <>
          <DataTable
            columns={columns}
            data={shown}
            meta={{
              at: { className: 'w-0' },
              result: { className: 'w-0' },
              status: { className: 'w-0' },
              duration_ms: { hideOnMobile: true, className: 'w-0 text-right' },
              attempt: { hideOnMobile: true, className: 'w-0' },
              message_id: { hideOnMobile: true, className: 'max-w-0 w-1/3' },
              error: { className: 'max-w-0 w-1/3' },
            }}
          />
          <div className="flex min-h-11 flex-wrap items-center justify-between gap-2 border-t border-border-light py-2.5">
            <p className="font-desc text-xs text-description">{t.queues.deliveries.hint}</p>
            {items.length > SHORT && (
              <Button size="sm" variant="ghost" onClick={() => setAll((v) => !v)}>
                {all ? t.queues.deliveries.showLess : t.queues.deliveries.showAll(items.length)}
              </Button>
            )}
          </div>
        </>
      )}
    </Card>
  )
}

// ---------- Dead letters / failed alarms ----------

const lcol = columnHelper<DeadLetter>()

interface DeadCopy {
  empty: string
  emptyHint: string
  replayTitle: (n: number | 'all') => string
  replayBody: string
  replay: string
  replaySelected: (n: number) => string
}

function DeadList({
  ctx,
  testId,
  queryKey,
  fetchPage,
  replay,
  purge,
  message,
  onChanged,
  copy,
  showKey,
}: {
  ctx: QueueCtx
  testId: string
  queryKey: QueryKey
  fetchPage: (cursor?: string) => Promise<List<DeadLetter>>
  replay: (b: DlqSelection) => Promise<number>
  purge: (b: DlqSelection) => Promise<number>
  message: (id: string) => Promise<QueueMessage>
  onChanged: () => void
  copy: DeadCopy
  showKey?: boolean
}) {
  const t = useT()
  const lang = useLang()
  const { canWrite } = ctx
  const dlq = useInfiniteQuery({
    queryKey,
    queryFn: ({ pageParam }) => fetchPage(pageParam || undefined),
    initialPageParam: '',
    getNextPageParam: (last) => last.next || undefined,
    retry: false,
  })
  const items = React.useMemo(() => dlq.data?.pages.flatMap((p) => p.items) ?? [], [dlq.data])
  const [selected, setSelected] = React.useState<Set<string>>(new Set())
  const [confirm, setConfirm] = React.useState<{ op: 'replay' | 'purge'; all: boolean }>()
  const [viewing, setViewing] = React.useState<string>()
  // Selections that left the list do not count.
  const sel = React.useMemo(() => items.filter((x) => selected.has(x.id)).map((x) => x.id), [items, selected])
  const act = useMutation({
    mutationFn: async (v: { op: 'replay' | 'purge'; all: boolean }) => {
      const body: DlqSelection = v.all ? { all: true } : { ids: sel }
      return { op: v.op, n: await (v.op === 'replay' ? replay(body) : purge(body)) }
    },
    onSuccess: (r) => {
      toast(r.op === 'replay' ? t.queues.dlq.replayed(r.n) : t.queues.dlq.purged(r.n))
      setConfirm(undefined)
      setSelected(new Set())
      onChanged()
    },
    onError: (e) => {
      setConfirm(undefined)
      toastError(t, e)
    },
  })
  const allOn = items.length > 0 && sel.length === items.length
  const columns = React.useMemo(
    () => [
      ...(canWrite
        ? [
            lcol.display({
              id: 'select',
              header: () => (
                <Checkbox
                  aria-label={t.queues.dlq.selectAll}
                  checked={allOn}
                  onChange={(e) => setSelected(e.target.checked ? new Set(items.map((x) => x.id)) : new Set())}
                />
              ),
              cell: (c) => (
                <Checkbox
                  aria-label={t.queues.dlq.select(c.row.original.key ?? c.row.original.id)}
                  checked={selected.has(c.row.original.id)}
                  onClick={(e) => e.stopPropagation()}
                  onChange={(e) =>
                    setSelected((p) => {
                      const n = new Set(p)
                      if (e.target.checked) n.add(c.row.original.id)
                      else n.delete(c.row.original.id)
                      return n
                    })
                  }
                />
              ),
            }),
          ]
        : []),
      lcol.accessor('id', {
        header: showKey ? t.queues.alarms.columns.key : t.queues.dlq.columns.message,
        cell: (c) => (
          <div className="flex min-w-0 flex-col gap-0.5">
            {showKey && (
              <span className="truncate font-mono text-sm text-title" title={c.row.original.key}>
                {c.row.original.key}
              </span>
            )}
            <span className={cn('truncate font-mono text-xs', showKey ? 'text-description' : 'text-title')} title={c.getValue()}>
              {c.getValue()}
            </span>
          </div>
        ),
      }),
      lcol.display({
        id: 'why',
        header: t.queues.dlq.columns.why,
        cell: (c) => {
          const r = c.row.original
          const reason = r.reason ? ((t.queues.dlq.reasons as Record<string, string>)[r.reason] ?? r.reason) : ''
          return (
            <span className="flex min-w-0 flex-col gap-0.5">
              <span className="truncate font-mono text-xs text-danger-fg" title={r.last_error}>
                {[r.last_status ? t.queues.dlq.status(r.last_status) : '', r.last_error].filter(Boolean).join(' · ') || reason || '—'}
              </span>
              {reason && (r.last_status || r.last_error) ? <span className="truncate font-desc text-xs text-description">{reason}</span> : null}
            </span>
          )
        },
      }),
      lcol.accessor('attempts', {
        header: t.queues.dlq.columns.attempts,
        cell: (c) => <span className="block text-right text-sm tabular-nums text-description">{c.getValue()}</span>,
      }),
      lcol.accessor('dead_at', {
        header: t.queues.dlq.columns.deadAt,
        cell: (c) => (
          <span className="whitespace-nowrap text-sm text-description" title={fmtDateTime(lang, c.getValue())}>
            {relTime(lang, c.getValue())}
          </span>
        ),
      }),
      lcol.accessor('size', {
        header: t.queues.dlq.columns.size,
        cell: (c) => <span className="block whitespace-nowrap text-right text-sm tabular-nums text-description">{fmtBytes(c.getValue())}</span>,
      }),
      ...(canWrite
        ? [
            lcol.display({
              id: 'view',
              header: () => <span className="sr-only">{t.queues.message.body}</span>,
              cell: (c) => (
                <Button
                  size="icon-sm"
                  variant="ghost"
                  aria-label={t.queues.dlq.view(c.row.original.key ?? c.row.original.id)}
                  title={t.queues.message.body}
                  onClick={(e) => {
                    e.stopPropagation()
                    setViewing(c.row.original.id)
                  }}
                >
                  <Eye />
                </Button>
              ),
            }),
          ]
        : []),
    ],
    [t, lang, canWrite, selected, allOn, items, showKey],
  )
  const n = confirm ? (confirm.all ? 'all' : sel.length) : 0
  return (
    <Card data-testid={testId}>
      {canWrite && items.length > 0 && (
        <div className="flex flex-wrap items-center justify-end gap-2 border-b border-border-light py-2.5">
          <Button size="sm" onClick={() => setConfirm({ op: 'replay', all: sel.length === 0 })}>
            <RotateCcw />
            {sel.length ? copy.replaySelected(sel.length) : t.queues.dlq.replayAll}
          </Button>
          <Button size="sm" variant="danger-ghost" onClick={() => setConfirm({ op: 'purge', all: sel.length === 0 })}>
            <Trash2 />
            {sel.length ? t.queues.dlq.purgeSelected(sel.length) : t.queues.dlq.purgeAll}
          </Button>
        </div>
      )}
      {dlq.isError ? (
        <DataError error={dlq.error} onRetry={() => dlq.refetch()} />
      ) : dlq.isPending ? (
        <TableSkeleton rows={4} />
      ) : items.length === 0 ? (
        <EmptyState icon={Skull} title={copy.empty} body={copy.emptyHint} />
      ) : (
        <>
          <DataTable
            columns={columns}
            data={items}
            getRowId={(x) => x.id}
            onRowClick={canWrite ? (x) => setViewing(x.id) : undefined}
            meta={{
              select: { className: 'w-0' },
              id: { className: 'max-w-0 w-[45%]' },
              why: { className: 'max-w-0 w-[40%]' },
              attempts: { hideOnMobile: true, className: 'w-0 text-right' },
              dead_at: { hideOnMobile: true, className: 'w-0' },
              size: { hideOnMobile: true, className: 'w-0 text-right' },
              view: { className: 'w-0' },
            }}
          />
          {dlq.hasNextPage && (
            <div className="flex justify-center border-t border-border-light py-2.5">
              <Button size="sm" loading={dlq.isFetchingNextPage} onClick={() => dlq.fetchNextPage()}>
                {t.queues.dlq.loadMore}
              </Button>
            </div>
          )}
        </>
      )}
      <ConfirmDialog
        open={!!confirm}
        onOpenChange={(v) => !v && setConfirm(undefined)}
        title={confirm ? (confirm.op === 'replay' ? copy.replayTitle(n) : t.queues.dlq.purgeTitle(n)) : ''}
        body={confirm?.op === 'replay' ? copy.replayBody : t.queues.dlq.purgeBody}
        confirmLabel={confirm?.op === 'replay' ? copy.replay : t.queues.dlq.purge}
        danger={confirm?.op === 'purge'}
        loading={act.isPending}
        onConfirm={() => confirm && act.mutate(confirm)}
      />
      {viewing && <MessageDialog id={viewing} fetch={message} queryKey={[...queryKey, 'message', viewing]} onClose={() => setViewing(undefined)} />}
    </Card>
  )
}

/** One message or alarm with its body (members only). */
function MessageDialog({ id, fetch, queryKey, onClose }: { id: string; fetch: (id: string) => Promise<QueueMessage>; queryKey: QueryKey; onClose: () => void }) {
  const t = useT()
  const lang = useLang()
  const m = useQuery({ queryKey, queryFn: () => fetch(id), retry: false, staleTime: 0, gcTime: 0 })
  const M = t.queues.message
  const shown = m.data ? showBody(m.data.body, m.data.content_type) : undefined
  return (
    <Dialog open onOpenChange={(v) => !v && onClose()}>
      <DialogContent title={m.data?.key ?? M.title(id)} className="sm:max-w-[640px]">
        {m.isError ? (
          m.error instanceof ApiError && m.error.code === 'not_found' ? (
            <Callout>{M.gone}</Callout>
          ) : (
            <ErrorState error={m.error} onRetry={() => m.refetch()} />
          )
        ) : !m.data || !shown ? (
          <div className="flex flex-col gap-3">
            <Skeleton className="h-4 w-40" />
            <Skeleton className="h-40 w-full rounded-lg" />
          </div>
        ) : (
          <div className="flex flex-col gap-4" data-testid="queue-message">
            <dl className="grid grid-cols-2 gap-x-4 gap-y-2.5 sm:grid-cols-3">
              {m.data.state && (
                <Meta2 label={M.state}>
                  <Badge tone={m.data.state === 'dead' ? 'danger' : 'neutral'}>{(M.states as Record<string, string>)[m.data.state] ?? m.data.state}</Badge>
                </Meta2>
              )}
              <Meta2 label={M.attempts}>{m.data.attempts}</Meta2>
              {m.data.published_at && <Meta2 label={M.publishedAt}>{fmtDateTime(lang, m.data.published_at)}</Meta2>}
              {m.data.scheduled_time && <Meta2 label={M.scheduled}>{fmtDateTime(lang, m.data.scheduled_time)}</Meta2>}
              {m.data.dead_at && <Meta2 label={M.deadAt}>{fmtDateTime(lang, m.data.dead_at)}</Meta2>}
              {(m.data.last_status || m.data.last_error) && (
                <Meta2 label={M.last} wide>
                  <span className="font-mono text-xs text-danger-fg">{[m.data.last_status ? t.queues.dlq.status(m.data.last_status) : '', m.data.last_error].filter(Boolean).join(' · ')}</span>
                </Meta2>
              )}
              {m.data.key && (
                <Meta2 label={t.queues.alarms.columns.id} wide>
                  <span className="font-mono text-xs">{m.data.id}</span>
                </Meta2>
              )}
            </dl>
            <div className="flex min-w-0 flex-col gap-1.5">
              <div className="flex items-center justify-between gap-2">
                <span className="flex items-center gap-2 text-base font-medium text-title">
                  {M.body}
                  <Badge tone="outline">{M.kind[shown.kind]}</Badge>
                </span>
                <CopyButton value={shown.text} />
              </div>
              <CodeBlock code={shown.text} language={shown.kind === 'json' ? 'json' : 'text'} copy={false} wrap
                className="border border-border-light" preClassName="max-h-72 overflow-auto text-xs leading-5 [overflow-wrap:anywhere]" testId="message-body" />
            </div>
            <Callout>{M.secretNote}</Callout>
          </div>
        )}
      </DialogContent>
    </Dialog>
  )
}

function Meta2({ label, children, wide }: { label: string; children: React.ReactNode; wide?: boolean }) {
  return (
    <div className={cn('flex min-w-0 flex-col gap-0.5', wide && 'col-span-2 sm:col-span-3')}>
      <dt className="font-desc text-xs text-description">{label}</dt>
      <dd className="min-w-0 font-desc text-sm tabular-nums text-title">{children}</dd>
    </div>
  )
}

// ---------- Send a test message ----------

const SAMPLE = '{\n  "to": "lin@example.com",\n  "template": "welcome"\n}'

export function SendDialog({ ctx, name, onClose, onSent }: { ctx: QueueCtx; name: string; onClose: () => void; onSent: () => void }) {
  const t = useT()
  const S = t.queues.send
  const [ct, setCt] = React.useState<ContentType>('json')
  const [text, setText] = React.useState(SAMPLE)
  const [delay, setDelay] = React.useState('')
  const [error, setError] = React.useState<{ field: 'body' | 'delay' | 'form'; text: string }>()
  const send = useMutation({
    mutationFn: (body: Parameters<typeof api.sendQueueMessage>[4]) => api.sendQueueMessage(ctx.org, ctx.project, ctx.env.id, name, body, ctx.region),
    onSuccess: (r) => {
      toast(r.deduplicated ? S.deduplicated(r.id) : S.sent(r.id))
      onSent()
      onClose()
    },
    onError: (e) => setError({ field: 'form', text: errorText(t, e) }),
  })
  const submit = () => {
    const b = buildBody(ct, text)
    if (!b.ok) return setError({ field: 'body', text: S.errors[b.error] })
    const d = parseDelay(delay)
    if (!d.ok) return setError({ field: 'delay', text: S.errors.delay })
    setError(undefined)
    send.mutate({ body: b.body, ...(ct !== 'json' ? { content_type: ct } : {}), ...(d.seconds ? { delay_seconds: d.seconds } : {}) })
  }
  const err = (f: 'body' | 'delay') => (error?.field === f ? error.text : undefined)
  return (
    <Dialog open onOpenChange={(v) => !v && onClose()}>
      <DialogContent
        title={S.title(name)}
        className="sm:max-w-[600px]"
        footer={
          <>
            <Button onClick={onClose}>{t.common.cancel}</Button>
            <Button variant="primary" loading={send.isPending} onClick={submit}>
              <Send />
              {S.submit}
            </Button>
          </>
        }
      >
        <form
          className="flex flex-col gap-4"
          onSubmit={(e) => {
            e.preventDefault()
            submit()
          }}
        >
          <div className="flex flex-col gap-1.5">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <label htmlFor="q-send-body" className="text-base font-medium text-title">
                {S.body}
              </label>
              <Segmented<ContentType>
                size="sm"
                value={ct}
                onChange={(v) => {
                  setCt(v)
                  setError(undefined)
                }}
                options={[
                  { value: 'json', label: S.json },
                  { value: 'text', label: S.text },
                  { value: 'bytes', label: S.bytes },
                ]}
              />
            </div>
            <CodeEditor
              id="q-send-body"
              value={text}
              onChange={setText}
              language={ct === 'json' ? 'json' : 'plain'}
              minLines={7}
              maxLines={16}
              invalid={!!err('body')}
            />
            {err('body') ? (
              <p className="font-desc text-xs text-danger-fg" role="alert">
                {err('body')}
              </p>
            ) : (
              <p className="font-desc text-xs text-description">{ct === 'json' ? S.jsonHint : ct === 'text' ? S.textHint : S.bytesHint}</p>
            )}
          </div>
          <Field label={S.delay} htmlFor="q-send-delay" hint={S.delayHint} error={err('delay')} optional={t.common.optional}>
            <Input id="q-send-delay" value={delay} onChange={(e) => setDelay(e.target.value)} placeholder="30s" className="w-40 font-mono text-sm" autoComplete="off" aria-invalid={!!err('delay') || undefined} />
          </Field>
          {error?.field === 'form' && <Callout tone="danger">{error.text}</Callout>}
          <Callout>{t.queues.message.secretNote}</Callout>
        </form>
      </DialogContent>
    </Dialog>
  )
}

// ---------- Alarms ----------

export function AlarmsView({ ctx }: { ctx: QueueCtx }) {
  const t = useT()
  const qc = useQueryClient()
  const { org, project, env } = ctx
  const A = t.queues.alarms
  const key = qk.alarms(org, project, env.id)
  const page = useInfiniteQuery({
    queryKey: [...key, 'page'],
    queryFn: ({ pageParam }) => api.alarms(org, project, env.id, { cursor: pageParam || undefined, limit: PAGE }),
    initialPageParam: '',
    getNextPageParam: (last) => last.next || undefined,
    retry: false,
    refetchInterval: 10_000,
  })
  const first = page.data?.pages[0]
  const items = React.useMemo(() => page.data?.pages.flatMap((p) => p.items) ?? [], [page.data])
  const [tab, setTab] = React.useState<'pending' | 'failed' | 'deliveries'>('pending')
  const s = first?.stats ?? undefined
  const invalidate = () => void qc.invalidateQueries({ queryKey: key })
  if (page.isError) return <DataError error={page.error} onRetry={() => page.refetch()} />
  return (
    <section className="flex min-w-0 flex-col gap-3" aria-label={A.title} data-testid="alarms-view">
      {/* Pending and failed counts live on the tabs below; the panel holds where alarms go and how that went. */}
      <TargetCard ctx={ctx} target={first?.target} loading={page.isPending} onChanged={invalidate}
        health={s && <p data-testid="alarm-stats" className="flex shrink-0 items-center gap-3 whitespace-nowrap text-sm tabular-nums text-description">
          <span>{A.lastHour}</span>
          <span className="inline-flex items-center gap-1.5 text-subtitle"><Dot tone="ok" />{A.delivered(num(s.delivered_1h))}</span>
          <span className={cn('inline-flex items-center gap-1.5', s.failed_1h > 0 ? 'font-medium text-danger-fg' : 'text-subtitle')}><Dot tone={s.failed_1h > 0 ? 'danger' : 'neutral'} />{A.failedCount(num(s.failed_1h))}</span>
        </p>} />
      <Segmented aria-label={A.title} value={tab} onChange={setTab} className="self-start" options={(['pending', 'failed', 'deliveries'] as const).map((value) => ({ value, label: <>{A.tabs[value]}{value === 'pending' && s ? <TabCount>{s.delayed.toLocaleString()}</TabCount> : null}{value === 'failed' && s ? <TabCount>{s.dead.toLocaleString()}</TabCount> : null}</> }))} />
      {tab === 'pending' && (
        <PendingAlarms
          ctx={ctx}
          items={items}
          loading={page.isPending}
          unavailable={!!first && !first.stats}
          more={page.hasNextPage ? { loading: page.isFetchingNextPage, load: () => page.fetchNextPage() } : undefined}
          onChanged={invalidate}
        />
      )}
      {tab === 'failed' && (
        <DeadList
          ctx={ctx}
          testId="alarm-dead"
          showKey
          queryKey={[...key, 'dead']}
          fetchPage={(cursor) => api.alarmDead(org, project, env.id, { cursor, limit: PAGE })}
          replay={(b) => api.replayAlarms(org, project, env.id, b).then((r) => r.replayed)}
          purge={(b) => api.purgeAlarms(org, project, env.id, b).then((r) => r.purged)}
          message={(id) => api.alarmMessage(org, project, env.id, id)}
          onChanged={invalidate}
          copy={{ empty: A.failedEmpty, emptyHint: A.failedEmptyHint, replayTitle: A.replayTitle, replayBody: A.replayBody, replay: A.replay, replaySelected: A.replaySelected }}
        />
      )}
      {tab === 'deliveries' && <Deliveries query={q.alarmDeliveries(org, project, env.id)} testId="alarm-deliveries" />}
    </section>
  )
}

function TargetCard({ ctx, target, loading, health, onChanged }: { ctx: QueueCtx; target?: AlarmTarget | null; loading: boolean; health?: React.ReactNode; onChanged: () => void }) {
  const t = useT()
  const A = t.queues.alarms
  const [editing, setEditing] = React.useState(false)
  const [removing, setRemoving] = React.useState(false)
  const remove = useMutation({
    mutationFn: () => api.deleteAlarmTarget(ctx.org, ctx.project, ctx.env.id),
    onSuccess: () => {
      toast(A.targetRemoved)
      setRemoving(false)
      onChanged()
    },
    onError: (e) => {
      setRemoving(false)
      toastError(t, e)
    },
  })
  return (
    <section aria-label={A.targetTitle} data-testid="alarm-target" className="@container flex min-w-0 flex-col gap-3 rounded-lg bg-fill-weak px-4 py-3">
      <div className="flex min-w-0 flex-wrap items-center gap-x-4 gap-y-2">
        <div className="flex min-w-0 flex-1 basis-full items-center gap-2.5 @3xl:basis-auto" title={A.targetHint}>
          <Target aria-hidden className="size-4 shrink-0 text-description" />
          <span className="shrink-0 text-sm text-description">{A.targetTitle}</span>
          {loading ? <Skeleton className="h-5 w-48" />
            : target ? <span className="flex min-w-0 items-center gap-2 text-sm">
              <span className="truncate font-medium text-title">{target.consumer_service_name || target.consumer_service_id}</span>
              <code className="truncate rounded-xs bg-surface px-1.5 py-px font-mono text-xs text-subtitle">POST {target.path}</code>
              <span className="hidden shrink-0 text-description @md:inline">{A.timeoutShort(target.timeout_seconds)}</span>
            </span>
            : <span className="text-sm text-warning-fg">{A.setTarget}</span>}
        </div>
        {health}
        {ctx.canWrite && !loading && (target ? (
          <div className="ml-auto flex shrink-0 items-center gap-1">
            <Button size="sm" variant="ghost" onClick={() => setEditing(true)}><Pencil />{A.editTarget}</Button>
            <Button size="sm" variant="danger-ghost" onClick={() => setRemoving(true)}>{A.removeTarget}</Button>
          </div>
        ) : (
          <Button size="sm" variant="primary" onClick={() => setEditing(true)}><Plus />{A.setTarget}</Button>
        ))}
      </div>
      {!loading && !target && <p className="font-desc text-sm text-description">{A.noTarget}</p>}
      {editing && <TargetDialog ctx={ctx} target={target ?? undefined} onClose={() => setEditing(false)} onSaved={onChanged} />}
      <ConfirmDialog
        open={removing}
        onOpenChange={setRemoving}
        title={A.removeTitle}
        body={A.removeBody}
        confirmLabel={A.removeTarget}
        danger
        loading={remove.isPending}
        onConfirm={() => remove.mutate()}
      />
    </section>
  )
}

function TargetDialog({ ctx, target, onClose, onSaved }: { ctx: QueueCtx; target?: AlarmTarget; onClose: () => void; onSaved: () => void }) {
  const t = useT()
  const A = t.queues.alarms
  const F = t.queues.form
  const hasConsumers = useHasConsumers(ctx)
  const [svc, setSvc] = React.useState(target?.consumer_service_id ?? '')
  const [path, setPath] = React.useState(target?.path ?? '')
  const [timeout, setTimeoutS] = React.useState(String(target?.timeout_seconds ?? QUEUE_DEFAULTS.timeout_seconds))
  const [error, setError] = React.useState<{ field: 'svc' | 'path' | 'timeout' | 'form'; text: string }>()
  const save = useMutation({
    mutationFn: () => api.putAlarmTarget(ctx.org, ctx.project, ctx.env.id, { consumer_service_id: svc, path: path.trim(), timeout_seconds: Number(timeout) }),
    onSuccess: () => {
      toast(A.targetSaved)
      onSaved()
      onClose()
    },
    onError: (e) => setError({ field: 'form', text: errorText(t, e) }),
  })
  const submit = () => {
    if (!svc) return setError({ field: 'svc', text: F.errors.consumerRequired })
    if (!validPath(path)) return setError({ field: 'path', text: F.errors.pathFormat })
    if (intIn(timeout, ...QUEUE_LIMITS.timeout_seconds) === undefined) return setError({ field: 'timeout', text: F.errors.range(...QUEUE_LIMITS.timeout_seconds) })
    setError(undefined)
    save.mutate()
  }
  const err = (f: 'svc' | 'path' | 'timeout') => (error?.field === f ? error.text : undefined)
  return (
    <Dialog open onOpenChange={(v) => !v && onClose()}>
      <DialogContent
        title={A.targetDialog}
        description={A.targetHint}
        className="sm:max-w-[520px]"
        footer={
          <>
            <Button onClick={onClose}>{t.common.cancel}</Button>
            <Button variant="primary" loading={save.isPending} onClick={submit}>
              {t.common.save}
            </Button>
          </>
        }
      >
        <form
          className="flex flex-col gap-4"
          noValidate
          onSubmit={(e) => {
            e.preventDefault()
            submit()
          }}
        >
          <Field label={F.consumer} htmlFor="a-target-svc" hint={hasConsumers ? F.consumerHint : F.noServices} error={err('svc')}>
            <ServicePicker ctx={ctx} id="a-target-svc" value={svc} onChange={setSvc} invalid={!!err('svc')} />
          </Field>
          <Field label={F.path} htmlFor="a-target-path" hint={F.pathHint} error={err('path')}>
            <Input id="a-target-path" value={path} onChange={(e) => setPath(e.target.value)} placeholder="/alarms" className="font-mono text-sm" autoComplete="off" spellCheck={false} aria-invalid={!!err('path') || undefined} />
          </Field>
          <Field label={A.timeout} htmlFor="a-target-timeout" hint={A.timeoutHint} error={err('timeout')}>
            <Input id="a-target-timeout" inputMode="numeric" value={timeout} onChange={(e) => setTimeoutS(e.target.value)} className="w-32 tabular-nums" aria-invalid={!!err('timeout') || undefined} />
          </Field>
          {error?.field === 'form' && <Callout tone="danger">{error.text}</Callout>}
          <button type="submit" hidden />
        </form>
      </DialogContent>
    </Dialog>
  )
}

const pcol = columnHelper<PendingAlarm>()

function PendingAlarms({
  ctx,
  items,
  loading,
  unavailable,
  more,
  onChanged,
}: {
  ctx: QueueCtx
  items: PendingAlarm[]
  loading: boolean
  unavailable: boolean
  more?: { loading: boolean; load: () => void }
  onChanged: () => void
}) {
  const t = useT()
  const lang = useLang()
  const A = t.queues.alarms
  const [cancelling, setCancelling] = React.useState<string>()
  const cancel = useMutation({
    mutationFn: (key: string) => api.cancelAlarm(ctx.org, ctx.project, ctx.env.id, key),
    onSuccess: () => {
      toast(A.cancelled)
      setCancelling(undefined)
      onChanged()
    },
    onError: (e) => {
      setCancelling(undefined)
      // Fired or cancelled meanwhile: the list catches up.
      if (e instanceof ApiError && e.code === 'not_found') onChanged()
      toastError(t, e)
    },
  })
  const columns = React.useMemo(
    () => [
      pcol.accessor('key', {
        header: A.columns.key,
        cell: (c) => (
          <span className="block truncate font-mono text-sm text-title" title={c.getValue()}>
            {c.getValue()}
          </span>
        ),
      }),
      pcol.accessor('scheduled_time', {
        header: A.columns.at,
        cell: (c) => (
          <span className="flex flex-col whitespace-nowrap">
            <span className="whitespace-nowrap text-sm tabular-nums text-title">{fmtDateTime(lang, c.getValue())}</span>
            <span className="font-desc text-xs text-description">{relTime(lang, c.getValue())}</span>
          </span>
        ),
      }),
      pcol.accessor('id', {
        header: A.columns.id,
        cell: (c) => <span className="font-mono text-xs text-description">{c.getValue()}</span>,
      }),
      ...(ctx.canWrite
        ? [
            pcol.display({
              id: 'cancel',
              header: () => <span className="sr-only">{A.cancel}</span>,
              cell: (c) => (
                <Button size="icon-sm" variant="danger-ghost" aria-label={A.cancelLabel(c.row.original.key)} title={A.cancel} onClick={() => setCancelling(c.row.original.key)}>
                  <X />
                </Button>
              ),
            }),
          ]
        : []),
    ],
    [A, lang, ctx.canWrite],
  )
  return (
    <Card data-testid="alarm-pending">
      {unavailable ? (
        <div className="py-3">
          <Callout>{t.queues.unavailable}</Callout>
        </div>
      ) : loading ? (
        <TableSkeleton rows={3} />
      ) : items.length === 0 ? (
        <EmptyState icon={AlarmClock} title={A.empty} body={<span className="[overflow-wrap:anywhere]">{A.emptyHint}</span>} />
      ) : (
        <>
          <DataTable
            columns={columns}
            data={items}
            getRowId={(x) => x.key}
            meta={{ key: { className: 'max-w-0 w-1/2' }, scheduled_time: { className: 'w-0' }, id: { hideOnMobile: true }, cancel: { className: 'w-0' } }}
          />
          {more && (
            <div className="flex justify-center border-t border-border-light py-2.5">
              <Button size="sm" loading={more.loading} onClick={more.load}>
                {A.loadMore}
              </Button>
            </div>
          )}
        </>
      )}
      <Dialog open={!!cancelling} onOpenChange={(v) => !v && setCancelling(undefined)}>
        <DialogContent
          title={cancelling ? A.cancelTitle(cancelling) : ''}
          description={A.cancelBody}
          className="sm:max-w-md"
          footer={
            <>
              <Button onClick={() => setCancelling(undefined)}>{A.keep}</Button>
              <Button variant="danger" loading={cancel.isPending} onClick={() => cancelling && cancel.mutate(cancelling)} autoFocus>
                {A.cancelAction}
              </Button>
            </>
          }
        />
      </Dialog>
    </Card>
  )
}

/** Alarms are off: say so, and where to turn them on. */
export function AlarmsOff({ org, project }: { org: string; project: string }) {
  const t = useT()
  return (
    <Callout
      action={
        <Button size="sm" variant="outline" asChild>
          <Link to="/o/$org/projects/$project/settings/capabilities" params={{ org, project }}>
            <Settings2 />
            {t.queues.openSettings}
          </Link>
        </Button>
      }
    >
      <span data-testid="alarms-off">{t.queues.alarms.off}</span>
    </Callout>
  )
}

// ---------- Usage ----------

function SnippetBox({ topics, value, onTopic, snippets }: { topics: { value: string; label: string }[]; value: string; onTopic: (v: string) => void; snippets: Snippet[] }) {
  const [lang, setLang] = React.useState<Record<string, string>>({})
  const snippet = snippets.find((s) => s.id === lang[value]) ?? snippets[0]!
  return (
    <>
      <div className="min-w-0 overflow-x-auto scrollbar-none">
        <Segmented size="sm" value={value} onChange={onTopic} options={topics} />
      </div>
      <CodeBlock
        code={snippet.code}
        language={snippet.lang}
        testId="queue-snippet"
        preClassName="max-h-[28rem] overflow-y-auto"
        tabs={
          <Segmented
            size="sm"
            value={snippet.id}
            onChange={(v) => setLang((p) => ({ ...p, [value]: v }))}
            options={snippets.map((s) => ({ value: s.id, label: s.label }))}
            className="border-transparent bg-transparent"
          />
        }
      />
    </>
  )
}

function Vars() {
  return (
    <div className="flex flex-wrap gap-1.5">
      {['BERTH_CONFIG_URL', 'BERTH_CONFIG_TOKEN', 'BERTH_SIGNING_SECRET'].map((v) => (
        <code key={v} className="rounded-xs bg-fill-weak px-1.5 py-0.5 font-mono text-xs text-title">
          {v}
        </code>
      ))}
    </div>
  )
}

function SignatureNote() {
  const t = useT()
  return (
    <p className="flex items-start gap-2 font-desc text-sm text-description">
      <ShieldCheck className="mt-0.5 size-4 shrink-0" aria-hidden />
      <span className="min-w-0 [overflow-wrap:anywhere]">{t.queues.usage.signature}</span>
    </p>
  )
}

function Semantics({ points }: { points: readonly string[] }) {
  const t = useT()
  return (
    <section aria-label={t.queues.semantics.title} className="rounded-lg bg-fill-weak p-3.5" data-testid="queue-semantics">
      <h4 className="text-base font-medium text-title">{t.queues.semantics.title}</h4>
      <ul className="mt-1.5 flex list-disc flex-col gap-1 pl-5 font-desc text-sm text-subtitle marker:text-helper">
        {points.map((p) => (
          <li key={p}>{p}</li>
        ))}
      </ul>
    </section>
  )
}

/** Snippets for sending, consuming (push or pull) and the delivery guarantees; `mode` narrows them. */
export function QueueUsage({ queue, mode, path }: { queue: string; mode?: QueueMode; path?: string }) {
  const t = useT()
  const all = React.useMemo(() => queueSnippets(queue, path), [queue, path])
  const topics = (['publish', ...(mode !== 'pull' ? ['consume'] : []), ...(mode !== 'push' ? ['pull'] : [])] as const).map((k) => ({
    value: k as string,
    label: t.queues.usage.topics[k as 'publish' | 'consume' | 'pull'],
  }))
  const [topic, setTopic] = React.useState('publish')
  const cur = (topics.some((x) => x.value === topic) ? topic : 'publish') as keyof typeof all
  return (
    <Card data-testid="queue-usage">
      <CardHeader className={SEC_HEAD} icon={<Send />} title={t.queues.usage.title} description={t.queues.usage.body} />
      <CardBody className={`${SEC_BODY} flex flex-col gap-3`}>
        <Vars />
        <SnippetBox topics={topics} value={cur} onTopic={setTopic} snippets={all[cur]} />
        {cur === 'consume' && <SignatureNote />}
        <Semantics points={t.queues.semantics.points} />
      </CardBody>
    </Card>
  )
}

/** The Cloudflare Queues REST API on this panel (any client) and on the node (apps in Berth). */
export function CloudflareUsage({ org, project, queue }: { org: string; project: string; queue: string }) {
  const t = useT()
  const C = t.queues.cf
  const origin = typeof window === 'undefined' ? '' : window.location.origin
  const snippets = React.useMemo(() => cloudflareSnippets(origin, project, queue), [origin, project, queue])
  const [id, setId] = React.useState('sdk')
  const snippet = snippets.find((s) => s.id === id) ?? snippets[0]!
  const base = `${origin}/client/v4`
  return (
    <Card data-testid="queue-cf-usage">
      <CardHeader className={SEC_HEAD} icon={<Cloud />} title={C.title} description={C.body} />
      <CardBody className={`${SEC_BODY} flex flex-col gap-3`}>
        <div className="grid gap-3 sm:grid-cols-2">
          <div className="rounded-lg bg-fill-weak p-3.5">
            <div className="text-base font-medium text-title">{C.panel}</div>
            <p className="mt-1 font-desc text-sm text-description [overflow-wrap:anywhere]">{C.panelBody(base)}</p>
            <Button size="sm" variant="outline" className="mt-2" asChild>
              <Link to="/o/$org/projects/$project/settings/api-tokens" params={{ org, project }}>
                <KeyRound />
                {C.tokens}
              </Link>
            </Button>
          </div>
          <div className="rounded-lg bg-fill-weak p-3.5">
            <div className="text-base font-medium text-title">{C.local}</div>
            <p className="mt-1 font-desc text-sm text-description [overflow-wrap:anywhere]">{C.localBody}</p>
          </div>
        </div>
        <div className="flex min-w-0 flex-wrap items-center gap-2 font-desc text-sm text-description">
          <span>{C.account}</span>
          <code className="rounded-xs bg-fill-weak px-1.5 py-0.5 font-mono text-xs text-title" data-testid="queue-cf-account">
            {project}
          </code>
          <CopyButton value={project} label={t.common.copy} />
        </div>
        <CodeBlock
          code={snippet.code}
          language={snippet.lang}
          testId="queue-cf-snippet"
          preClassName="max-h-[28rem] overflow-y-auto"
          tabs={
            <Segmented
              size="sm"
              value={snippet.id}
              onChange={setId}
              options={snippets.map((s) => ({ value: s.id, label: s.label }))}
              className="border-transparent bg-transparent"
            />
          }
        />
        <p className="font-desc text-sm text-description">{C.encoding}</p>
      </CardBody>
    </Card>
  )
}

export function AlarmUsage({ path }: { path?: string }) {
  const t = useT()
  const all = React.useMemo(() => alarmSnippets(path), [path])
  const [topic, setTopic] = React.useState<'set' | 'receive'>('set')
  return (
    <Card data-testid="alarm-usage">
      <CardHeader className={SEC_HEAD} icon={<AlarmClock />} title={t.queues.usage.title} description={t.queues.usage.body} />
      <CardBody className={`${SEC_BODY} flex flex-col gap-3`}>
        <Vars />
        <SnippetBox
          topics={[
            { value: 'set', label: t.queues.usage.topics.set },
            { value: 'receive', label: t.queues.usage.topics.receive },
          ]}
          value={topic}
          onTopic={(v) => setTopic(v as 'set' | 'receive')}
          snippets={all[topic]}
        />
        {topic === 'receive' && <SignatureNote />}
        <Semantics points={t.queues.semantics.alarmPoints} />
      </CardBody>
    </Card>
  )
}

