import * as React from 'react'
import { createFileRoute, useBlocker } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Copy, Info, KeyRound, Pencil, Plus, Trash2, X } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { Environment, Service, Variable, VariableInput } from '@/lib/types'
import { cn } from '@/lib/utils'
import { validVarKey } from '@/lib/form'
import { prefillPolicy, startPrefill, type PrefillState } from '@/lib/variable-prefill'
import { useLang, useT, errorText, relTime } from '@/i18n'
import { toastError } from '@/components/toast-error'
import { canEditArchitecture, canWriteEnv, useEffectiveProjectRole } from '@/components/shell'
import { useServiceEnv } from '@/components/service-ctx'
import { Mono, Segmented } from '@/components/common'
import { SavedVariable } from '@/components/saved-variable'
import { RawVariables } from '@/components/variables-raw'
import { VariableValueInput } from '@/components/variable-value-input'
import { ConfirmDialog } from '@/components/confirm'
import { envLabel as envLabelOf } from '@/components/preview'
import { Badge, Chip } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardHeader } from '@/components/ui/card'
import { DataTable, TableSkeleton, columnHelper } from '@/components/ui/data-table'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Checkbox, Field, Input, NativeSelect } from '@/components/ui/input'
import { Switch, Tooltip } from '@/components/ui/menu'
import { Callout, EmptyState, Skeleton, toast } from '@/components/ui/feedback'
import { SharedDatabasesCard } from '@/components/shared-databases'
import { ServiceFilesCard } from '@/components/service-files'
import { InheritedVariablesCard } from '@/components/org-variables'
import { SEC_HEAD } from '@/components/project-settings'

export const Route = createFileRoute('/o/$org/services/$service/variables')({
  component: VariablesTab,
})

const MAX_VALUE = 64 * 1024

interface Draft {
  id: number
  key: string
  value: string
  shared: boolean
  build_time: boolean
}

let draftSeq = 0
const emptyDraft = (): Draft => ({ id: ++draftSeq, key: '', value: '', shared: false, build_time: false })

function VariablesTab() {
  const t = useT()
  const { org, svc, env, envs } = useServiceEnv()
  const effRole = useEffectiveProjectRole(org, svc.project_id)
  const canWrite = canWriteEnv(effRole, env.kind)
  const canLinkDB = canEditArchitecture(effRole)
  const qc = useQueryClient()
  const vars = useQuery(q.variables(org, env.id))
  const mine = (vars.data?.items ?? []).filter((v) => !v.service_id || v.service_id === svc.id)
  const [drafts, setDrafts] = React.useState<Draft[]>([])
  // Drafts belong to the environment they were typed in; a save always goes there.
  const [draftEnv, setDraftEnv] = React.useState(env.id)
  const [copyOpen, setCopyOpen] = React.useState(false)
  // Developer mode: the variables as a .env document (components/variables-raw.tsx).
  const [mode, setMode] = React.useState<'table' | 'raw'>('table')
  const [rawDirty, setRawDirty] = React.useState(false)
  const [leaveRaw, setLeaveRaw] = React.useState(false)
  const switchMode = (m: 'table' | 'raw') => {
    if (m === mode) return
    if (m === 'table' && rawDirty) setLeaveRaw(true)
    else setMode(m)
  }
  // Value errors appear only after a save attempt; nobody needs "required" while still typing the key.
  const [attempted, setAttempted] = React.useState(false)

  const save = useMutation({
    mutationFn: ({ envId, items }: { envId: string; items: VariableInput[] }) => api.putVariables(org, envId, items),
    // The variables carry plain values: never keep them in the mutation cache.
    gcTime: 0,
    onSuccess: (_r, { envId, items }) => {
      toast(t.variables.saveOk(items.length))
      void qc.invalidateQueries({ queryKey: qk.variables(org, envId) })
      void qc.invalidateQueries({ predicate: (x) => x.queryKey[0] === 'org' && x.queryKey[1] === org && x.queryKey[4] === 'dependencies' })
    },
    onError: (e) => toastError(t, e),
  })

  // The environment changed without the blocker (it only guards unsaved drafts): start clean.
  React.useEffect(() => {
    if (env.id === draftEnv) return
    setDrafts([])
    setAttempted(false)
    setDraftEnv(env.id)
  }, [env.id, draftEnv])

  const keyCount = (k: string, shared: boolean) =>
    drafts.filter((d) => d.key === k && d.shared === shared).length
  const draftErrors = drafts.map((d) => {
    if (!d.key && !d.value) return {}
    return {
      key: (d.key || attempted) && !validVarKey(d.key) ? t.variables.keyInvalid : keyCount(d.key, d.shared) > 1 ? t.variables.duplicateKey : undefined,
      value: attempted && !d.value ? t.variables.valueRequired : d.value.length > MAX_VALUE ? t.variables.valueTooLong : undefined,
    }
  })
  const filled = drafts.filter((d) => d.key || d.value)

  // Switching the environment with unsaved drafts asks first; they would otherwise follow the
  // picker and be saved into the other environment.
  const prodId = envs.find((e) => e.kind === 'production')?.id
  const envOf = (search: unknown) => {
    const id = (search as { env?: unknown } | undefined)?.env
    return typeof id === 'string' && envs.some((e) => e.id === id) ? id : prodId
  }
  const blocker = useBlocker({
    shouldBlockFn: ({ current, next }) =>
      filled.length > 0 && current.pathname === next.pathname && envOf(current.search) !== envOf(next.search),
    disabled: filled.length === 0,
    withResolver: true,
  })
  const draftsValid =
    filled.length > 0 && filled.every((d) => validVarKey(d.key) && !!d.value && d.value.length <= MAX_VALUE && keyCount(d.key, d.shared) === 1)

  function submitDrafts() {
    setAttempted(true)
    if (!draftsValid) return
    const items = filled.map((d) => ({
      key: d.key,
      value: d.value,
      service_id: d.shared ? undefined : svc.id,
      build_time: d.build_time,
    }))
    save.mutate({ envId: draftEnv, items }, {
      onSuccess: () => {
        setDrafts([])
        setAttempted(false)
      },
    })
  }

  return (
    <div className="flex flex-col gap-6">
      <Card>
        <CardHeader
          className={SEC_HEAD}
          icon={<KeyRound />}
          title={t.variables.title}
          description={t.variables.subtitle}
          actions={
            <>
              <Segmented<'table' | 'raw'>
                size="sm"
                value={mode}
                onChange={switchMode}
                aria-label={t.variables.modeLabel}
                options={[
                  { value: 'table', label: t.variables.modeTable },
                  { value: 'raw', label: t.variables.modeRaw },
                ]}
              />
              {canWrite && (
                <Button size="sm" onClick={() => setCopyOpen(true)} className={cn(env.kind !== 'preview' && 'hidden sm:inline-flex')}>
                  <Copy />
                  <span className="hidden sm:inline">{t.variables.copyFrom}</span>
                </Button>
              )}
              {canWrite && mode === 'table' && (
                <Button size="sm" variant="primary" onClick={() => setDrafts((d) => [...d, emptyDraft()])}>
                  <Plus />
                  {t.variables.add}
                </Button>
              )}
            </>
          }
        />
        {env.kind === 'preview' && (
          <div className="pt-4">
            <Callout>{t.variables.previewNote}</Callout>
          </div>
        )}

        {mode === 'raw' ? (
          vars.isPending ? (
            <div className="pt-4"><TableSkeleton rows={5} cols={1} /></div>
          ) : vars.isError ? (
            <div className="pt-4">
              <Callout tone="danger">{errorText(t, vars.error)}</Callout>
            </div>
          ) : (
            <RawVariables org={org} serviceId={svc.id} env={env} envs={envs} items={mine} canWrite={canWrite} onDirtyChange={setRawDirty} />
          )
        ) : (
          <>
        {drafts.length > 0 && (
          <div className="mt-4 rounded-lg bg-fill-weak p-4">
            <div className="flex flex-col gap-3">
              {drafts.map((d, i) => (
                <DraftRow
                  key={d.id}
                  draft={d}
                  errors={draftErrors[i] ?? {}}
                  onChange={(nd) => setDrafts((all) => all.map((x) => (x.id === d.id ? nd : x)))}
                  onRemove={() => setDrafts((all) => all.filter((x) => x.id !== d.id))}
                />
              ))}
            </div>
            <div className="mt-3 flex flex-wrap items-center justify-between gap-2 border-t border-border-light pt-3">
              <Button size="sm" variant="ghost" onClick={() => setDrafts((d) => [...d, emptyDraft()])}>
                <Plus />
                {t.variables.add}
              </Button>
              <div className="flex gap-2">
                <Button size="sm" onClick={() => (setDrafts([]), setAttempted(false))}>
                  {t.common.cancel}
                </Button>
                <Button size="sm" variant="primary" loading={save.isPending} disabled={filled.length === 0} onClick={submitDrafts}>
                  {t.common.save}
                </Button>
              </div>
            </div>
          </div>
        )}

        {vars.isPending ? (
          <div className="pt-4"><TableSkeleton rows={5} cols={3} /></div>
        ) : vars.isError ? (
          <div className="pt-4">
            <Callout tone="danger">{errorText(t, vars.error)}</Callout>
          </div>
        ) : mine.length === 0 && drafts.length === 0 ? (
          <EmptyState
            icon={KeyRound}
            title={t.variables.emptyTitle}
            body={t.variables.emptyBody}
            className="py-10"
            action={
              canWrite && (
                <Button variant="primary" onClick={() => setDrafts([emptyDraft()])}>
                  <Plus />
                  {t.variables.add}
                </Button>
              )
            }
          />
        ) : (
          <div className="pt-4">
            <VarTable org={org} env={env} svc={svc} items={mine} canWrite={canWrite} />
          </div>
        )}
          </>
        )}
      </Card>
      <p className="flex items-center gap-1.5 font-desc text-xs text-description">
        <Info className="size-3.5 shrink-0" />
        {t.variables.pendingDeploy}
      </p>
      {svc.source.type !== 'database' && <InheritedVariablesCard key={`${svc.id}:${env.id}`} org={org} svc={svc} env={env} canWrite={canWrite} />}
      {svc.source.type !== 'database' && <SharedDatabasesCard org={org} svc={svc} canWrite={canLinkDB} />}
      {svc.source.type !== 'database' && svc.kind !== 'static' && <ServiceFilesCard key={`${svc.id}:${env.id}`} org={org} svc={svc} env={env} canWrite={canWrite} />}

      <ConfirmDialog
        open={blocker.status === 'blocked'}
        onOpenChange={(o) => !o && blocker.reset?.()}
        title={t.variables.discardTitle}
        body={t.variables.discardBody(filled.length)}
        danger
        confirmLabel={t.variables.discardConfirm}
        onConfirm={() => {
          setDrafts([])
          setAttempted(false)
          blocker.proceed?.()
        }}
      />
      <ConfirmDialog
        open={leaveRaw}
        onOpenChange={setLeaveRaw}
        title={t.variables.discardTitle}
        body={t.variables.rawDiscardBody}
        danger
        confirmLabel={t.variables.discardConfirm}
        onConfirm={() => {
          setLeaveRaw(false)
          setRawDirty(false)
          setMode('table')
        }}
      />
      <CopyDialog org={org} env={env} envs={envs} open={copyOpen} onOpenChange={setCopyOpen} />
    </div>
  )
}

function DraftRow({
  draft,
  errors,
  onChange,
  onRemove,
}: {
  draft: Draft
  errors: { key?: string; value?: string }
  onChange: (d: Draft) => void
  onRemove: () => void
}) {
  const t = useT()
  return (
    <div className="grid min-w-0 grid-cols-[minmax(0,1fr)] gap-2 border-b border-border-light pb-3 last:border-b-0 last:pb-0 sm:grid-cols-[minmax(0,14rem)_minmax(0,1fr)_auto] sm:items-start sm:border-b-0 sm:pb-0">
      <Field error={errors.key} className="min-w-0">
        <Input
          autoFocus
          placeholder="DATABASE_URL"
          value={draft.key}
          onChange={(e) => onChange({ ...draft, key: e.target.value })}
          aria-label={t.variables.key}
          aria-invalid={!!errors.key}
          className="font-mono"
        />
      </Field>
      <Field error={errors.value} className="min-w-0">
        <VariableValueInput compact value={draft.value} onChange={(v) => onChange({ ...draft, value: v })} placeholder={t.variables.valuePlaceholder} aria-label={t.variables.value} aria-invalid={!!errors.value} />
      </Field>
      <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-2 sm:h-10 sm:flex-nowrap">
        <NativeSelect
          value={draft.shared ? 'shared' : 'service'}
          onChange={(e) => onChange({ ...draft, shared: e.target.value === 'shared' })}
          aria-label={t.variables.scope}
          className="min-w-[9.5rem] flex-1 sm:w-40 sm:flex-none"
        >
          <option value="service">{t.variables.scopeService}</option>
          <option value="shared">{t.variables.scopeShared}</option>
        </NativeSelect>
        <Tooltip content={t.variables.buildTimeHint}>
          <label className="inline-flex cursor-pointer items-center gap-1.5 whitespace-nowrap text-xs text-subtitle">
            <Switch checked={draft.build_time} onCheckedChange={(c) => onChange({ ...draft, build_time: c })} />
            {t.variables.buildTime}
          </label>
        </Tooltip>
        <Button size="icon-sm" variant="danger-ghost" onClick={onRemove} aria-label={t.common.remove} className="ml-auto">
          <X />
        </Button>
      </div>
    </div>
  )
}

const col = columnHelper<Variable>()

function VarTable({ org, env, svc, items, canWrite }: { org: string; env: Environment; svc: Service; items: Variable[]; canWrite: boolean }) {
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()
  // The reveal starts from the Edit click itself (the explicit action), never from an effect, so
  // a remount cannot reveal twice. Its value lives only in this state and the dialog's.
  const [editor, setEditor] = React.useState<{ id: string; prefill: PrefillState } | null>(null)
  const prefillRun = React.useRef<{ dispose: () => void } | null>(null)
  const closeEditor = React.useCallback(() => {
    prefillRun.current?.dispose()
    prefillRun.current = null
    setEditor(null)
  }, [])
  const openEditor = React.useCallback(
    (v: Variable) => {
      closeEditor()
      setEditor({ id: v.id, prefill: { status: 'loading' } })
      prefillRun.current = startPrefill({
        policy: prefillPolicy({ canWrite, service: svc, variable: v }),
        variableId: v.id,
        reveal: (signal) => api.revealVariable(org, env.id, v.id, signal),
        onChange: (prefill) => setEditor((e) => (e && e.id === v.id ? { id: v.id, prefill } : e)),
      })
    },
    [org, env.id, svc, canWrite, closeEditor],
  )
  // Another environment, or leaving the page, closes the editor and drops the value.
  React.useEffect(() => closeEditor, [org, env.id, closeEditor])
  const editing = editor ? items.find((v) => v.id === editor.id) : undefined
  // The dialog is gone when the variable leaves the list (deleted elsewhere) or the role loses
  // write access: drop the revealed value with it, so it never comes back prefilled.
  const orphaned = editor !== null && (!canWrite || !editing)
  React.useEffect(() => {
    if (orphaned) closeEditor()
  }, [orphaned, closeEditor])
  const [deleting, setDeleting] = React.useState<Variable | null>(null)
  const sorted = React.useMemo(() => [...items].sort((a, b) => a.key.localeCompare(b.key)), [items])
  const key = qk.variables(org, env.id)

  // Optimistic delete: the row disappears at once and comes back if the API refuses.
  const del = useMutation({
    mutationFn: (v: Variable) => api.deleteVariable(org, v.id),
    onMutate: async (v) => {
      await qc.cancelQueries({ queryKey: key })
      const prev = qc.getQueryData(key)
      qc.setQueryData(key, (old: { items: Variable[]; next: string } | undefined) =>
        old ? { ...old, items: old.items.filter((x) => x.id !== v.id) } : old,
      )
      return { prev }
    },
    onError: (e, _v, ctx) => {
      if (ctx?.prev) qc.setQueryData(key, ctx.prev)
      toastError(t, e)
    },
    onSuccess: () => toast(t.variables.deleteOk),
    onSettled: () => {
      setDeleting(null)
      void qc.invalidateQueries({ queryKey: key })
      void qc.invalidateQueries({ predicate: (x) => x.queryKey[0] === 'org' && x.queryKey[1] === org && x.queryKey[4] === 'dependencies' })
    },
  })

  const columns = React.useMemo(
    () => [
      col.accessor('key', {
        header: t.variables.key,
        cell: (c) => (
          <div className="min-w-0">
            <Mono className="text-sm font-medium text-title max-sm:break-all">{c.getValue()}</Mono>
            <div className="mt-1 sm:hidden"><SavedVariable key={`${org}:${env.id}:${c.row.original.id}:${c.row.original.updated_at}:${canWrite}`} org={org} env={env.id} variable={c.row.original} allowed={canWrite} /></div>
            <div className="mt-2 sm:hidden"><VariableScope variable={c.row.original} /></div>
          </div>
        ),
      }),
      col.accessor('last4', {
        header: t.variables.value,
        cell: (c) => {
          const v = c.row.original
          return (
            <SavedVariable key={`${org}:${env.id}:${v.id}:${v.updated_at}:${canWrite}`} org={org} env={env.id} variable={v} allowed={canWrite} />
          )
        },
      }),
      col.display({
        id: 'scope',
        header: t.variables.scope,
        cell: (c) => <VariableScope variable={c.row.original} />,
      }),
      col.accessor('updated_at', {
        header: '',
        cell: (c) => <span className="whitespace-nowrap font-desc text-xs text-description">{t.variables.updated(relTime(lang, c.getValue()))}</span>,
      }),
      col.display({
        id: 'actions',
        header: '',
        cell: (c) => {
          const v = c.row.original
          if (!canWrite) return null
          return (
            <div className="flex justify-end gap-1">
              <Button size="sm" variant="ghost" className="max-sm:px-2" onClick={() => openEditor(v)} aria-label={t.variables.editLabel(v.key)}>
                <Pencil />
                {t.variables.edit}
              </Button>
              <Button size="icon-sm" variant="danger-ghost" onClick={() => setDeleting(v)} aria-label={`${t.common.delete} ${v.key}`}>
                <Trash2 />
              </Button>
            </div>
          )
        },
      }),
    ],
    [t, lang, canWrite, org, env, openEditor],
  )
  return (
    <>
      <DataTable
        className="max-sm:[&_table]:table-fixed"
        columns={columns}
        data={sorted}
        getRowId={(v) => v.id}
        meta={{ last4: { hideOnMobile: true }, scope: { hideOnMobile: true }, updated_at: { hideOnMobile: true }, actions: { className: cn('w-0', canWrite && 'max-sm:w-36') } }}
      />
      <ConfirmDialog
        open={!!deleting}
        onOpenChange={(o) => !o && setDeleting(null)}
        title={t.common.delete}
        body={deleting ? t.variables.deleteConfirm(deleting.key) : ''}
        danger
        confirmLabel={t.common.delete}
        loading={del.isPending}
        onConfirm={() => deleting && del.mutate(deleting)}
      />
      {canWrite && editor && editing && (
        <EditVariableDialog
          key={`${org}:${env.id}:${editing.id}`}
          org={org}
          env={env}
          variable={editing}
          prefill={editor.prefill}
          onClose={closeEditor}
        />
      )}
    </>
  )
}

function VariableScope({ variable }: { variable: Variable }) {
  const t = useT()
  return (
    <div className="flex flex-wrap gap-1">
      {variable.service_id ? (
        <Chip dashed>{t.variables.scopeService}</Chip>
      ) : (
        <Chip className="border-transparent bg-fill-strong text-title">{t.variables.shared}</Chip>
      )}
      {variable.build_time && <Badge tone="progress">{t.variables.buildTime}</Badge>}
    </div>
  )
}

/**
 * Edits one saved variable. The Edit click that opens it is the explicit action behind one
 * audited reveal of that variable (AGENTS.md rule 3); the value lives only in component state
 * and is gone once the dialog closes. When the value cannot be revealed the field starts empty:
 * only a new value can be saved, and cancelling keeps the current one.
 */
function EditVariableDialog({ org, env, variable, prefill, onClose }: { org: string; env: Environment; variable: Variable; prefill: PrefillState; onClose: () => void }) {
  const t = useT()
  const qc = useQueryClient()
  const [value, setValue] = React.useState(prefill.status === 'ready' ? prefill.value : '')
  const [buildTime, setBuildTime] = React.useState(variable.build_time)
  // The field is disabled until the reveal settles, so this never overwrites typing.
  const ready = prefill.status === 'ready' ? prefill.value : null
  React.useEffect(() => {
    if (ready !== null) setValue(ready)
  }, [ready])
  const m = useMutation({
    mutationFn: () => api.putVariables(org, env.id, [{ key: variable.key, value, service_id: variable.service_id || undefined, build_time: buildTime }]),
    // The variable carries its plain value: never keep it in the mutation cache.
    gcTime: 0,
    onSuccess: () => {
      toast(t.variables.saveOk(1))
      void qc.invalidateQueries({ queryKey: qk.variables(org, env.id) })
      void qc.invalidateQueries({ predicate: (x) => x.queryKey[0] === 'org' && x.queryKey[1] === org && x.queryKey[4] === 'dependencies' })
      onClose()
    },
    onError: (e) => toastError(t, e),
  })
  const loading = prefill.status === 'loading'
  const original = prefill.status === 'ready' ? prefill.value : null
  const unchanged = original !== null && value === original && buildTime === variable.build_time
  const tooLong = value.length > MAX_VALUE
  const canSave = !loading && !!value && !tooLong && !unchanged
  const noteId = `edit-var-note-${variable.id}`
  const hasNote = !loading
  const input = React.useRef<HTMLTextAreaElement>(null)
  // The field is disabled while the value loads; hand focus to it once it can be typed in.
  React.useEffect(() => {
    if (!loading) input.current?.focus()
  }, [loading])
  const fieldId = `edit-var-value-${variable.id}`
  const scope = variable.service_id ? t.variables.scopeService : t.variables.scopeShared
  return (
    <Dialog open onOpenChange={(o) => !o && !m.isPending && onClose()}>
      <DialogContent
        title={t.variables.editTitle(variable.key)}
        description={`${scope} · ${envLabelOf(t, env)}`}
        className="sm:max-w-xl"
        footer={
          <>
            <Button onClick={onClose} disabled={m.isPending}>
              {t.common.cancel}
            </Button>
            <Button variant="primary" type="submit" form={`${fieldId}-form`} disabled={!canSave} loading={m.isPending}>
              {t.common.save}
            </Button>
          </>
        }
      >
        <form
          id={`${fieldId}-form`}
          className="flex flex-col gap-3"
          data-testid="variable-edit"
          data-prefill={prefill.status}
          onSubmit={(e) => {
            e.preventDefault()
            if (canSave) m.mutate()
          }}
        >
          {prefill.status === 'failed' && (
            <Callout tone="warn">
              <span id={noteId}>{prefill.reason === 'rate_limited' ? t.variables.prefillRateLimited : t.variables.prefillFailed}</span>
            </Callout>
          )}
          {prefill.status === 'skipped' && (
            <Callout>
              <span id={noteId}>{t.variables.prefillDatabase}</span>
            </Callout>
          )}
          <Field label={t.variables.value} htmlFor={fieldId} error={tooLong ? t.variables.valueTooLong : undefined}>
            <VariableValueInput
              id={fieldId}
              ref={input}
              value={value}
              onChange={setValue}
              disabled={loading}
              aria-busy={loading || undefined}
              aria-label={t.variables.valueOf(variable.key)}
              aria-describedby={hasNote ? noteId : undefined}
              aria-invalid={tooLong || undefined}
              placeholder={loading ? t.variables.prefillLoading : original === null ? t.variables.newValuePlaceholder : undefined}
            />
          </Field>
          <p role="status" className="font-desc text-xs text-description">
            {loading ? t.variables.prefillLoading : prefill.status === 'ready' ? <span id={noteId}>{t.variables.prefillReady}</span> : null}
          </p>
          <Tooltip content={t.variables.buildTimeHint}>
            <label className="inline-flex w-fit cursor-pointer items-center gap-1.5 text-sm text-subtitle">
              <Switch checked={buildTime} onCheckedChange={setBuildTime} disabled={m.isPending} />
              {t.variables.buildTime}
            </label>
          </Tooltip>
        </form>
      </DialogContent>
    </Dialog>
  )
}

function CopyDialog({
  org,
  env,
  envs,
  open,
  onOpenChange,
}: {
  org: string
  env: Environment
  envs: Environment[]
  open: boolean
  onOpenChange: (v: boolean) => void
}) {
  const t = useT()
  const qc = useQueryClient()
  const others = envs.filter((e) => e.id !== env.id)
  const [from, setFrom] = React.useState(others.find((e) => e.kind === 'production')?.id ?? others[0]?.id ?? '')
  const [keys, setKeys] = React.useState<Set<string>>(new Set())
  const src = useQuery({ ...q.variables(org, from), enabled: open && !!from })
  const srcKeys = [...new Set((src.data?.items ?? []).map((v) => v.key))].sort()
  React.useEffect(() => {
    if (open) setKeys(new Set())
  }, [open, from])
  const m = useMutation({
    mutationFn: () => api.copyVariables(org, env.id, { from_environment: from, keys: [...keys] }),
    onSuccess: (r) => {
      toast(t.variables.copyOk(r.copied))
      if (r.missing.length) toast(t.variables.copyMissing(r.missing.join(', ')), 'info')
      void qc.invalidateQueries({ queryKey: qk.variables(org, env.id) })
      void qc.invalidateQueries({ predicate: (x) => x.queryKey[0] === 'org' && x.queryKey[1] === org && x.queryKey[4] === 'dependencies' })
      onOpenChange(false)
    },
    onError: (e) => toastError(t, e),
  })
  const envLabel = (e: Environment) => envLabelOf(t, e)
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        title={t.variables.copyFrom}
        description={t.variables.copyFromHint}
        footer={
          <>
            <Button onClick={() => onOpenChange(false)}>{t.common.cancel}</Button>
            <Button variant="primary" disabled={keys.size === 0} loading={m.isPending} onClick={() => m.mutate()}>
              {t.common.copy}
              {keys.size > 0 && <span className="tabular-nums opacity-80">({keys.size})</span>}
            </Button>
          </>
        }
      >
        {others.length === 0 ? (
          <p className="text-sm text-subtitle">{t.common.none}</p>
        ) : (
          <div className="flex flex-col gap-4">
            <Field label={t.variables.copyFromSource} htmlFor="copy-from">
              <NativeSelect id="copy-from" value={from} onChange={(e) => setFrom(e.target.value)}>
                {others.map((e) => (
                  <option key={e.id} value={e.id}>
                    {envLabel(e)}
                  </option>
                ))}
              </NativeSelect>
            </Field>
            <div>
              <div className="mb-2 flex items-center justify-between">
                <span className="text-base font-medium text-title">{t.variables.copyFromKeys}</span>
                {srcKeys.length > 0 && (
                  <button
                    type="button"
                    className="rounded-xs text-sm font-medium text-subtitle underline decoration-border underline-offset-4 hover:text-title hover:decoration-current"
                    onClick={() => setKeys(keys.size === srcKeys.length ? new Set() : new Set(srcKeys))}
                  >
                    {t.common.all}
                  </button>
                )}
              </div>
              <div className="max-h-64 divide-y divide-border-light overflow-y-auto rounded-lg bg-fill-weak scrollbar-thin">
                {src.isPending ? (
                  <div role="status" aria-label={t.common.loading}>{[0, 1, 2].map(i => <div key={i} className="flex h-10 items-center gap-3 px-3"><Skeleton className="size-4 shrink-0 rounded-xs" /><Skeleton className="h-3.5 w-40" /></div>)}</div>
                ) : srcKeys.length === 0 ? (
                  <p className="px-3 py-4 text-sm text-subtitle">{t.variables.emptyTitle}</p>
                ) : (
                  srcKeys.map((k) => (
                    <label key={k} className="flex min-h-10 cursor-pointer items-center gap-3 px-3 py-2 transition-colors hover:bg-fill">
                      <Checkbox
                        checked={keys.has(k)}
                        onChange={(e) => {
                          const n = new Set(keys)
                          if (e.target.checked) n.add(k)
                          else n.delete(k)
                          setKeys(n)
                        }}
                      />
                      <Mono className="text-sm">{k}</Mono>
                    </label>
                  ))
                )}
              </div>
            </div>
          </div>
        )}
      </DialogContent>
    </Dialog>
  )
}
