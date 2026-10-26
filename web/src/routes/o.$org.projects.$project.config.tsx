import * as React from 'react'
import { createFileRoute, useNavigate } from '@tanstack/react-router'
import { useInfiniteQuery, useMutation, useQuery, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { Braces, CircleCheck, CircleX, Eye, FileDiff, History, RotateCcw, Undo2, WandSparkles } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { ConfigDocument, ConfigVersion, ConfigWarning, Environment } from '@/lib/types'
import {
  CONFIG_MAX_BYTES,
  CONFIG_SNIPPET,
  type ConfigProblem,
  type JsonObject,
  foldDiff,
  keyDiff,
  lineDiff,
  pretty,
  sameDocument,
  validateConfig,
} from '@/lib/config'
import { cn, fmtBytes } from '@/lib/utils'
import { errorText, fmtDateTime, relTime, useLang, useT } from '@/i18n'
import type { Messages } from '@/i18n/zh'
import { can, toastError, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { CopyButton, ErrorState, PageHeader } from '@/components/common'
import { EnvTabs } from '@/components/env-tabs'
import { envLabel, visibleEnvs } from '@/components/preview'
import { ConfirmDialog } from '@/components/confirm'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Callout, EmptyState, Skeleton, toast } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/projects/$project/config')({
  validateSearch: (s: Record<string, unknown>): { env?: string } => (typeof s.env === 'string' ? { env: s.env } : {}),
  loader: ({ context: { queryClient: qc }, params: { org, project } }) =>
    Promise.all([qc.ensureQueryData(q.project(org, project)), qc.ensureQueryData(q.environments(org, project))]),
  ...pageDefaults,
  component: ConfigPage,
})

function ConfigPage() {
  const t = useT()
  const { org, project: projectId } = Route.useParams()
  const search = Route.useSearch()
  const navigate = useNavigate({ from: Route.fullPath })
  const { data: envs } = useSuspenseQuery(q.environments(org, projectId))
  const shown = visibleEnvs(envs.items)
  const prod = shown.find((e) => e.kind === 'production')
  const env = shown.find((e) => e.id === search.env) ?? prod
  const select = (id: string) => navigate({ search: id === prod?.id ? {} : { env: id }, replace: true })
  const canWrite = can(useOrgRole(org), 'member')

  return (
    <>
      <PageHeader title={t.config.title} description={t.config.description} />
      <EnvTabs envs={shown} current={env?.id} onSelect={select} />
      <Callout>{t.config.notSecrets}</Callout>
      {!canWrite && <Callout>{t.config.readonly}</Callout>}
      {env && <ConfigEditor key={env.id} org={org} project={projectId} env={env} canWrite={canWrite} />}
    </>
  )
}

const editorCls =
  'min-w-0 flex-1 resize-none bg-transparent py-3 pl-3 pr-4 font-mono text-[13px] leading-5 text-title outline-none [tab-size:2] placeholder:text-helper read-only:text-subtitle'

function ConfigEditor({ org, project, env, canWrite }: { org: string; project: string; env: Environment; canWrite: boolean }) {
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()
  const doc = useQuery(q.config(org, project, env.id))
  const [text, setText] = React.useState<string | null>(null)
  const [base, setBase] = React.useState<ConfigDocument | null>(null)
  const [reviewing, setReviewing] = React.useState(false)
  const [conflict, setConflict] = React.useState(false)
  const [warnings, setWarnings] = React.useState<ConfigWarning[] | null>(null)
  const [serverError, setServerError] = React.useState('')

  // The editor starts from the stored document and follows it while there are no local edits.
  React.useEffect(() => {
    if (!doc.data) return
    if (text === null || (base && text === pretty(base.document as JsonObject) && doc.data.version !== base.version)) {
      setText(pretty(doc.data.document as JsonObject))
      setBase(doc.data)
      setWarnings(doc.data.warnings ?? [])
    }
  }, [doc.data, text, base])

  const save = useMutation({
    mutationFn: (value: JsonObject) => api.putConfig(org, project, env.id, { document: value, base_version: base?.version ?? 0 }),
    onSuccess: (d) => applySaved(d, t.config.saved(d.version)),
    onError: onWriteError,
  })

  function applySaved(d: ConfigDocument, msg: string) {
    qc.setQueryData(qk.config(org, project, env.id), d)
    void qc.invalidateQueries({ queryKey: qk.configVersions(org, project, env.id) })
    setBase(d)
    setText(pretty(d.document as JsonObject))
    setWarnings(d.warnings ?? [])
    setReviewing(false)
    setConflict(false)
    setServerError('')
    toast(msg)
  }

  function onWriteError(e: unknown) {
    setReviewing(false)
    if (e instanceof ApiError && e.code === 'conflict') {
      setConflict(true)
      return
    }
    if (e instanceof ApiError && e.code === 'quota_exceeded') {
      setServerError(t.config.quotaExceeded)
      return
    }
    if (e instanceof ApiError && e.code === 'invalid') {
      setServerError(errorText(t, e) + (e.field ? ` (${e.field})` : ''))
      return
    }
    toastError(t, e)
  }

  const reload = async () => {
    const d = await qc.fetchQuery({ ...q.config(org, project, env.id), staleTime: 0 })
    setBase(d)
    setText(pretty(d.document as JsonObject))
    setWarnings(d.warnings ?? [])
    setConflict(false)
    setServerError('')
    void qc.invalidateQueries({ queryKey: qk.configVersions(org, project, env.id) })
  }

  if (doc.isError) return <ErrorState error={doc.error} onRetry={() => doc.refetch()} />
  if (!doc.data || text === null || !base) {
    return (
      <Card className="flex flex-col gap-3 p-4">
        <Skeleton className="h-5 w-48" />
        <Skeleton className="h-64 w-full" />
      </Card>
    )
  }

  const v = validateConfig(text)
  const stored = base.document as JsonObject
  const dirty = !v.ok || !sameDocument(stored, v.value)
  const envName = envLabel(t, env)

  return (
    <>
      {base.version === 0 && <EmptyIntro />}
      {warnings && warnings.length > 0 && <WarningList warnings={warnings} />}
      {conflict && (
        <Callout
          tone="warn"
          title={t.config.conflictTitle}
          action={
            <div className="flex flex-wrap gap-2">
              <CopyButton value={text} label={t.config.copyMine} />
              <Button size="sm" variant="primary" onClick={() => void reload()}>
                {t.config.reload}
              </Button>
            </div>
          }
        >
          {t.config.conflictBody}
        </Callout>
      )}
      {serverError && <Callout tone="danger">{serverError}</Callout>}

      <section aria-labelledby="cfg-editor" className="flex flex-col gap-2">
        <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1">
          <h2 id="cfg-editor" className="flex items-center gap-2 text-lg font-medium text-title">
            <Braces className="size-4 text-description" aria-hidden />
            {t.config.editor}
            {base.version > 0 ? <Badge tone="neutral">{t.config.versionLabel(base.version)}</Badge> : <Badge tone="outline">{t.config.neverSaved}</Badge>}
            {dirty && <Badge tone="warn">{t.config.unsaved}</Badge>}
          </h2>
          {base.version > 0 && (
            <span className="font-desc text-sm text-description">
              {t.config.updatedBy(base.updated_by_email || t.config.someone, relTime(lang, base.updated_at))}
            </span>
          )}
        </div>
        <JsonEditor value={text} onChange={setText} readOnly={!canWrite} label={t.config.editorLabel(envName)} />
        <div className="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between">
          <EditorStatus t={t} problem={v.ok ? undefined : v.problem} size={v.ok ? v.size : undefined} />
          {canWrite && (
            <div className="flex flex-wrap gap-2 max-sm:[&>*]:flex-1">
              <Button
                variant="outline"
                disabled={!v.ok}
                onClick={() => v.ok && setText(pretty(v.value))}
                title={t.config.format}
              >
                <WandSparkles />
                {t.config.format}
              </Button>
              <Button variant="outline" disabled={!dirty} onClick={() => setText(pretty(stored))}>
                <Undo2 />
                {t.config.discard}
              </Button>
              <Button variant="primary" disabled={!v.ok || !dirty || conflict} onClick={() => setReviewing(true)}>
                <FileDiff />
                {dirty || !v.ok ? t.config.review : t.config.noChanges}
              </Button>
            </div>
          )}
        </div>
      </section>

      {v.ok && (
        <ReviewDialog
          open={reviewing}
          onOpenChange={setReviewing}
          envName={envName}
          before={stored}
          after={v.value}
          nextVersion={base.version + 1}
          saving={save.isPending}
          onSave={() => save.mutate(v.value)}
        />
      )}

      <HistorySection
        org={org}
        project={project}
        env={env}
        current={base.version}
        canWrite={canWrite}
        onRolledBack={(d) => applySaved(d, t.config.rolledBack(d.version))}
        onError={onWriteError}
      />
    </>
  )
}

/** Textarea with a line-number gutter that scrolls with it. */
function JsonEditor({ value, onChange, readOnly, label }: { value: string; onChange: (v: string) => void; readOnly: boolean; label: string }) {
  const gutter = React.useRef<HTMLDivElement>(null)
  const lines = value.split('\n').length
  const numbers = React.useMemo(() => Array.from({ length: lines }, (_, i) => i + 1).join('\n'), [lines])
  const rows = Math.min(Math.max(lines + 1, 12), 28)
  return (
    <div className="flex min-w-0 overflow-hidden rounded-lg border border-border bg-surface shadow-xs focus-within:border-focus focus-within:shadow-[0_0_0_3px_var(--focus-ring,transparent)]">
      <div
        ref={gutter}
        aria-hidden
        className="select-none overflow-hidden whitespace-pre border-r border-border-light bg-fill-weak py-3 pl-3 pr-2 text-right font-mono text-[13px] leading-5 text-helper tabular-nums"
        style={{ height: `${rows * 20 + 24}px` }}
      >
        {numbers}
      </div>
      <textarea
        aria-label={label}
        data-testid="config-editor"
        value={value}
        readOnly={readOnly}
        spellCheck={false}
        autoCapitalize="off"
        autoComplete="off"
        autoCorrect="off"
        wrap="off"
        rows={rows}
        onChange={(e) => onChange(e.target.value)}
        onScroll={(e) => {
          if (gutter.current) gutter.current.scrollTop = e.currentTarget.scrollTop
        }}
        onKeyDown={(e) => {
          if (e.key !== 'Tab' || readOnly || e.shiftKey) return
          // Tab indents (two spaces) instead of leaving the editor; Esc then Tab still moves focus.
          e.preventDefault()
          const el = e.currentTarget
          const { selectionStart: s, selectionEnd: end } = el
          const next = value.slice(0, s) + '  ' + value.slice(end)
          onChange(next)
          requestAnimationFrame(() => el.setSelectionRange(s + 2, s + 2))
        }}
        className={cn(editorCls, 'overflow-auto scrollbar-thin')}
        style={{ height: `${rows * 20 + 24}px` }}
      />
    </div>
  )
}

function problemText(t: Messages, p: ConfigProblem): string {
  switch (p.kind) {
    case 'parse':
      return t.config.problem.parse(p.message)
    case 'notObject':
      return t.config.problem.notObject
    case 'badKey':
      return t.config.problem.badKey(p.key.length > 64 ? p.key.slice(0, 64) + '…' : p.key)
    case 'tooLarge':
      return t.config.problem.tooLarge(fmtBytes(p.size))
  }
}

function EditorStatus({ t, problem, size }: { t: Messages; problem?: ConfigProblem; size?: number }) {
  if (problem)
    return (
      <p role="status" className="flex min-w-0 items-start gap-1.5 font-desc text-sm text-danger-fg [overflow-wrap:anywhere]">
        <CircleX className="mt-0.5 size-4 shrink-0" aria-hidden />
        {problemText(t, problem)}
      </p>
    )
  const pct = Math.min(100, ((size ?? 0) / CONFIG_MAX_BYTES) * 100)
  return (
    <p role="status" className="flex min-w-0 items-center gap-2 font-desc text-sm text-description">
      <CircleCheck className="size-4 shrink-0 text-success" aria-hidden />
      <span>{t.config.valid}</span>
      <span aria-hidden>·</span>
      <span className="tabular-nums">{t.config.size(fmtBytes(size ?? 0), fmtBytes(CONFIG_MAX_BYTES))}</span>
      <span className="h-1.5 w-16 overflow-hidden rounded-full bg-fill" aria-hidden>
        <span className={cn('block h-full rounded-full', pct > 90 ? 'bg-warning' : 'bg-primary')} style={{ width: `${Math.max(pct, 2)}%` }} />
      </span>
    </p>
  )
}

function WarningList({ warnings }: { warnings: ConfigWarning[] }) {
  const t = useT()
  const label = (code: string) => (t.config.warning as Record<string, string>)[code] ?? t.config.warning.other
  return (
    <Callout tone="warn" title={t.config.warningsTitle}>
      <p>{t.config.warningsBody}</p>
      <ul className="mt-2 flex flex-col gap-1">
        {warnings.map((w) => (
          <li key={w.path + w.code} className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-0.5">
            <code className="min-w-0 rounded-xs bg-fill-weak px-1.5 py-px font-mono text-xs text-title [overflow-wrap:anywhere]">{w.path}</code>
            <span className="text-sm text-subtitle">{label(w.code)}</span>
          </li>
        ))}
      </ul>
    </Callout>
  )
}

function EmptyIntro() {
  const t = useT()
  return (
    <Card className="flex flex-col gap-3 p-4 sm:p-5" data-testid="config-empty">
      <div className="flex items-start gap-3">
        <div className="grid size-9 shrink-0 place-items-center rounded-lg bg-fill-weak text-description">
          <Braces className="size-4" />
        </div>
        <div className="min-w-0">
          <h2 className="text-lg font-medium text-title">{t.config.emptyTitle}</h2>
          <p className="mt-0.5 font-desc text-base text-description">{t.config.emptyBody}</p>
        </div>
      </div>
      <div className="flex flex-col gap-2">
        <h3 className="text-base font-medium text-title">{t.config.howTitle}</h3>
        <p className="font-desc text-sm text-description">{t.config.howBody}</p>
        <div className="min-w-0 overflow-hidden rounded-lg border border-border-light bg-fill-weak">
          <div className="flex items-center justify-between border-b border-border-light py-1 pl-3 pr-1">
            <span className="font-mono text-xs text-description">JavaScript</span>
            <CopyButton value={CONFIG_SNIPPET} />
          </div>
          <pre className="overflow-x-auto p-3 font-mono text-xs leading-5 text-title scrollbar-thin">{CONFIG_SNIPPET}</pre>
        </div>
        <p className="font-desc text-sm text-description">{t.config.howEtag}</p>
      </div>
    </Card>
  )
}

function KeyList({ label, keys, tone }: { label: string; keys: string[]; tone: 'ok' | 'danger' | 'warn' }) {
  if (keys.length === 0) return null
  return (
    <div className="flex min-w-0 flex-wrap items-center gap-1.5">
      <Badge tone={tone}>
        {label} {keys.length}
      </Badge>
      {keys.map((k) => (
        <code key={k} className="max-w-full truncate rounded-xs bg-fill-weak px-1.5 py-px font-mono text-xs text-title">
          {k}
        </code>
      ))}
    </div>
  )
}

function DiffView({ before, after }: { before: JsonObject; after: JsonObject }) {
  const t = useT()
  const rows = React.useMemo(() => foldDiff(lineDiff(pretty(before), pretty(after))), [before, after])
  return (
    <div className="max-h-[50vh] overflow-auto rounded-lg border border-border-light bg-surface font-mono text-xs leading-5 scrollbar-thin" data-testid="config-diff">
      <table className="w-full border-collapse">
        <tbody>
          {rows.map((r, i) =>
            r.op === 'skip' ? (
              <tr key={i} className="bg-fill-weak text-description">
                <td colSpan={3} className="px-3 py-0.5 font-sans text-xs">
                  {t.config.linesHidden(r.count)}
                </td>
              </tr>
            ) : (
              <tr
                key={i}
                className={cn(r.op === '+' && 'bg-success-bg', r.op === '-' && 'bg-danger-bg')}
              >
                <td className="w-8 select-none px-1.5 text-right align-top text-helper tabular-nums">{r.a ?? ''}</td>
                <td className="w-8 select-none px-1.5 text-right align-top text-helper tabular-nums">{r.b ?? ''}</td>
                <td className="whitespace-pre px-2 align-top text-title">
                  <span className={cn('mr-1 select-none', r.op === '+' ? 'text-success-fg' : r.op === '-' ? 'text-danger-fg' : 'text-helper')}>
                    {r.op}
                  </span>
                  {r.text}
                </td>
              </tr>
            ),
          )}
        </tbody>
      </table>
    </div>
  )
}

function ReviewDialog({
  open,
  onOpenChange,
  envName,
  before,
  after,
  nextVersion,
  saving,
  onSave,
}: {
  open: boolean
  onOpenChange: (v: boolean) => void
  envName: string
  before: JsonObject
  after: JsonObject
  nextVersion: number
  saving: boolean
  onSave: () => void
}) {
  const t = useT()
  const kd = keyDiff(before, after)
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        title={t.config.reviewTitle}
        description={t.config.reviewBody(envName)}
        className="sm:max-w-3xl"
        footer={
          <>
            <Button onClick={() => onOpenChange(false)}>{t.common.cancel}</Button>
            <Button variant="primary" loading={saving} onClick={onSave}>
              {t.config.saveVersion(nextVersion)}
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-3">
          <div className="flex flex-col gap-1.5">
            <div className="text-sm font-medium text-subtitle">{t.config.keysSummary}</div>
            <KeyList label={t.config.keysAdded} keys={kd.added} tone="ok" />
            <KeyList label={t.config.keysChanged} keys={kd.changed} tone="warn" />
            <KeyList label={t.config.keysRemoved} keys={kd.removed} tone="danger" />
          </div>
          <div className="flex flex-col gap-1.5">
            <div className="text-sm font-medium text-subtitle">{t.config.lineDiff}</div>
            <DiffView before={before} after={after} />
          </div>
        </div>
      </DialogContent>
    </Dialog>
  )
}

function actionText(t: Messages, v: ConfigVersion): string {
  if (v.action === 'rollback') return t.config.action.rollback(v.source_version)
  if (v.action === 'snapshot') return t.config.action.snapshot
  return t.config.action.update
}

function HistorySection({
  org,
  project,
  env,
  current,
  canWrite,
  onRolledBack,
  onError,
}: {
  org: string
  project: string
  env: Environment
  current: number
  canWrite: boolean
  onRolledBack: (d: ConfigDocument) => void
  onError: (e: unknown) => void
}) {
  const t = useT()
  const lang = useLang()
  const pages = useInfiniteQuery({
    queryKey: qk.configVersions(org, project, env.id),
    queryFn: ({ pageParam }) => api.configVersions(org, project, env.id, pageParam || undefined),
    initialPageParam: '',
    getNextPageParam: (last) => last.next || undefined,
  })
  const [viewing, setViewing] = React.useState<number | null>(null)
  const [confirm, setConfirm] = React.useState<number | null>(null)
  const rollback = useMutation({
    mutationFn: (version: number) => api.rollbackConfig(org, project, env.id, { version, base_version: current }),
    onSuccess: (d) => {
      setConfirm(null)
      setViewing(null)
      onRolledBack(d)
    },
    onError: (e) => {
      setConfirm(null)
      onError(e)
    },
  })
  const items = pages.data?.pages.flatMap((p) => p.items) ?? []

  return (
    <section aria-labelledby="cfg-history" className="flex flex-col gap-2">
      <div>
        <h2 id="cfg-history" className="flex items-center gap-2 text-lg font-medium text-title">
          <History className="size-4 text-description" aria-hidden />
          {t.config.history}
        </h2>
        <p className="mt-0.5 font-desc text-sm text-description">{t.config.historyHint}</p>
      </div>
      <Card className="overflow-hidden">
        {pages.isPending ? (
          <div className="flex flex-col gap-3 p-4">
            <Skeleton className="h-4 w-56" />
            <Skeleton className="h-4 w-44" />
          </div>
        ) : pages.isError ? (
          <ErrorState error={pages.error} onRetry={() => pages.refetch()} />
        ) : items.length === 0 ? (
          <EmptyState icon={History} title={t.config.historyEmpty} className="py-8" />
        ) : (
          <ul className="divide-y divide-border-light" data-testid="config-history">
            {items.map((v) => (
              <li key={v.version} className="flex flex-col gap-2 px-4 py-3 sm:flex-row sm:items-center sm:gap-4">
                <div className="flex min-w-0 flex-1 flex-col gap-0.5">
                  <div className="flex min-w-0 flex-wrap items-center gap-2">
                    <span className="font-medium text-title tabular-nums">{t.config.versionLabel(v.version)}</span>
                    {v.version === current && <Badge tone="ok">{t.config.current}</Badge>}
                    <span className="text-sm text-subtitle">{actionText(t, v)}</span>
                  </div>
                  <div className="min-w-0 truncate font-desc text-xs text-description">
                    {t.config.versionMeta(v.created_by_email || t.config.someone, fmtDateTime(lang, v.created_at))} · {fmtBytes(v.size)}
                  </div>
                </div>
                <div className="flex shrink-0 gap-2 max-sm:[&>*]:flex-1">
                  <Button size="sm" variant="outline" onClick={() => setViewing(v.version)}>
                    <Eye />
                    {t.config.view}
                  </Button>
                  {canWrite && v.version !== current && (
                    <Button size="sm" variant="outline" onClick={() => setConfirm(v.version)}>
                      <RotateCcw />
                      {t.config.rollback}
                    </Button>
                  )}
                </div>
              </li>
            ))}
          </ul>
        )}
        {pages.hasNextPage && (
          <div className="border-t border-border-light p-2 text-center">
            <Button size="sm" variant="ghost" loading={pages.isFetchingNextPage} onClick={() => void pages.fetchNextPage()}>
              {t.config.loadMore}
            </Button>
          </div>
        )}
      </Card>
      <VersionDialog
        org={org}
        project={project}
        env={env.id}
        version={viewing}
        current={current}
        canWrite={canWrite}
        onClose={() => setViewing(null)}
        onRollback={(n) => setConfirm(n)}
      />
      <ConfirmDialog
        open={confirm !== null}
        onOpenChange={(o) => !o && setConfirm(null)}
        title={confirm !== null ? t.config.rollbackTitle(confirm) : ''}
        body={t.config.rollbackBody}
        confirmLabel={t.config.rollback}
        loading={rollback.isPending}
        onConfirm={() => confirm !== null && rollback.mutate(confirm)}
      />
    </section>
  )
}

function VersionDialog({
  org,
  project,
  env,
  version,
  current,
  canWrite,
  onClose,
  onRollback,
}: {
  org: string
  project: string
  env: string
  version: number | null
  current: number
  canWrite: boolean
  onClose: () => void
  onRollback: (n: number) => void
}) {
  const t = useT()
  const lang = useLang()
  const detail = useQuery({
    queryKey: [...qk.configVersions(org, project, env), 'detail', version ?? 0],
    queryFn: () => api.configVersion(org, project, env, version ?? 0),
    enabled: version !== null,
    staleTime: Infinity,
  })
  const text = detail.data ? pretty(detail.data.document as JsonObject) : ''
  return (
    <Dialog open={version !== null} onOpenChange={(o) => !o && onClose()}>
      <DialogContent
        title={version !== null ? t.config.versionTitle(version) : ''}
        description={detail.data ? `${actionText(t, detail.data)} · ${t.config.versionMeta(detail.data.created_by_email || t.config.someone, fmtDateTime(lang, detail.data.created_at))}` : undefined}
        className="sm:max-w-3xl"
        footer={
          <>
            {detail.data && <CopyButton value={text} label={t.common.copy} />}
            {canWrite && version !== null && version !== current && (
              <Button variant="primary" onClick={() => onRollback(version)}>
                <RotateCcw />
                {t.config.rollback}
              </Button>
            )}
          </>
        }
      >
        {detail.isError ? (
          <ErrorState error={detail.error} onRetry={() => detail.refetch()} />
        ) : !detail.data ? (
          <Skeleton className="h-40 w-full" />
        ) : (
          <pre className="max-h-[55vh] overflow-auto rounded-lg border border-border-light bg-fill-weak p-3 font-mono text-xs leading-5 text-title scrollbar-thin">
            {text}
          </pre>
        )}
      </DialogContent>
    </Dialog>
  )
}
