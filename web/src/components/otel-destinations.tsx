import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useMutation, useQueries, useQuery, useQueryClient } from '@tanstack/react-query'
import { Activity, ArrowUpRight, HardDrive, KeyRound, Pencil, Plus, Send, Trash2, X } from 'lucide-react'
import { errorText, fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { useOTelText } from '@/i18n/otel'
import { ApiError } from '@/lib/api'
import { drainField, newRowKey } from '@/lib/log-drains'
import {
  ALL_OTEL_SIGNALS,
  EMPTY_OTEL_PROVIDER_AUTH,
  MAX_OTEL_DEST_HEADERS,
  OTEL_PROVIDER_PRESETS,
  detectOTelProvider,
  getOTelProviderPreset,
  otelAPI,
  otelDestBodyWithPreset,
  otelDestCurrentError,
  otelDestFormFrom,
  otelDestHealth,
  otelDestOriginChanged,
  otelDestRowsNeedingValue,
  validTraceUrlTemplate,
  type OTelDestForm,
  type OTelDestProtocol,
  type OTelDestTargetType,
  type OTelDestination,
  type OTelDestinationTestResult,
  type OTelOrgStorage,
  type OTelProviderAuthFieldKey,
  type OTelProviderAuthValues,
  type OTelProviderId,
} from '@/lib/otel'
import { q, qk } from '@/lib/queries'
import type { OTelSignal, Project, ServiceWithStatus } from '@/lib/types'
import { cn, fmtBytes } from '@/lib/utils'
import { Dot, ErrorState, RowStat, Segmented } from './common'
import { ConfirmDialog } from './confirm'
import { SEC_BODY, SEC_HEAD } from './project-settings'
import { toastError } from './toast-error'
import { can, useOrgRole } from './shell'
import { Badge, Chip } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardBody, CardHeader } from './ui/card'
import { Dialog, DialogContent } from './ui/dialog'
import { Callout, EmptyState, Skeleton, toast } from './ui/feedback'
import { Checkbox, Field, Input, NativeSelect, Radio } from './ui/input'
import { Switch } from './ui/menu'

export function OTelDestinations({
  org,
  projectId,
  projectName: scopedProjectName,
}: {
  org: string
  projectId?: string
  projectName?: string
}) {
  const T = useT()
  const ot = useOTelText()
  const t = ot.destinations
  const d = T.logDrains
  const role = useOrgRole(org)
  const owner = can(role, 'owner')
  const member = can(role, 'member')
  const qc = useQueryClient()

  // gcTime: 0 keeps destination metadata fresh without caching sensitive configuration longer than mounted.
  const list = useQuery({
    queryKey: qk.otelDestinations(org),
    queryFn: () => otelAPI.destinations(org),
    enabled: member,
    gcTime: 0,
  })
  const projects = useQuery({ ...q.projects(org), enabled: member })
  const [editing, setEditing] = React.useState<OTelDestination | 'new' | null>(null)
  const [removing, setRemoving] = React.useState<OTelDestination | null>(null)

  const remove = useMutation({
    mutationFn: (id: string) => otelAPI.deleteDestination(org, id),
    onSuccess: () => {
      setRemoving(null)
      void qc.invalidateQueries({ queryKey: qk.otelDestinations(org) })
      toast(t.deleted)
    },
    onError: (e) => toastError(T, e),
  })

  const test = useMutation({
    mutationFn: (id: string) => otelAPI.testDestination(org, id),
    onSuccess: (r: OTelDestinationTestResult) => {
      void qc.invalidateQueries({ queryKey: qk.otelDestinations(org) })
      if (r.ok) {
        toast(t.testOk)
      } else {
        const cls = r.error_class ? (d.errorClass[r.error_class] ?? d.unknownError(r.error_class)) : ''
        const detail = [cls, r.status_code ? d.httpStatus(r.status_code) : ''].filter(Boolean).join(' · ')
        toast(t.testFailed(detail || 'error'), 'danger')
      }
    },
    onError: (e) => toastError(T, e),
  })

  if (!member) return null

  const allItems = list.data?.items ?? []
  const items = projectId
    ? allItems.filter((dest) => dest.project_ids.length === 0 || dest.project_ids.includes(projectId))
    : allItems
  const storage = list.data?.storage
  const projectName = new Map((projects.data?.items ?? []).map((p) => [p.id, p.name]))
  const testing = test.isPending ? test.variables : undefined
  const isProjectView = !!projectId

  return (
    <section
      className={cn('flex min-w-0 flex-col gap-5', !isProjectView && 'border-t border-border-light pt-8')}
      data-testid="otel-destinations-section"
    >
      {/* Org OTel built-in storage usage bar (shown in org settings) */}
      {!isProjectView && storage && <OrgStorageCard storage={storage} />}

      {/* OTel export destinations */}
      <Card>
        <CardHeader
          className={SEC_HEAD}
          icon={isProjectView ? undefined : <Activity />}
          title={isProjectView ? undefined : t.title}
          description={isProjectView ? t.projectDescription(scopedProjectName) : t.description}
          actions={
            <div className="flex flex-wrap items-center gap-2">
              {isProjectView && (
                <Button size="sm" variant="outline" asChild>
                  <Link to="/o/$org/settings/log-drains" params={{ org }}>
                    {t.manageOrgTargets}
                    <ArrowUpRight />
                  </Link>
                </Button>
              )}
              {owner && items.length > 0 && (
                <Button size="sm" variant="primary" onClick={() => setEditing('new')}>
                  <Plus />
                  {t.add}
                </Button>
              )}
            </div>
          }
        />
        <CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
          {list.isPending ? (
            <div className="flex flex-col gap-2">
              <Skeleton className="h-14 w-full" />
              <Skeleton className="h-14 w-full" />
            </div>
          ) : list.isError ? (
            <ErrorState error={list.error} onRetry={() => void list.refetch()} />
          ) : items.length === 0 ? (
            <EmptyState
              icon={Activity}
              title={t.emptyTitle}
              body={isProjectView ? t.projectEmptyBody : t.emptyBody}
              action={
                owner ? (
                  <Button variant="primary" onClick={() => setEditing('new')}>
                    <Plus />
                    {t.add}
                  </Button>
                ) : undefined
              }
            />
          ) : (
            <ul className="flex min-w-0 flex-col divide-y divide-border-light">
              {items.map((dest) => (
                <DestinationRow
                  key={dest.id}
                  dest={dest}
                  owner={owner}
                  projectId={projectId}
                  projectName={projectName}
                  testing={testing === dest.id}
                  busy={testing !== undefined}
                  onTest={() => test.mutate(dest.id)}
                  onEdit={() => setEditing(dest)}
                  onRemove={() => setRemoving(dest)}
                />
              ))}
            </ul>
          )}
        </CardBody>
      </Card>

      {editing && (
        <DestinationDialog
          key={typeof editing === 'string' ? `${editing}:${projectId ?? 'org'}` : editing.id}
          org={org}
          dest={editing === 'new' ? undefined : editing}
          defaultProjectId={projectId}
          projects={projects.data?.items ?? []}
          onDone={() => setEditing(null)}
        />
      )}

      {removing && (
        <ConfirmDialog
          open
          danger
          title={t.removeTitle}
          confirmLabel={d.remove}
          body={
            <>
              {t.removeBody}
              <span className="mt-2 block font-medium text-title">{removing.name}</span>
            </>
          }
          loading={remove.isPending}
          onOpenChange={(open) => !open && setRemoving(null)}
          onConfirm={() => remove.mutate(removing.id)}
        />
      )}
    </section>
  )
}

function OrgStorageCard({ storage }: { storage: OTelOrgStorage }) {
  const lang = useLang()
  const t = useOTelText().destinations
  const max = Math.max(1, storage.max_bytes)
  const pct = Math.min(100, Math.round((storage.total_bytes / max) * 1000) / 10)
  return (
    <Card data-testid="otel-org-storage-card">
      <CardHeader
        className={SEC_HEAD}
        icon={<HardDrive />}
        title={t.storageTitle}
        actions={
          <span className="font-desc text-sm font-medium tabular-nums text-title">
            {t.storageUsed(fmtBytes(storage.total_bytes), fmtBytes(storage.max_bytes))}
          </span>
        }
      />
      <CardBody className={`${SEC_BODY} flex flex-col gap-2.5`}>
        <div
          className="h-2 overflow-hidden rounded-full bg-fill"
          role="progressbar"
          aria-label={t.storageTitle}
          aria-valuemin={0}
          aria-valuemax={100}
          aria-valuenow={pct}
        >
          <div
            className={cn(
              'h-full rounded-full transition-[width]',
              pct >= 90 ? 'bg-danger' : pct >= 75 ? 'bg-warning' : 'bg-primary',
            )}
            style={{ width: `${Math.max(pct, storage.total_bytes > 0 ? 1 : 0)}%` }}
          />
        </div>
        <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-1 font-desc text-xs text-description">
          <span className="flex flex-wrap items-center gap-x-3 gap-y-1">
            <span>{t.storageBreakdown(fmtBytes(storage.traces_bytes), fmtBytes(storage.metrics_bytes))}</span>
            {(storage.warm_bytes !== undefined || storage.warm_retention_days !== undefined) && (
              <span>{t.storageWarm(fmtBytes(storage.warm_bytes ?? 0), storage.warm_retention_days)}</span>
            )}
          </span>
          <span className="flex flex-wrap items-center gap-x-3 gap-y-1 tabular-nums">
            <span>{t.storageTraces(storage.trace_count)}</span>
            <span>{t.storageRetention(storage.retention_days)}</span>
            {storage.oldest_trace_at && <span>{t.storageOldest(relTime(lang, storage.oldest_trace_at))}</span>}
          </span>
        </div>
      </CardBody>
    </Card>
  )
}

function DestinationRow({
  dest: x,
  owner,
  projectId,
  projectName,
  testing,
  busy,
  onTest,
  onEdit,
  onRemove,
}: {
  dest: OTelDestination
  owner: boolean
  projectId?: string
  projectName: Map<string, string>
  testing: boolean
  busy: boolean
  onTest: () => void
  onEdit: () => void
  onRemove: () => void
}) {
  const T = useT()
  const d = T.logDrains
  const t = useOTelText().destinations
  const lang = useLang()
  const health = otelDestHealth(x)
  const errCls = otelDestCurrentError(x)
  const st = x.status
  const validTs = (iso?: string) => !!iso && Date.parse(iso) > 0
  const at = health === 'ok' ? st.last_success_at : health === 'failing' ? st.last_error_at : undefined
  const detail = [errCls && (d.errorClass[errCls] ?? d.unknownError(errCls)), validTs(at) && relTime(lang, at)].filter(Boolean).join(' · ')
  const times = [
    validTs(st.last_success_at) && `${d.lastSuccess} ${fmtDateTime(lang, st.last_success_at)}`,
    validTs(st.last_error_at) && `${d.lastError} ${fmtDateTime(lang, st.last_error_at)}`,
  ].filter(Boolean)
  const scope =
    x.project_ids.length === 0
      ? projectId
        ? t.scopeOrgShared
        : ''
      : projectId && x.project_ids.length === 1 && x.project_ids[0] === projectId
        ? t.scopeThisProject
        : x.project_ids.length <= 2
          ? x.project_ids.map((id) => projectName.get(id) ?? id).join(', ')
          : d.scopeSome(x.project_ids.length)
  const targetLabel =
    x.target_type === 'service'
      ? `service:${x.target_service_id ?? ''}${x.target_port ? `:${x.target_port}` : ''}`
      : (x.endpoint ?? '')
  const count = (n: number, warn?: boolean) => (n === 0 ? 'text-description' : warn ? 'text-warning-fg' : undefined)

  return (
    <li className="flex min-w-0 items-center gap-4 py-4 first:pt-0 last:pb-0" data-testid="otel-destination">
      <div className="min-w-0 flex-1">
        <div className="flex flex-wrap items-center gap-2">
          <h3 className="truncate text-base font-medium text-title">{x.name}</h3>
          {x.signals.map((sig) => (
            <Badge key={sig} tone="outline">
              {sig}
            </Badge>
          ))}
          {x.target_type === 'service' && <Chip>{t.targets.service}</Chip>}
          {projectId && (
            <Chip>
              {x.project_ids.length === 0
                ? t.scopeOrgShared
                : x.project_ids.length === 1 && x.project_ids[0] === projectId
                  ? t.scopeThisProject
                  : d.scopeSome(x.project_ids.length)}
            </Chip>
          )}
        </div>
        <p className="mt-1 flex min-w-0 items-center gap-1.5 text-sm" title={times.join('\n') || undefined}>
          <Dot tone={health === 'ok' ? 'ok' : health === 'failing' ? 'danger' : 'neutral'} />
          <span className="shrink-0 text-body">{d.health[health]}</span>
          {detail && <span className="min-w-0 truncate text-description">{detail}</span>}
        </p>
        <p className="mt-1 flex min-w-0 items-baseline gap-1.5 text-xs text-description">
          <span className="shrink-0">{[t.protocols[x.protocol] ?? x.protocol, scope].filter(Boolean).join(' · ')}</span>
          <code className="min-w-0 truncate font-mono" title={targetLabel}>
            {targetLabel}
          </code>
        </p>
      </div>
      <dl className="hidden shrink-0 gap-5 sm:flex">
        <RowStat label={t.tracesSent} valueClassName={count(st.traces_sent)}>
          {st.traces_sent.toLocaleString()}
        </RowStat>
        <RowStat label={t.metricsSent} valueClassName={count(st.metrics_sent)}>
          {st.metrics_sent.toLocaleString()}
        </RowStat>
        <RowStat label={t.failed} valueClassName={count(st.failed, true)}>
          {st.failed.toLocaleString()}
        </RowStat>
        <RowStat label={t.dropped} valueClassName={count(st.dropped, true)}>
          {st.dropped.toLocaleString()}
        </RowStat>
      </dl>
      {owner && (
        <div className="flex shrink-0 gap-0.5">
          <Button
            size="icon-sm"
            variant="ghost"
            aria-label={`${d.test} ${x.name}`}
            title={d.test}
            loading={testing}
            disabled={!x.enabled || (busy && !testing)}
            onClick={onTest}
          >
            <Send />
          </Button>
          <Button size="icon-sm" variant="ghost" aria-label={`${d.edit} ${x.name}`} title={d.edit} onClick={onEdit}>
            <Pencil />
          </Button>
          <Button size="icon-sm" variant="danger-ghost" aria-label={`${d.remove} ${x.name}`} title={d.remove} onClick={onRemove}>
            <Trash2 />
          </Button>
        </div>
      )}
    </li>
  )
}

type DestErrors = {
  form?: string
  name?: string
  protocol?: string
  endpoint?: string
  target_service_id?: string
  target_port?: string
  trace_url_template?: string
  headers?: string
  project_ids?: string
  auth: Partial<Record<OTelProviderAuthFieldKey, string>>
  header: Record<number, { name?: string; value?: string }>
}

const PRESET_DEFAULT_NAMES = new Set(OTEL_PROVIDER_PRESETS.map((p) => p.defaultName).filter(Boolean))

function DestinationDialog({
  org,
  dest,
  defaultProjectId,
  projects,
  onDone,
}: {
  org: string
  dest?: OTelDestination
  defaultProjectId?: string
  projects: Project[]
  onDone: () => void
}) {
  const T = useT()
  const d = T.logDrains
  const ot = useOTelText()
  const t = ot.destinations
  const qc = useQueryClient()

  // Sensitive header values & provider credentials stay strictly inside temporary component state and reset when closed.
  const [form, setForm] = React.useState<OTelDestForm>(() => otelDestFormFrom(dest, defaultProjectId))
  const [provider, setProvider] = React.useState<OTelProviderId>(() => (dest ? detectOTelProvider(dest) : 'custom'))
  const [auth, setAuth] = React.useState<OTelProviderAuthValues>(() => ({ ...EMPTY_OTEL_PROVIDER_AUTH }))
  const [errors, setErrors] = React.useState<DestErrors>({ auth: {}, header: {} })
  const scopeTouched = React.useRef(false)
  const lastSubmitMeta = React.useRef<{ managedCount: number; extraIndices: number[] }>({ managedCount: 0, extraIndices: [] })

  const set = (patch: Partial<OTelDestForm>) => setForm((f) => ({ ...f, ...patch }))
  const setAuthField = (patch: Partial<OTelProviderAuthValues>) => setAuth((a) => ({ ...a, ...patch }))
  const setHeader = (i: number, patch: Partial<OTelDestForm['headers'][number]>) =>
    setForm((f) => ({ ...f, headers: f.headers.map((h, j) => (j === i ? { ...h, ...patch } : h)) }))

  // Clear temporary credential inputs on close.
  const close = React.useCallback(() => {
    setForm(otelDestFormFrom(undefined))
    setAuth({ ...EMPTY_OTEL_PROVIDER_AUTH })
    onDone()
  }, [onDone])

  const activeProvider: OTelProviderId = form.targetType === 'external' ? provider : 'custom'
  const preset = getOTelProviderPreset(activeProvider)
  const managedSet = React.useMemo(() => new Set(preset.managedHeaders), [preset])

  // Switch provider preset: clear any typed credentials from another vendor, prefill endpoint/name,
  // and guide default project scope (per-project for Dataset/Source-bound vendors like Axiom & Better Stack).
  const selectProvider = (nextId: OTelProviderId) => {
    if (nextId === provider) return
    const prevPreset = getOTelProviderPreset(provider)
    const nextPreset = getOTelProviderPreset(nextId)
    setProvider(nextId)
    setAuth({ ...EMPTY_OTEL_PROVIDER_AUTH })
    setErrors((prev) => ({ ...prev, auth: {}, endpoint: undefined, headers: undefined, project_ids: undefined }))
    setForm((f) => {
      const nextPatch: Partial<OTelDestForm> = {}
      if (nextId !== 'custom') {
        nextPatch.protocol = nextPreset.defaultProtocol
        nextPatch.endpoint = nextPreset.defaultEndpoint
        if (!f.name.trim() || PRESET_DEFAULT_NAMES.has(f.name.trim())) {
          nextPatch.name = nextPreset.defaultName
        }
      } else if (!dest) {
        const prevUrls = new Set([prevPreset.defaultEndpoint, ...(prevPreset.regions?.map((r) => r.endpoint) ?? [])])
        if (prevUrls.has(f.endpoint.trim())) nextPatch.endpoint = ''
        if (PRESET_DEFAULT_NAMES.has(f.name.trim())) nextPatch.name = ''
      }
      if (!dest && !defaultProjectId && !scopeTouched.current) {
        if (nextPreset.defaultScope === 'project') {
          nextPatch.allProjects = false
          if (f.projectIds.length === 0 && projects.length === 1) {
            nextPatch.projectIds = [projects[0]!.id]
          }
        } else {
          nextPatch.allProjects = true
          nextPatch.projectIds = []
        }
      }
      return { ...f, ...nextPatch }
    })
  }

  // Load candidate org services only when targeting an in-Berth service.
  const svcQueries = useQueries({
    queries:
      form.targetType === 'service'
        ? projects.map((p) => ({ ...q.services(org, p.id), enabled: true }))
        : [],
  })
  const candidateServices = React.useMemo(() => {
    const out: { project: string; service: ServiceWithStatus }[] = []
    svcQueries.forEach((res, idx) => {
      const pName = projects[idx]?.name ?? ''
      for (const s of res.data?.items ?? []) {
        if (s.source.type !== 'database') out.push({ project: pName, service: s })
      }
    })
    return out
  }, [svcQueries, projects])

  const ids = React.useId()
  const reentry = otelDestOriginChanged(dest, form)

  const save = useMutation({
    mutationFn: (body: ReturnType<typeof otelDestBodyWithPreset>['body']) =>
      dest ? otelAPI.updateDestination(org, dest.id, body) : otelAPI.createDestination(org, body),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.otelDestinations(org) })
      toast(dest ? t.saved : t.created)
      close()
    },
    onError: (e) => {
      if (!(e instanceof ApiError) || (e.code !== 'invalid' && e.code !== 'conflict')) {
        setErrors({ auth: {}, header: {}, form: errorText(T, e) })
        return
      }
      const msg = e.message || errorText(T, e)
      if (e.field === 'trace_url_template' || e.field === 'target_service_id' || e.field === 'target_port') {
        setErrors({ auth: {}, header: {}, [e.field]: msg, form: d.formError })
        return
      }
      const target = e.code === 'conflict' ? ({ kind: 'name' } as const) : drainField(e.field)
      if (target.kind === 'header') {
        const { managedCount, extraIndices } = lastSubmitMeta.current
        if (target.index < managedCount) {
          setErrors({ auth: {}, header: {}, headers: msg, form: d.formError })
        } else {
          const origIdx = extraIndices[target.index - managedCount] ?? target.index
          setErrors({ auth: {}, header: { [origIdx]: { [target.part]: msg } }, form: d.formError })
        }
      } else if (target.kind === 'other') {
        setErrors({ auth: {}, header: {}, form: errorText(T, e) })
      } else {
        setErrors({ auth: {}, header: {}, [target.kind]: msg, form: d.formError })
      }
    },
  })

  function submit(e: React.FormEvent) {
    e.preventDefault()
    const next: DestErrors = { auth: {}, header: {} }
    const built = otelDestBodyWithPreset(form, activeProvider, auth, dest)
    for (const [k, code] of Object.entries(built.authErrors)) {
      if (code) next.auth[k as OTelProviderAuthFieldKey] = t.providerErrors[code]
    }
    for (const i of otelDestRowsNeedingValue(dest, form)) {
      if (activeProvider !== 'custom' && managedSet.has(form.headers[i]?.name.trim().toLowerCase() ?? '')) continue
      next.header[i] = { value: t.reenter }
    }
    if (!form.allProjects && form.projectIds.length === 0) next.project_ids = d.pickProjects
    if (form.traceUrlTemplate.trim() && !validTraceUrlTemplate(form.traceUrlTemplate)) {
      next.trace_url_template = t.traceUrlInvalid
    }
    if (
      Object.keys(next.auth).length ||
      Object.keys(next.header).length ||
      next.project_ids ||
      next.trace_url_template
    ) {
      setErrors({ ...next, form: d.formError })
      return
    }
    setErrors({ auth: {}, header: {} })
    const extraIndices = form.headers
      .map((h, i) => ({ h, i }))
      .filter(({ h }) => activeProvider === 'custom' || !managedSet.has(h.name.trim().toLowerCase()))
      .map(({ i }) => i)
    lastSubmitMeta.current = { managedCount: built.managedCount, extraIndices }
    save.mutate(built.body)
  }

  const toggleSignal = (sig: OTelSignal, checked: boolean) => {
    const next = checked ? Array.from(new Set([...form.signals, sig])) : form.signals.filter((x) => x !== sig)
    if (next.length > 0) set({ signals: next })
  }

  const visibleHeaderRows = form.headers
    .map((h, i) => ({ h, i }))
    .filter(({ h }) => activeProvider === 'custom' || !managedSet.has(h.name.trim().toLowerCase()))

  const savedLast4 = (lowerHeader: string) =>
    form.headers.find((h) => h.saved && h.name.trim().toLowerCase() === lowerHeader)?.saved?.last4

  const providerMeta = t.providerMeta[activeProvider]
  const matchedRegion = preset.regions?.find((r) => r.endpoint === form.endpoint.trim())?.id ?? '__custom__'
  const savedAuthTokenLast4 =
    activeProvider === 'grafana' || activeProvider === 'axiom' || activeProvider === 'betterstack'
      ? savedLast4('authorization')
      : activeProvider === 'datadog'
        ? savedLast4('dd-api-key')
        : activeProvider === 'honeycomb'
          ? savedLast4('x-honeycomb-team')
          : activeProvider === 'newrelic'
            ? savedLast4('api-key')
            : activeProvider === 'signoz'
              ? savedLast4('signoz-ingestion-key')
              : undefined
  const savedDatasetLast4 =
    activeProvider === 'axiom'
      ? savedLast4('x-axiom-dataset')
      : activeProvider === 'honeycomb'
        ? savedLast4('x-honeycomb-dataset')
        : undefined
  const hasSavedManaged = (activeProvider !== 'custom' && preset.managedHeaders.some((n) => form.headers.some((h) => h.saved && h.name.trim().toLowerCase() === n)))

  return (
    <Dialog open onOpenChange={(open) => !open && !save.isPending && close()}>
      <DialogContent
        title={dest ? t.editTitle : t.newTitle}
        className="sm:max-w-2xl"
        dismissible={!save.isPending}
        footer={
          <>
            <Button type="button" onClick={close} disabled={save.isPending}>
              {T.common.cancel}
            </Button>
            <Button type="submit" form={`${ids}-form`} variant="primary" loading={save.isPending}>
              {T.common.save}
            </Button>
          </>
        }
      >
        <form id={`${ids}-form`} className="flex min-w-0 flex-col gap-4" onSubmit={submit} noValidate>
          {errors.form && <Callout tone="danger">{errors.form}</Callout>}

          <div className="flex flex-wrap items-start gap-x-6 gap-y-4">
            <Field label={t.targetType}>
              <Segmented<OTelDestTargetType>
                aria-label={t.targetType}
                className="self-start"
                value={form.targetType}
                onChange={(targetType) => {
                  set({ targetType })
                  if (targetType === 'service') {
                    setProvider('custom')
                    setAuth({ ...EMPTY_OTEL_PROVIDER_AUTH })
                  }
                }}
                options={[
                  { value: 'external', label: t.targets.external },
                  { value: 'service', label: t.targets.service },
                ]}
              />
            </Field>
            <Field label={t.protocol} error={errors.protocol}>
              <Segmented<OTelDestProtocol>
                aria-label={t.protocol}
                className="self-start"
                value={form.protocol}
                onChange={(protocol) => set({ protocol })}
                options={[
                  { value: 'http', label: t.protocols.http },
                  { value: 'grpc', label: t.protocols.grpc },
                ]}
              />
            </Field>
          </div>

          {form.targetType === 'external' && (
            <fieldset className="flex min-w-0 flex-col gap-2" data-testid="otel-provider-picker">
              <legend className="text-sm font-medium text-title">{t.providerLabel}</legend>
              <p className="font-desc text-xs text-description">{t.providerHint}</p>
              <div role="radiogroup" aria-label={t.providerLabel} className="grid grid-cols-2 gap-2 sm:grid-cols-4">
                {OTEL_PROVIDER_PRESETS.map((p) => {
                  const on = activeProvider === p.id
                  const label = p.brand ?? t.providerCustom
                  const desc = t.providerMeta[p.id].desc
                  return (
                    <button
                      key={p.id}
                      type="button"
                      role="radio"
                      aria-checked={on}
                      data-testid={`otel-provider-${p.id}`}
                      onClick={() => selectProvider(p.id)}
                      className={cn(
                        'flex min-w-0 flex-col items-start gap-0.5 rounded-lg border border-border-light bg-surface-medium px-3 py-2 text-left transition-colors hover:bg-fill-weak',
                        on && 'border-primary bg-fill-weak shadow-[inset_0_0_0_1px_var(--primary)]',
                      )}
                    >
                      <span className="w-full truncate text-sm font-medium text-title">{label}</span>
                      <span className="w-full truncate font-desc text-[11px] text-description">{desc}</span>
                    </button>
                  )
                })}
              </div>
            </fieldset>
          )}

          <Field label={d.name} htmlFor={`${ids}-name`} error={errors.name}>
            <Input
              id={`${ids}-name`}
              required
              maxLength={64}
              autoComplete="off"
              placeholder={activeProvider !== 'custom' ? preset.defaultName : undefined}
              value={form.name}
              aria-invalid={!!errors.name || undefined}
              onChange={(e) => set({ name: e.target.value })}
            />
          </Field>

          {/* Project scope (placed prominently above vendor auth/dataset so per-project vs org-wide routing is explicit) */}
          <fieldset className="flex min-w-0 flex-col gap-2" data-testid="otel-dest-scope">
            <legend className="text-sm font-medium text-title">{d.scope}</legend>
            {activeProvider !== 'custom' && (
              <p className="font-desc text-xs text-description">
                {preset.defaultScope === 'project' || (activeProvider === 'honeycomb' && !!auth.dataset.trim())
                  ? t.scopeHintProject
                  : t.scopeHintOrg}
              </p>
            )}
            <div className="flex flex-wrap gap-x-6 gap-y-2">
              <label className="flex cursor-pointer items-start gap-2 text-sm text-body">
                <Radio
                  name={`${ids}-scope`}
                  className="mt-0.5"
                  checked={form.allProjects}
                  onChange={() => {
                    scopeTouched.current = true
                    set({ allProjects: true })
                  }}
                />
                {d.scopeAllOption}
              </label>
              <label className="flex cursor-pointer items-start gap-2 text-sm text-body">
                <Radio
                  name={`${ids}-scope`}
                  className="mt-0.5"
                  checked={!form.allProjects}
                  onChange={() => {
                    scopeTouched.current = true
                    set({ allProjects: false })
                  }}
                />
                {d.scopeSomeOption}
              </label>
            </div>
            {!form.allProjects && (
              <div className="mt-0.5 flex min-w-0 flex-wrap gap-x-5 gap-y-1.5 rounded-lg bg-fill-weak px-3 py-2.5">
                {projects.length === 0 ? (
                  <p className="font-desc text-sm text-description">{d.noProjects}</p>
                ) : (
                  projects.map((p) => (
                    <label key={p.id} className="flex min-w-0 cursor-pointer items-center gap-2 text-sm text-body">
                      <Checkbox
                        checked={form.projectIds.includes(p.id)}
                        onChange={(e) => {
                          scopeTouched.current = true
                          set({
                            projectIds: e.target.checked
                              ? [...form.projectIds, p.id]
                              : form.projectIds.filter((x) => x !== p.id),
                          })
                        }}
                      />
                      <span className="min-w-0 truncate">{p.name}</span>
                    </label>
                  ))
                )}
              </div>
            )}
            {errors.project_ids && (
              <p role="alert" className="font-desc text-xs text-danger-fg">
                {errors.project_ids}
              </p>
            )}
          </fieldset>

          {form.targetType === 'external' ? (
            <>
              {activeProvider !== 'custom' && (
                <div
                  className="flex min-w-0 flex-col gap-3 rounded-lg bg-fill-weak p-3.5"
                  data-testid="otel-provider-auth"
                >
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div className="flex items-center gap-1.5 text-sm font-medium text-title">
                      <KeyRound className="size-3.5 text-subtitle" />
                      <span>{t.providerAuthTitle(preset.brand ?? t.providerCustom)}</span>
                    </div>
                    <div className="flex flex-wrap items-center gap-1.5">
                      <span className="font-desc text-[11px] text-description">{t.providerAutoHeaders}:</span>
                      {preset.headerPreview.map((hdr) => (
                        <Chip key={hdr} className="font-mono text-[11px]">
                          {hdr}
                        </Chip>
                      ))}
                    </div>
                  </div>

                  {reentry && hasSavedManaged && <Callout tone="warn">{t.reenter}</Callout>}

                  {preset.regions && preset.regions.length > 0 && (
                    <Field label={t.providerRegion} htmlFor={`${ids}-region`}>
                      <NativeSelect
                        id={`${ids}-region`}
                        value={matchedRegion}
                        onChange={(e) => {
                          const reg = preset.regions?.find((r) => r.id === e.target.value)
                          if (reg) set({ endpoint: reg.endpoint })
                        }}
                      >
                        {preset.regions.map((r) => (
                          <option key={r.id} value={r.id}>
                            {r.label}
                          </option>
                        ))}
                        {matchedRegion === '__custom__' && (
                          <option value="__custom__">{t.providerRegionCustom}</option>
                        )}
                      </NativeSelect>
                    </Field>
                  )}

                  <div className={cn('grid gap-3', preset.fields.length > 1 ? 'sm:grid-cols-2' : 'grid-cols-1')}>
                    {preset.fields.includes('instanceId') && 'instanceIdLabel' in providerMeta && (
                      <Field
                        label={providerMeta.instanceIdLabel}
                        htmlFor={`${ids}-auth-instance`}
                        hint={savedAuthTokenLast4 && !reentry ? t.providerKeepSaved(savedAuthTokenLast4) : undefined}
                        error={errors.auth.instanceId}
                      >
                        <Input
                          id={`${ids}-auth-instance`}
                          inputSize="md"
                          autoComplete="off"
                          spellCheck={false}
                          className="font-mono"
                          placeholder={providerMeta.instanceIdPlaceholder}
                          value={auth.instanceId}
                          aria-invalid={!!errors.auth.instanceId || undefined}
                          onChange={(e) => setAuthField({ instanceId: e.target.value })}
                        />
                      </Field>
                    )}

                    {preset.fields.includes('token') && 'tokenLabel' in providerMeta && (
                      <Field
                        label={providerMeta.tokenLabel}
                        htmlFor={`${ids}-auth-token`}
                        hint={
                          !preset.fields.includes('instanceId') && savedAuthTokenLast4 && !reentry
                            ? t.providerKeepSaved(savedAuthTokenLast4)
                            : undefined
                        }
                        error={errors.auth.token}
                      >
                        <Input
                          id={`${ids}-auth-token`}
                          inputSize="md"
                          type="password"
                          autoComplete="new-password"
                          spellCheck={false}
                          className="font-mono"
                          placeholder={
                            savedAuthTokenLast4 && !reentry
                              ? `••••${savedAuthTokenLast4}`
                              : providerMeta.tokenPlaceholder
                          }
                          value={auth.token}
                          aria-invalid={!!errors.auth.token || undefined}
                          onChange={(e) => setAuthField({ token: e.target.value })}
                        />
                      </Field>
                    )}

                    {preset.fields.includes('dataset') && 'datasetLabel' in providerMeta && (
                      <Field
                        label={providerMeta.datasetLabel}
                        htmlFor={`${ids}-auth-dataset`}
                        hint={savedDatasetLast4 && !reentry ? t.providerKeepSaved(savedDatasetLast4) : undefined}
                        error={errors.auth.dataset}
                      >
                        <Input
                          id={`${ids}-auth-dataset`}
                          inputSize="md"
                          autoComplete="off"
                          spellCheck={false}
                          className="font-mono"
                          placeholder={
                            savedDatasetLast4 && !reentry
                              ? `••••${savedDatasetLast4}`
                              : providerMeta.datasetPlaceholder
                          }
                          value={auth.dataset}
                          aria-invalid={!!errors.auth.dataset || undefined}
                          onChange={(e) => setAuthField({ dataset: e.target.value })}
                        />
                      </Field>
                    )}
                  </div>
                </div>
              )}

              <Field
                label={t.endpoint}
                htmlFor={`${ids}-endpoint`}
                hint={'endpointHint' in providerMeta ? providerMeta.endpointHint : t.endpointHint}
                error={errors.endpoint}
              >
                <Input
                  id={`${ids}-endpoint`}
                  type="url"
                  inputMode="url"
                  required
                  autoComplete="off"
                  spellCheck={false}
                  className="font-mono"
                  placeholder={
                    form.protocol === 'grpc'
                      ? 'https://otlp.example.com:4317'
                      : preset.endpointPlaceholder
                  }
                  value={form.endpoint}
                  aria-invalid={!!errors.endpoint || undefined}
                  onChange={(e) => set({ endpoint: e.target.value })}
                />
              </Field>
            </>
          ) : (
            <div className="grid gap-4 sm:grid-cols-2">
              <Field label={t.targetService} hint={t.targetServiceHint} htmlFor={`${ids}-target-svc`} error={errors.target_service_id}>
                <NativeSelect
                  id={`${ids}-target-svc`}
                  value={form.targetServiceId}
                  aria-invalid={!!errors.target_service_id || undefined}
                  onChange={(e) => set({ targetServiceId: e.target.value })}
                >
                  <option value="">{candidateServices.length ? '—' : t.noServices}</option>
                  {candidateServices.map(({ project, service }) => (
                    <option key={service.id} value={service.id}>
                      {project} / {service.name}
                    </option>
                  ))}
                </NativeSelect>
              </Field>
              <Field label={t.targetPort} hint={t.targetPortHint} htmlFor={`${ids}-target-port`} error={errors.target_port}>
                <Input
                  id={`${ids}-target-port`}
                  type="number"
                  min={1}
                  max={65535}
                  placeholder={form.protocol === 'grpc' ? '4317' : '4318'}
                  value={form.targetPort}
                  aria-invalid={!!errors.target_port || undefined}
                  onChange={(e) => set({ targetPort: e.target.value })}
                />
              </Field>
            </div>
          )}

          {/* Signals */}
          <fieldset className="flex flex-col gap-2">
            <legend className="text-sm font-medium text-title">{t.signals}</legend>
            <div className="flex flex-wrap gap-4">
              {ALL_OTEL_SIGNALS.map((sig) => {
                const checked = form.signals.includes(sig)
                return (
                  <label key={sig} className="flex cursor-pointer items-center gap-2 text-sm text-body">
                    <Checkbox
                      checked={checked}
                      disabled={checked && form.signals.length === 1}
                      onChange={(e) => toggleSignal(sig, e.target.checked)}
                    />
                    <span>{ot.signals[sig]}</span>
                  </label>
                )
              })}
            </div>
          </fieldset>

          {/* Write-only headers (full list for custom/service; extra non-managed headers for vendor presets) */}
          <fieldset className="flex min-w-0 flex-col gap-2">
            <legend className="text-sm font-medium text-title">
              {activeProvider !== 'custom' ? t.providerExtraHeaders : t.headers}
            </legend>
            <p className="font-desc text-xs text-description">
              {activeProvider !== 'custom' ? t.providerExtraHeadersHint : t.headersHint}
            </p>
            {reentry && visibleHeaderRows.some(({ h }) => h.saved) && <Callout tone="warn">{t.reenter}</Callout>}
            {errors.headers && (
              <p role="alert" className="font-desc text-xs text-danger-fg">
                {errors.headers}
              </p>
            )}
            {visibleHeaderRows.map(({ h, i }, visIdx) => {
              const err = errors.header[i]
              const editingValue = !h.saved || h.replacing
              return (
                <div
                  key={h.key}
                  role="group"
                  aria-label={d.headerRow(visIdx + 1)}
                  className="grid min-w-0 grid-cols-[1fr_auto] gap-2 sm:grid-cols-[minmax(0,2fr)_minmax(0,3fr)_auto]"
                >
                  <div className="flex min-w-0 flex-col gap-1">
                    <Input
                      inputSize="md"
                      aria-label={`${d.headerName} ${visIdx + 1}`}
                      placeholder="Authorization"
                      className="font-mono"
                      autoComplete="off"
                      spellCheck={false}
                      maxLength={128}
                      value={h.name}
                      readOnly={!!h.saved}
                      aria-invalid={!!err?.name || undefined}
                      onChange={(e) => setHeader(i, { name: e.target.value })}
                    />
                    {err?.name && (
                      <p role="alert" className="font-desc text-xs text-danger-fg">
                        {err.name}
                      </p>
                    )}
                  </div>
                  <Button
                    type="button"
                    size="icon"
                    variant="danger-ghost"
                    className="sm:order-last"
                    aria-label={d.removeHeader(visIdx + 1)}
                    title={d.removeHeader(visIdx + 1)}
                    onClick={() => setForm((f) => ({ ...f, headers: f.headers.filter((_, j) => j !== i) }))}
                  >
                    <X />
                  </Button>
                  <div className="col-span-2 flex min-w-0 flex-col gap-1 sm:col-span-1">
                    {editingValue ? (
                      <div className="flex min-w-0 gap-2">
                        <Input
                          inputSize="md"
                          type="password"
                          autoComplete="new-password"
                          aria-label={`${d.headerValue} ${visIdx + 1}`}
                          placeholder={d.headerValue}
                          maxLength={4096}
                          value={h.value}
                          aria-invalid={!!err?.value || undefined}
                          onChange={(e) => setHeader(i, { value: e.target.value })}
                        />
                        {h.saved && (
                          <Button type="button" size="md" variant="ghost" onClick={() => setHeader(i, { replacing: false, value: '' })}>
                            {d.keep}
                          </Button>
                        )}
                      </div>
                    ) : (
                      <div className="flex min-h-9 min-w-0 flex-wrap items-center gap-2">
                        <span className="min-w-0 truncate font-mono text-sm text-description">
                          {h.saved?.last4 ? `••••${h.saved.last4}` : '••••••••'}
                        </span>
                        <Button type="button" size="sm" onClick={() => setHeader(i, { replacing: true })}>
                          {d.replace}
                        </Button>
                      </div>
                    )}
                    {err?.value && (
                      <p role="alert" className="font-desc text-xs text-danger-fg">
                        {err.value}
                      </p>
                    )}
                  </div>
                </div>
              )
            })}
            {visibleHeaderRows.length + preset.managedHeaders.length < MAX_OTEL_DEST_HEADERS && (
              <Button
                type="button"
                size="sm"
                variant="outline"
                className="self-start"
                onClick={() =>
                  setForm((f) => ({
                    ...f,
                    headers: [...f.headers, { key: newRowKey(), name: '', value: '', replacing: false }],
                  }))
                }
              >
                <Plus />
                {d.addHeader}
              </Button>
            )}
          </fieldset>

          <Field
            label={t.traceUrlTemplate}
            htmlFor={`${ids}-trace-url`}
            hint={t.traceUrlHint}
            error={errors.trace_url_template}
          >
            <Input
              id={`${ids}-trace-url`}
              type="url"
              className="font-mono"
              placeholder="https://app.axiom.co/traces/{trace_id}"
              value={form.traceUrlTemplate}
              aria-invalid={!!errors.trace_url_template || undefined}
              onChange={(e) => set({ traceUrlTemplate: e.target.value })}
            />
          </Field>

          <label className="flex cursor-pointer items-start justify-between gap-4">
            <span className="min-w-0">
              <span className="block text-sm font-medium text-title">{t.includePreviews}</span>
              <span className="block font-desc text-xs text-description">{t.includePreviewsHint}</span>
            </span>
            <Switch
              checked={form.includePreviews}
              onCheckedChange={(v) => set({ includePreviews: v })}
              aria-label={t.includePreviews}
            />
          </label>
          <label className="flex cursor-pointer items-start justify-between gap-4">
            <span className="min-w-0">
              <span className="block text-sm font-medium text-title">{d.enabled}</span>
              <span className="block font-desc text-xs text-description">{d.enabledHint}</span>
            </span>
            <Switch checked={form.enabled} onCheckedChange={(v) => set({ enabled: v })} aria-label={d.enabled} />
          </label>
        </form>
      </DialogContent>
    </Dialog>
  )
}
