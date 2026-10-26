import * as React from 'react'
import { createFileRoute, useBlocker } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ClipboardPaste, Copy, Eye, EyeOff, Info, KeyRound, Lock, Plus, Trash2, X } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { Environment, Variable, VariableInput } from '@/lib/types'
import { cn } from '@/lib/utils'
import { secretInputProps, validVarKey } from '@/lib/form'
import { parseDotenv } from '@/lib/dotenv'
import { useLang, useT, errorText, relTime } from '@/i18n'
import { can, toastError, useOrgRole } from '@/components/shell'
import { useServiceEnv } from '@/components/service-ctx'
import { Mono } from '@/components/common'
import { ConfirmDialog } from '@/components/confirm'
import { envLabel as envLabelOf } from '@/components/preview'
import { Badge, Chip } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardHeader } from '@/components/ui/card'
import { DataTable, TableSkeleton, columnHelper } from '@/components/ui/data-table'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Field, Input, NativeSelect, Textarea } from '@/components/ui/input'
import { Switch, Tooltip } from '@/components/ui/menu'
import { Callout, EmptyState, toast } from '@/components/ui/feedback'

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
  const role = useOrgRole(org)
  const canWrite = can(role, 'member')
  const qc = useQueryClient()
  const vars = useQuery(q.variables(org, env.id))
  const mine = (vars.data?.items ?? []).filter((v) => !v.service_id || v.service_id === svc.id)
  const [drafts, setDrafts] = React.useState<Draft[]>([])
  // Drafts belong to the environment they were typed in; a save always goes there.
  const [draftEnv, setDraftEnv] = React.useState(env.id)
  const [bulkOpen, setBulkOpen] = React.useState(false)
  const [copyOpen, setCopyOpen] = React.useState(false)
  // Value errors appear only after a save attempt; nobody needs "required" while still typing the key.
  const [attempted, setAttempted] = React.useState(false)

  const save = useMutation({
    mutationFn: ({ envId, items }: { envId: string; items: VariableInput[] }) => api.putVariables(org, envId, items),
    // The variables carry plain values: never keep them in the mutation cache.
    gcTime: 0,
    onSuccess: (_r, { envId, items }) => {
      toast(t.variables.saveOk(items.length))
      void qc.invalidateQueries({ queryKey: qk.variables(org, envId) })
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
          className="px-5 pt-5"
          icon={<KeyRound />}
          title={t.variables.title}
          description={t.variables.subtitle}
          actions={
            canWrite && (
              <>
                <Button size="sm" onClick={() => setCopyOpen(true)} className={cn(env.kind !== 'preview' && 'hidden sm:inline-flex')}>
                  <Copy />
                  <span className="hidden sm:inline">{t.variables.copyFrom}</span>
                </Button>
                <Button size="sm" onClick={() => setBulkOpen(true)}>
                  <ClipboardPaste />
                  <span className="hidden sm:inline">{t.variables.bulk}</span>
                </Button>
                <Button size="sm" variant="primary" onClick={() => setDrafts((d) => [...d, emptyDraft()])}>
                  <Plus />
                  {t.variables.add}
                </Button>
              </>
            )
          }
        />
        {env.kind === 'preview' && (
          <div className="px-5 pt-4">
            <Callout>{t.variables.previewNote}</Callout>
          </div>
        )}

        {drafts.length > 0 && (
          <div className="mx-2 mt-3 rounded-lg border border-border-light bg-fill-weak p-3 sm:mx-5">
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
          <TableSkeleton rows={5} cols={3} />
        ) : vars.isError ? (
          <div className="p-4">
            <Callout tone="danger">{errorText(t, vars.error)}</Callout>
          </div>
        ) : mine.length === 0 && drafts.length === 0 ? (
          <div className="px-4 pb-2">
            <EmptyState
              icon={KeyRound}
              title={t.variables.emptyTitle}
              body={t.variables.emptyBody}
              className="border-0 bg-transparent py-8"
              action={
                canWrite && (
                  <Button variant="primary" onClick={() => setDrafts([emptyDraft()])}>
                    <Plus />
                    {t.variables.add}
                  </Button>
                )
              }
            />
          </div>
        ) : (
          <VarTable org={org} env={env} items={mine} canWrite={canWrite} />
        )}
      </Card>
      <p className="flex items-center gap-1.5 px-1 font-desc text-xs text-description">
        <Info className="size-3.5 shrink-0" />
        {t.variables.pendingDeploy}
      </p>

      <BulkDialog open={bulkOpen} onOpenChange={setBulkOpen} saving={save.isPending} onSave={(items) => save.mutate({ envId: env.id, items: items.map((i) => ({ ...i, service_id: svc.id })) }, { onSuccess: () => setBulkOpen(false) })} />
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
      <CopyDialog org={org} env={env} envs={envs} open={copyOpen} onOpenChange={setCopyOpen} />
    </div>
  )
}

function SecretInput({
  value,
  onChange,
  placeholder,
  invalid,
  autoFocus,
  id,
}: {
  value: string
  onChange: (v: string) => void
  placeholder: string
  invalid?: boolean
  autoFocus?: boolean
  id?: string
}) {
  const t = useT()
  const [show, setShow] = React.useState(false)
  // Only ever reveals what is being typed into this draft: saved values are write-only.
  return (
    <div className="relative min-w-0">
      <Input
        id={id}
        type={show ? 'text' : 'password'}
        {...secretInputProps}
        spellCheck={false}
        autoFocus={autoFocus}
        placeholder={placeholder}
        value={value}
        onChange={(e) => onChange(e.target.value)}
        aria-invalid={invalid}
        className="pr-10 font-mono"
      />
      <button
        type="button"
        onClick={() => setShow((s) => !s)}
        className="absolute right-2 top-1/2 grid size-7 -translate-y-1/2 place-items-center rounded-full text-description transition-colors hover:bg-tertiary-hover hover:text-title"
        aria-label={show ? t.variables.hideValue : t.variables.showValue}
        aria-pressed={show}
      >
        {show ? <EyeOff className="size-3.5" /> : <Eye className="size-3.5" />}
      </button>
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
    <div className="grid min-w-0 grid-cols-[minmax(0,1fr)] gap-2 rounded-md border border-border-light bg-surface-medium p-3 sm:grid-cols-[minmax(0,14rem)_minmax(0,1fr)_auto] sm:items-start sm:border-0 sm:bg-transparent sm:p-0">
      <Field error={errors.key} className="min-w-0">
        <Input
          autoFocus
          placeholder="DATABASE_URL"
          value={draft.key}
          onChange={(e) => onChange({ ...draft, key: e.target.value.replace(/[^A-Za-z0-9_]/g, '_') })}
          aria-label={t.variables.key}
          aria-invalid={!!errors.key}
          className="font-mono"
        />
      </Field>
      <Field error={errors.value} className="min-w-0">
        <SecretInput value={draft.value} onChange={(v) => onChange({ ...draft, value: v })} placeholder={t.variables.valuePlaceholder} invalid={!!errors.value} />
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
          <label className="inline-flex items-center gap-1.5 whitespace-nowrap text-xs text-subtitle">
            <Switch checked={draft.build_time} onCheckedChange={(c) => onChange({ ...draft, build_time: c })} />
            {t.variables.buildTime}
          </label>
        </Tooltip>
        <Button size="icon-sm" variant="ghost" onClick={onRemove} aria-label={t.common.remove} className="ml-auto">
          <X />
        </Button>
      </div>
    </div>
  )
}

const col = columnHelper<Variable>()

function VarTable({ org, env, items, canWrite }: { org: string; env: Environment; items: Variable[]; canWrite: boolean }) {
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()
  const [replacing, setReplacing] = React.useState<string | null>(null)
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
    },
  })

  const columns = React.useMemo(
    () => [
      col.accessor('key', {
        header: t.variables.key,
        cell: (c) => (
          <div className="min-w-0">
            <Mono className="text-sm font-medium text-title">{c.getValue()}</Mono>
            {replacing !== c.row.original.id && (
              <Mono className="mt-0.5 block text-xs text-description sm:hidden">••••{c.row.original.last4}</Mono>
            )}
            {replacing === c.row.original.id && (
              <div className="sm:hidden">
                <ReplaceRow org={org} env={env} v={c.row.original} onDone={() => setReplacing(null)} />
              </div>
            )}
          </div>
        ),
      }),
      col.accessor('last4', {
        header: t.variables.value,
        cell: (c) => {
          const v = c.row.original
          if (replacing === v.id)
            return <ReplaceRow org={org} env={env} v={v} onDone={() => setReplacing(null)} />
          return (
            <Chip mono title={t.variables.subtitle}>
              <Lock className="text-description" />
              ••••{c.getValue()}
            </Chip>
          )
        },
      }),
      col.display({
        id: 'scope',
        header: t.variables.scope,
        cell: (c) => {
          const v = c.row.original
          return (
            <div className="flex flex-wrap gap-1">
              {v.service_id ? (
                <Chip dashed>{t.variables.scopeService}</Chip>
              ) : (
                <Chip className="border-transparent bg-fill-strong text-title">{t.variables.shared}</Chip>
              )}
              {v.build_time && <Badge tone="progress">{t.variables.buildTime}</Badge>}
            </div>
          )
        },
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
          if (!canWrite || replacing === v.id) return null
          return (
            <div className="flex justify-end gap-1">
              <Button size="sm" variant="ghost" onClick={() => setReplacing(v.id)}>
                {t.variables.replace}
              </Button>
              <Button size="icon-sm" variant="danger-ghost" onClick={() => setDeleting(v)} aria-label={t.common.delete}>
                <Trash2 />
              </Button>
            </div>
          )
        },
      }),
    ],
    [t, lang, replacing, canWrite, org, env],
  )
  return (
    <>
      <DataTable
        columns={columns}
        data={sorted}
        getRowId={(v) => v.id}
        meta={{ last4: { hideOnMobile: true }, scope: { hideOnMobile: true }, updated_at: { hideOnMobile: true }, actions: { className: 'w-0' } }}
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
    </>
  )
}

function ReplaceRow({ org, env, v, onDone }: { org: string; env: Environment; v: Variable; onDone: () => void }) {
  const t = useT()
  const qc = useQueryClient()
  const [value, setValue] = React.useState('')
  const [buildTime, setBuildTime] = React.useState(v.build_time)
  const m = useMutation({
    mutationFn: () =>
      api.putVariables(org, env.id, [{ key: v.key, value, service_id: v.service_id || undefined, build_time: buildTime }]),
    gcTime: 0,
    onSuccess: () => {
      toast(t.variables.saveOk(1))
      void qc.invalidateQueries({ queryKey: qk.variables(org, env.id) })
      onDone()
    },
    onError: (e) => toastError(t, e),
  })
  return (
    <form
      className="flex min-w-[16rem] flex-col gap-2 py-2 sm:flex-row sm:items-center"
      onSubmit={(e) => {
        e.preventDefault()
        if (value) m.mutate()
      }}
    >
      <div className="sm:w-56">
        <SecretInput autoFocus value={value} onChange={setValue} placeholder={t.variables.newValuePlaceholder} />
      </div>
      <Tooltip content={t.variables.buildTimeHint}>
        <label className="inline-flex items-center gap-1.5 whitespace-nowrap text-xs text-subtitle">
          <Switch checked={buildTime} onCheckedChange={setBuildTime} />
          {t.variables.buildTime}
        </label>
      </Tooltip>
      <div className="flex gap-1">
        <Button size="sm" variant="primary" type="submit" disabled={!value || value.length > MAX_VALUE} loading={m.isPending}>
          {t.common.save}
        </Button>
        <Button size="sm" variant="ghost" type="button" onClick={onDone}>
          {t.common.cancel}
        </Button>
      </div>
    </form>
  )
}

function BulkDialog({
  open,
  onOpenChange,
  onSave,
  saving,
}: {
  open: boolean
  onOpenChange: (v: boolean) => void
  onSave: (items: { key: string; value: string; build_time: boolean }[]) => void
  saving: boolean
}) {
  const t = useT()
  const [text, setText] = React.useState('')
  const [buildTime, setBuildTime] = React.useState(false)
  React.useEffect(() => {
    if (!open) setText('')
  }, [open])
  const parsed = React.useMemo(() => parseDotenv(text), [text])
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        title={t.variables.bulk}
        description={t.variables.bulkHint}
        footer={
          <>
            <Button onClick={() => onOpenChange(false)}>{t.common.cancel}</Button>
            <Button
              variant="primary"
              disabled={parsed.items.length === 0}
              loading={saving}
              onClick={() => onSave(parsed.items.map((i) => ({ ...i, build_time: buildTime })))}
            >
              {t.common.save}
              {parsed.items.length > 0 && <span className="tabular-nums opacity-80">({parsed.items.length})</span>}
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-3">
          <Textarea
            autoFocus
            rows={9}
            spellCheck={false}
            placeholder={'DATABASE_URL=postgres://…\nREDIS_URL=redis://…\n# comment'}
            value={text}
            onChange={(e) => setText(e.target.value)}
            className="min-h-48 bg-fill-weak font-mono text-sm leading-relaxed"
            aria-label={t.variables.bulk}
          />
          <div className="flex flex-wrap items-center justify-between gap-2 text-xs">
            <span className="font-desc text-description">
              {text.trim() ? t.variables.bulkParsed(parsed.items.length) : ''}
              {parsed.bad.length > 0 && <span className="ml-2 text-danger-fg">{t.variables.bulkInvalid(parsed.bad.join(', '))}</span>}
            </span>
            <label className="inline-flex items-center gap-1.5 text-subtitle">
              <Switch checked={buildTime} onCheckedChange={setBuildTime} />
              {t.variables.buildTime}
            </label>
          </div>
          {parsed.items.length > 0 && (
            <div className="flex flex-wrap gap-1.5">
              {parsed.items.map((i) => (
                <Chip key={i.key} mono>
                  {i.key}
                </Chip>
              ))}
            </div>
          )}
        </div>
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
              <div className="max-h-64 divide-y divide-border-light overflow-y-auto rounded-lg border border-border-light bg-fill-weak scrollbar-thin">
                {src.isPending ? (
                  <p className="px-3 py-4 text-sm text-subtitle">{t.common.loading}</p>
                ) : srcKeys.length === 0 ? (
                  <p className="px-3 py-4 text-sm text-subtitle">{t.variables.emptyTitle}</p>
                ) : (
                  srcKeys.map((k) => (
                    <label key={k} className="flex min-h-10 cursor-pointer items-center gap-3 px-3 py-2 hover:bg-fill">
                      <input
                        type="checkbox"
                        className="size-4 accent-[var(--primary)]"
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
