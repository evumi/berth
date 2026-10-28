import * as React from 'react'
import { createFileRoute, useNavigate } from '@tanstack/react-router'
import { useInfiniteQuery, useMutation, useQuery, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { Braces, CircleCheck, CircleX, Eye, FileDiff, History, RotateCcw, Undo2 } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { ConfigDocument, ConfigVersion, ConfigWarning, Environment } from '@/lib/types'
import {
  CONFIG_MAX_BYTES,
  CONFIG_SNIPPET,
  type ConfigProblem,
  type JsonObject,
  pretty,
  sameDocument,
  validateConfig,
} from '@/lib/config'
import { cn, fmtBytes } from '@/lib/utils'
import { errorText, fmtDateTime, relTime, useLang, useT } from '@/i18n'
import type { Messages } from '@/i18n/zh'
import { can, toastError, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { CopyButton, ErrorState, PageHeader, Segmented } from '@/components/common'
import { CodeEditor, type EditorMarker } from '@/components/code-editor'
import { CodeBlock } from '@/components/code-block'
import { JsonDiffView } from '@/components/json-diff-view'
import { jsonErrorLine, lineAt } from '@/lib/code-edit'
import { EnvTabs } from '@/components/env-tabs'
import { CapabilityViews } from '@/components/capability-views'
import { envLabel, visibleEnvs } from '@/components/preview'
import { ConfirmDialog } from '@/components/confirm'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Callout, EmptyState, Skeleton, toast } from '@/components/ui/feedback'
import { Tooltip } from '@/components/ui/menu'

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
      {env && <ConfigEditor key={env.id} org={org} project={projectId} env={env} canWrite={canWrite} />}
    </>
  )
}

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
  const [view, setView] = React.useState<'edit' | 'history' | 'docs'>('edit')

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
    <CapabilityViews value={view} onChange={setView} label={t.config.title} options={[
      { value: 'edit', label: <>{t.config.editTab}{dirty && <span aria-hidden className="size-1.5 rounded-full bg-warning" />}</> },
      { value: 'history', label: t.config.history },
      { value: 'docs', label: t.capabilityViews.documentation },
    ]}>
      {view === 'docs' && <ConfigUsage />}
      {view === 'history' && <HistorySection
        org={org}
        project={project}
        env={env}
        current={base.version}
        currentDoc={stored}
        canWrite={canWrite}
        onRolledBack={(d) => { applySaved(d, t.config.rolledBack(d.version)); setView('edit') }}
        onError={onWriteError}
      />}
      {view === 'edit' && <>
      <Callout>{t.config.notSecrets}</Callout>
      {!canWrite && <Callout>{t.config.readonly}</Callout>}
      {base.version === 0 && <EmptyIntro onUsage={() => setView('docs')} />}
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
        <CodeEditor
          value={text}
          onChange={setText}
          language="json"
          readOnly={!canWrite}
          aria-label={t.config.editorLabel(envName)}
          markers={v.ok ? undefined : problemMarkers(t, text, v.problem)}
          showMarkerList={false}
          minLines={12}
          maxLines={28}
          testId="config-editor"
          dot={!v.ok ? 'removed' : dirty ? 'changed' : 'neutral'}
          title={envName}
          filename="config.json"
          headerActions={
            canWrite && (
              <>
                <IconAction label={t.config.format} disabled={!v.ok} onClick={() => v.ok && setText(pretty(v.value))}>
                  <Braces />
                </IconAction>
                <IconAction label={t.config.discard} disabled={!dirty} onClick={() => setText(pretty(stored))}>
                  <Undo2 />
                </IconAction>
              </>
            )
          }
        />
        <div className="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between">
          <EditorStatus t={t} problem={v.ok ? undefined : v.problem} line={v.ok ? undefined : problemMarkers(t, text, v.problem)?.[0]?.line} size={v.ok ? v.size : undefined} />
          {canWrite && (
            <div className="flex flex-wrap gap-2 max-sm:[&>*]:flex-1">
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
          beforeLabel={base.version > 0 ? t.config.versionLabel(base.version) : t.config.emptyDocument}
          nextVersion={base.version + 1}
          saving={save.isPending}
          onSave={() => save.mutate(v.value)}
        />
      )}

      </>}
    </CapabilityViews>
  )
}

/** Where a problem sits in the text, for the editor's gutter marker. */
function problemMarkers(t: Messages, text: string, p: ConfigProblem): EditorMarker[] | undefined {
  let line: number | undefined
  if (p.kind === 'parse') line = jsonErrorLine(text, p.message)
  else if (p.kind === 'badKey') {
    const at = text.indexOf(JSON.stringify(p.key))
    line = at >= 0 ? lineAt(text, at) : undefined
  } else if (p.kind === 'notObject') line = 1
  return line ? [{ line, message: problemText(t, p) }] : undefined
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

function EditorStatus({ t, problem, line, size }: { t: Messages; problem?: ConfigProblem; line?: number; size?: number }) {
  if (problem)
    return (
      <p role="status" className="flex min-w-0 items-start gap-1.5 font-desc text-sm text-danger-fg [overflow-wrap:anywhere]" data-testid="config-problem">
        <CircleX className="mt-0.5 size-4 shrink-0" aria-hidden />
        <span>
          {line !== undefined && <span className="mr-1.5 font-medium tabular-nums">{t.editor.line(line)}</span>}
          {problemText(t, problem)}
        </span>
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

function EmptyIntro({ onUsage }: { onUsage: () => void }) {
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
      <Button size="sm" className="self-start" onClick={onUsage}>{t.config.howTitle}</Button>
    </Card>
  )
}

function ConfigUsage() {
  const t = useT()
  return (
    <section aria-labelledby="cfg-usage" className="flex flex-col gap-2">
      <h2 id="cfg-usage" className="text-lg font-medium text-title">{t.config.howTitle}</h2>
      <p className="font-desc text-sm text-description">{t.config.howBody}</p>
      <CodeBlock code={CONFIG_SNIPPET} language="javascript" label="JavaScript" testId="config-snippet" />
      <p className="font-desc text-sm text-description">{t.config.howEtag}</p>
    </section>
  )
}

function ReviewDialog({
  open,
  onOpenChange,
  envName,
  before,
  after,
  beforeLabel,
  nextVersion,
  saving,
  onSave,
}: {
  open: boolean
  onOpenChange: (v: boolean) => void
  envName: string
  before: JsonObject
  after: JsonObject
  beforeLabel: string
  nextVersion: number
  saving: boolean
  onSave: () => void
}) {
  const t = useT()
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        title={t.config.reviewTitle}
        description={t.config.reviewBody(envName)}
        className="sm:max-w-5xl"
        footer={
          <>
            <Button onClick={() => onOpenChange(false)}>{t.common.cancel}</Button>
            <Button variant="primary" loading={saving} onClick={onSave}>
              {t.config.saveVersion(nextVersion)}
            </Button>
          </>
        }
      >
        <JsonDiffView before={before} after={after} beforeLabel={beforeLabel} afterLabel={t.config.yourEdits} testId="config-diff" />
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
  currentDoc,
  canWrite,
  onRolledBack,
  onError,
}: {
  org: string
  project: string
  env: Environment
  current: number
  currentDoc: JsonObject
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
        currentDoc={currentDoc}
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
  currentDoc,
  canWrite,
  onClose,
  onRollback,
}: {
  org: string
  project: string
  env: string
  version: number | null
  current: number
  currentDoc: JsonObject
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
  const [view, setView] = React.useState<'doc' | 'compare'>('doc')
  React.useEffect(() => setView('doc'), [version])
  const comparable = version !== null && version !== current
  return (
    <Dialog open={version !== null} onOpenChange={(o) => !o && onClose()}>
      <DialogContent
        title={version !== null ? t.config.versionTitle(version) : ''}
        description={detail.data ? `${actionText(t, detail.data)} · ${t.config.versionMeta(detail.data.created_by_email || t.config.someone, fmtDateTime(lang, detail.data.created_at))}` : undefined}
        className={view === 'compare' && comparable ? 'sm:max-w-5xl' : 'sm:max-w-3xl'}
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
          <div className="flex flex-col gap-3">
            {comparable && (
              <Segmented<'doc' | 'compare'>
                size="sm"
                value={view}
                onChange={setView}
                aria-label={t.config.viewMode}
                options={[
                  { value: 'doc', label: t.config.viewDocument },
                  { value: 'compare', label: t.config.viewCompare(current) },
                ]}
              />
            )}
            {view === 'compare' && comparable ? (
              <JsonDiffView
                before={detail.data.document as JsonObject}
                after={currentDoc}
                beforeLabel={t.config.versionLabel(version ?? 0)}
                afterLabel={t.config.currentVersion(current)}
                testId="config-version-diff"
              />
            ) : (
              <CodeEditor
                value={text}
                language="json"
                readOnly
                aria-label={t.config.versionTitle(version ?? 0)}
                minLines={6}
                maxLines={22}
                testId="config-version"
                title={t.config.versionLabel(version ?? 0)}
                filename="config.json"
              />
            )}
          </div>
        )}
      </DialogContent>
    </Dialog>
  )
}

/** An icon-only action in an editor header, with its name as tooltip and accessible label. */
function IconAction({ label, disabled, onClick, children }: { label: string; disabled?: boolean; onClick: () => void; children: React.ReactNode }) {
  return (
    <Tooltip content={label}>
      <Button size="icon-sm" variant="ghost" aria-label={label} disabled={disabled} onClick={onClick}>
        {children}
      </Button>
    </Tooltip>
  )
}
