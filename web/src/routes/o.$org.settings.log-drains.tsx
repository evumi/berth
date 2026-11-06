import * as React from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Plus, Send, Trash2, Waypoints, X } from 'lucide-react'
import { ApiError, api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { LogDrain, LogDrainProtocol, LogDrainTestResult, Project } from '@/lib/types'
import {
  type DrainForm,
  MAX_DRAIN_HEADERS,
  currentError,
  drainBody,
  drainField,
  drainHealth,
  formFromDrain,
  newRowKey,
  originChanged,
  rowsNeedingValue,
} from '@/lib/log-drains'
import { errorText, relTime, useLang, useT } from '@/i18n'
import { can, toastError, useOrgRole } from '@/components/shell'
import { ErrorState, Segmented } from '@/components/common'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { ConfirmDialog } from '@/components/confirm'
import { Button } from '@/components/ui/button'
import { Badge } from '@/components/ui/badge'
import { Checkbox, Field, Input, Radio } from '@/components/ui/input'
import { Switch } from '@/components/ui/menu'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Callout, EmptyState, toast } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/settings/log-drains')({ component: LogDrains })

type Messages = ReturnType<typeof useT>

function errorClassText(t: Messages, cls: string) {
  return t.logDrains.errorClass[cls] ?? t.logDrains.unknownError(cls)
}

function LogDrains() {
  const { org } = Route.useParams()
  const t = useT()
  const d = t.logDrains
  const role = useOrgRole(org)
  const owner = can(role, 'owner')
  const member = can(role, 'member')
  const qc = useQueryClient()
  const list = useQuery({ queryKey: qk.logDrains(org), queryFn: () => api.logDrains(org), enabled: member })
  const projects = useQuery({ ...q.projects(org), enabled: member })
  const [editing, setEditing] = React.useState<LogDrain | 'new' | null>(null)
  const [removing, setRemoving] = React.useState<LogDrain | null>(null)
  const remove = useMutation({
    mutationFn: (id: string) => api.deleteLogDrain(org, id),
    onSuccess: () => {
      setRemoving(null)
      void qc.invalidateQueries({ queryKey: qk.logDrains(org) })
      toast(d.deleted)
    },
    onError: (e) => toastError(t, e),
  })
  if (!member) return <Callout>{d.viewerOnly}</Callout>
  if (list.isPending) return <SettingsSkeleton variant="list" />
  const items = list.data?.items ?? []
  const projectName = new Map((projects.data?.items ?? []).map((p) => [p.id, p.name]))
  return (
    <section className="flex min-w-0 flex-col gap-5 rounded-lg bg-surface-medium p-4 shadow-xs sm:p-6">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0 flex-1 basis-64">
          <h2 className="text-2xl font-medium text-title">{d.title}</h2>
          <p className="mt-1 font-desc text-base text-description">{d.subtitle}</p>
        </div>
        {owner && items.length > 0 && (
          <Button variant="primary" onClick={() => setEditing('new')}>
            <Plus />
            {d.add}
          </Button>
        )}
      </div>
      {!owner && <Callout>{d.ownerOnly}</Callout>}
      {list.isError ? (
        <ErrorState error={list.error} onRetry={() => void list.refetch()} />
      ) : items.length === 0 ? (
        <EmptyState
          icon={Waypoints}
          title={d.emptyTitle}
          body={d.emptyBody}
          action={
            owner ? (
              <Button variant="primary" onClick={() => setEditing('new')}>
                <Plus />
                {d.add}
              </Button>
            ) : undefined
          }
        />
      ) : (
        <ul className="flex min-w-0 flex-col">
          {items.map((drain) => (
            <DrainRow
              key={drain.id}
              org={org}
              drain={drain}
              owner={owner}
              projectName={projectName}
              onEdit={() => setEditing(drain)}
              onRemove={() => setRemoving(drain)}
            />
          ))}
        </ul>
      )}
      {editing && (
        <DrainDialog
          key={typeof editing === 'string' ? editing : editing.id}
          org={org}
          drain={editing === 'new' ? undefined : editing}
          projects={projects.data?.items ?? []}
          onDone={() => setEditing(null)}
        />
      )}
      {removing && (
        <ConfirmDialog
          open
          danger
          title={d.removeTitle}
          confirmLabel={d.remove}
          body={
            <>
              {d.removeBody}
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

function DrainRow({
  org,
  drain,
  owner,
  projectName,
  onEdit,
  onRemove,
}: {
  org: string
  drain: LogDrain
  owner: boolean
  projectName: Map<string, string>
  onEdit: () => void
  onRemove: () => void
}) {
  const t = useT()
  const d = t.logDrains
  const lang = useLang()
  const qc = useQueryClient()
  const [result, setResult] = React.useState<LogDrainTestResult | null>(null)
  const test = useMutation({
    mutationFn: () => api.testLogDrain(org, drain.id),
    onMutate: () => setResult(null),
    onSuccess: (r) => {
      setResult(r)
      void qc.invalidateQueries({ queryKey: qk.logDrains(org) })
    },
    onError: (e) => toastError(t, e),
  })
  const health = drainHealth(drain)
  const error = currentError(drain)
  const st = drain.status
  const scope =
    drain.project_ids.length === 0
      ? d.scopeAll
      : drain.project_ids.length <= 2
        ? drain.project_ids.map((id) => projectName.get(id) ?? id).join(', ')
        : d.scopeSome(drain.project_ids.length)
  const tone = health === 'ok' ? 'ok' : health === 'failing' ? 'danger' : 'neutral'
  return (
    <li className="flex min-w-0 flex-col gap-3 border-b border-border-light py-4 first:pt-0 last:border-b-0 last:pb-0">
      <div className="flex min-w-0 flex-wrap items-start justify-between gap-3">
        <div className="min-w-0 flex-1 basis-64">
          <div className="flex min-w-0 flex-wrap items-center gap-2">
            <h3 className="min-w-0 truncate text-lg font-medium text-title">{drain.name}</h3>
            <Badge tone={tone}>{d.health[health]}</Badge>
            <Badge tone="outline">{d.protocols[drain.protocol] ?? drain.protocol}</Badge>
          </div>
          <p className="mt-1 font-mono text-sm text-description [overflow-wrap:anywhere]" title={d.endpoint}>
            {drain.endpoint}
          </p>
          <p className="mt-1 font-desc text-sm text-description">
            {d.scope}: {scope}
            {drain.include_build_logs ? ` · ${d.withBuildLogs}` : ''}
            {drain.headers.length > 0 ? ` · ${drain.headers.map((h) => h.name).join(', ')}` : ''}
          </p>
        </div>
        {owner && (
          <div className="flex flex-wrap gap-2">
            <Button size="sm" onClick={() => test.mutate()} loading={test.isPending} disabled={!drain.enabled}>
              <Send />
              {d.test}
            </Button>
            <Button size="sm" onClick={onEdit}>
              {d.edit}
            </Button>
            <Button size="icon-sm" variant="danger-ghost" onClick={onRemove} aria-label={`${d.remove} ${drain.name}`} title={d.remove}>
              <Trash2 />
            </Button>
          </div>
        )}
      </div>
      <dl className="grid min-w-0 grid-cols-2 gap-x-4 gap-y-2 font-desc text-sm sm:grid-cols-3 lg:grid-cols-6" title={d.countersHint}>
        <Stat label={d.lastSuccess} value={st.last_success_at ? relTime(lang, st.last_success_at) : d.never} title={st.last_success_at} />
        <Stat label={d.lastError} value={st.last_error_at ? relTime(lang, st.last_error_at) : d.never} title={st.last_error_at} />
        <Stat label={d.sent} value={st.sent.toLocaleString()} />
        <Stat label={d.dropped} value={st.dropped.toLocaleString()} warn={st.dropped > 0} />
        <Stat label={d.failed} value={st.failed.toLocaleString()} warn={st.failed > 0} />
        <Stat label={d.queued} value={st.queued.toLocaleString()} />
      </dl>
      {error && <Callout tone="danger">{errorClassText(t, error)}</Callout>}
      {result && (
        <div role="status">
          {result.ok ? (
            <Callout tone="ok">{d.testOk}</Callout>
          ) : (
            <Callout tone="danger">
              {d.testFailed(
                [errorClassText(t, result.error_class), result.status_code ? d.httpStatus(result.status_code) : ''].filter(Boolean).join(' · '),
              )}
            </Callout>
          )}
        </div>
      )}
    </li>
  )
}

function Stat({ label, value, title, warn }: { label: string; value: string; title?: string; warn?: boolean }) {
  return (
    <div className="min-w-0">
      <dt className="text-description">{label}</dt>
      <dd className={warn ? 'tabular-nums text-warning-fg' : 'tabular-nums text-title'} title={title}>
        {value}
      </dd>
    </div>
  )
}

type Errors = {
  form?: string
  name?: string
  protocol?: string
  endpoint?: string
  headers?: string
  project_ids?: string
  header: Record<number, { name?: string; value?: string }>
}

function DrainDialog({ org, drain, projects, onDone }: { org: string; drain?: LogDrain; projects: Project[]; onDone: () => void }) {
  const t = useT()
  const d = t.logDrains
  const qc = useQueryClient()
  const [form, setForm] = React.useState<DrainForm>(() => formFromDrain(drain))
  const [errors, setErrors] = React.useState<Errors>({ header: {} })
  const set = (patch: Partial<DrainForm>) => setForm((f) => ({ ...f, ...patch }))
  const setHeader = (i: number, patch: Partial<DrainForm['headers'][number]>) =>
    setForm((f) => ({ ...f, headers: f.headers.map((h, j) => (j === i ? { ...h, ...patch } : h)) }))
  const ids = React.useId()
  const reentry = originChanged(drain, form)

  const save = useMutation({
    mutationFn: () => (drain ? api.updateLogDrain(org, drain.id, drainBody(form)) : api.createLogDrain(org, drainBody(form))),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.logDrains(org) })
      toast(drain ? d.saved : d.created)
      onDone()
    },
    onError: (e) => {
      if (!(e instanceof ApiError) || (e.code !== 'invalid' && e.code !== 'conflict')) {
        setErrors({ header: {}, form: errorText(t, e) })
        return
      }
      const msg = e.message || errorText(t, e)
      // A duplicate name answers 409 without a field.
      const target = e.code === 'conflict' ? ({ kind: 'name' } as const) : drainField(e.field)
      if (target.kind === 'header') setErrors({ header: { [target.index]: { [target.part]: msg } }, form: d.formError })
      else if (target.kind === 'other') setErrors({ header: {}, form: errorText(t, e) })
      else setErrors({ header: {}, [target.kind]: msg, form: d.formError })
    },
  })

  function submit(e: React.FormEvent) {
    e.preventDefault()
    const next: Errors = { header: {} }
    for (const i of rowsNeedingValue(drain, form)) next.header[i] = { value: d.reenter }
    if (!form.allProjects && form.projectIds.length === 0) next.project_ids = d.pickProjects
    if (Object.keys(next.header).length || next.project_ids) {
      setErrors({ ...next, form: d.formError })
      return
    }
    setErrors({ header: {} })
    save.mutate()
  }

  const endpointHint = form.protocol === 'grpc' ? d.endpointHintGrpc : d.endpointHintHttp
  return (
    <Dialog open onOpenChange={(open) => !open && !save.isPending && onDone()}>
      <DialogContent
        title={drain ? d.editTitle : d.newTitle}
        className="sm:max-w-xl"
        dismissible={!save.isPending}
        footer={
          <>
            <Button type="button" onClick={onDone} disabled={save.isPending}>
              {t.common.cancel}
            </Button>
            <Button type="submit" form={`${ids}-form`} variant="primary" loading={save.isPending}>
              {t.common.save}
            </Button>
          </>
        }
      >
        <form id={`${ids}-form`} className="flex min-w-0 flex-col gap-4" onSubmit={submit} noValidate>
          {errors.form && <Callout tone="danger">{errors.form}</Callout>}
          <Field label={d.name} htmlFor={`${ids}-name`} error={errors.name}>
            <Input
              id={`${ids}-name`}
              required
              maxLength={64}
              autoComplete="off"
              value={form.name}
              aria-invalid={!!errors.name || undefined}
              onChange={(e) => set({ name: e.target.value })}
            />
          </Field>
          <Field label={d.protocol} error={errors.protocol}>
            <Segmented<LogDrainProtocol>
              aria-label={d.protocol}
              className="self-start"
              value={form.protocol}
              onChange={(protocol) => set({ protocol })}
              options={[
                { value: 'http', label: d.protocols.http },
                { value: 'grpc', label: d.protocols.grpc },
              ]}
            />
          </Field>
          <Field label={d.endpoint} htmlFor={`${ids}-endpoint`} hint={endpointHint} error={errors.endpoint}>
            <Input
              id={`${ids}-endpoint`}
              type="url"
              inputMode="url"
              required
              autoComplete="off"
              spellCheck={false}
              className="font-mono"
              placeholder={form.protocol === 'grpc' ? 'https://otlp.example.com:4317' : 'https://otlp.example.com/v1/logs'}
              value={form.endpoint}
              aria-invalid={!!errors.endpoint || undefined}
              onChange={(e) => set({ endpoint: e.target.value })}
            />
          </Field>

          <fieldset className="flex min-w-0 flex-col gap-2">
            <legend className="text-base font-medium text-title">{d.headers}</legend>
            <p className="font-desc text-xs text-description">{d.headersHint}</p>
            {reentry && form.headers.some((h) => h.saved) && <Callout tone="warn">{d.reenter}</Callout>}
            {errors.headers && (
              <p role="alert" className="font-desc text-xs text-danger-fg">
                {errors.headers}
              </p>
            )}
            {form.headers.map((h, i) => {
              const err = errors.header[i]
              const editingValue = !h.saved || h.replacing
              return (
                <div key={h.key} role="group" aria-label={d.headerRow(i + 1)} className="grid min-w-0 grid-cols-[1fr_auto] gap-2 sm:grid-cols-[minmax(0,2fr)_minmax(0,3fr)_auto]">
                  <div className="flex min-w-0 flex-col gap-1">
                    <Input
                      inputSize="md"
                      aria-label={`${d.headerName} ${i + 1}`}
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
                    variant="ghost"
                    className="sm:order-last"
                    aria-label={d.removeHeader(i + 1)}
                    title={d.removeHeader(i + 1)}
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
                          aria-label={`${d.headerValue} ${i + 1}`}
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
                          <span className="sr-only"> {d.savedValue(h.saved?.last4 ?? '')}</span>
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
            {form.headers.length < MAX_DRAIN_HEADERS && (
              <Button
                type="button"
                size="sm"
                variant="outline"
                className="self-start"
                onClick={() => setForm((f) => ({ ...f, headers: [...f.headers, { key: newRowKey(), name: '', value: '', replacing: false }] }))}
              >
                <Plus />
                {d.addHeader}
              </Button>
            )}
          </fieldset>

          <fieldset className="flex min-w-0 flex-col gap-2">
            <legend className="text-base font-medium text-title">{d.scope}</legend>
            <label className="flex items-start gap-2 text-base text-body">
              <Radio name={`${ids}-scope`} className="mt-1" checked={form.allProjects} onChange={() => set({ allProjects: true })} />
              {d.scopeAllOption}
            </label>
            <label className="flex items-start gap-2 text-base text-body">
              <Radio name={`${ids}-scope`} className="mt-1" checked={!form.allProjects} onChange={() => set({ allProjects: false })} />
              {d.scopeSomeOption}
            </label>
            {!form.allProjects && (
              <div className="ml-6 flex min-w-0 flex-col gap-1.5">
                {projects.length === 0 ? (
                  <p className="font-desc text-sm text-description">{d.noProjects}</p>
                ) : (
                  projects.map((p) => (
                    <label key={p.id} className="flex min-w-0 items-center gap-2 text-base text-body">
                      <Checkbox
                        checked={form.projectIds.includes(p.id)}
                        onChange={(e) =>
                          set({ projectIds: e.target.checked ? [...form.projectIds, p.id] : form.projectIds.filter((x) => x !== p.id) })
                        }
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

          <label className="flex items-start justify-between gap-4">
            <span className="min-w-0">
              <span className="block text-base font-medium text-title">{d.includeBuildLogs}</span>
              <span className="block font-desc text-xs text-description">{d.includeBuildLogsHint}</span>
            </span>
            <Switch checked={form.includeBuildLogs} onCheckedChange={(v) => set({ includeBuildLogs: v })} aria-label={d.includeBuildLogs} />
          </label>
          <label className="flex items-start justify-between gap-4">
            <span className="min-w-0">
              <span className="block text-base font-medium text-title">{d.enabled}</span>
              <span className="block font-desc text-xs text-description">{d.enabledHint}</span>
            </span>
            <Switch checked={form.enabled} onCheckedChange={(v) => set({ enabled: v })} aria-label={d.enabled} />
          </label>
        </form>
      </DialogContent>
    </Dialog>
  )
}
