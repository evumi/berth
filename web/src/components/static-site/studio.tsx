import * as React from 'react'
import { Link, useBlocker, useNavigate } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ArrowLeft, ArrowUpRight, Plus, Rocket, RotateCcw, ScanLine, Trash2 } from 'lucide-react'
import { useT, errorText } from '@/i18n'
import { useArtifacts } from '@/i18n/artifacts'
import { api, ApiError } from '@/lib/api'
import { qk } from '@/lib/queries'
import {
  changeFile,
  editableFile,
  embedCode,
  initialFile,
  patchFiles,
  validNewFile,
  type Draft,
} from '@/lib/artifacts'
import { cn, safeHttpUrl } from '@/lib/utils'
import { parserFor } from '@/lib/worker-language/format-parser'
import {
  WorkbenchPanes,
  WorkbenchToolbar,
  WorkbenchEditor,
  WorkbenchExplorer,
  toolbarButton,
  type WorkspacePane,
} from '../worker/workbench'
import { WorkerEditor } from '../worker/editor'
import { useWorkerPanels } from '../worker/panels'
import { StaticFilesCard } from './workbench'
import { envLabel } from '../preview'
import { useServiceEnv } from '../service-ctx'
import { canDeployEnv, shouldQueryReleasePolicy, useEffectiveProjectRole } from '../shell'
import { useReleaseGate } from '../release'
import { CopyButton, ErrorState, Segmented } from '../common'
import { Button } from '../ui/button'
import { Dialog, DialogContent } from '../ui/dialog'
import { Input, Field, NativeSelect } from '../ui/input'
import { Callout, EmptyState, Skeleton, toast } from '../ui/feedback'
import { useWorkerText } from '../worker/text'
import { ArtifactPreview, useSnapshotText } from './artifact-preview'

const toolIcon = 'rounded-[6px] max-sm:size-10'

export function ArtifactStudio({ live, url }: { live: string; url?: string }) {
  const { org, svc, env } = useServiceEnv()
  const role = useEffectiveProjectRole(org, svc.project_id)
  const gate = useReleaseGate(org, svc.project_id, shouldQueryReleasePolicy(role, env.kind, false))
  const writable =
    canDeployEnv(role, env.kind, gate.effectivePolicy) && !svc.paused && env.status !== 'pending_approval'
  const [pinned, setPinned] = React.useState<string>()
  const base = pinned ?? live
  const snapshot = useQuery({
    queryKey: ['org', org, 'deployment', base, 'static-files'],
    queryFn: () => api.staticFiles(org, base),
    staleTime: Infinity,
  })
  if (snapshot.isPending) return <Skeleton className="h-80" />
  if (snapshot.error) return <ErrorState error={snapshot.error} onRetry={() => void snapshot.refetch()} />
  return (
    <Workspace
      key={base}
      {...{ base, live, url, writable }}
      files={snapshot.data.files}
      onDirty={(dirty) => setPinned(dirty ? base : undefined)}
    />
  )
}

type StudioProps = {
  base: string
  live: string
  url?: string
  writable: boolean
  files: Awaited<ReturnType<typeof api.staticFiles>>['files']
  onDirty: (dirty: boolean) => void
}
function Workspace({ base, live, url, writable, files, onDirty }: StudioProps) {
  const { org, svc, env, envs } = useServiceEnv()
  const t = useT()
  const w = t.staticSite.workbench
  const a = useArtifacts()
  const worker = useWorkerText()
  const panels = useWorkerPanels('berth.artifact.panels.v1')
  const [pane, setPane] = React.useState<WorkspacePane>('code')
  const [mode, setMode] = React.useState<'studio' | 'files'>('studio')
  const [cursor, setCursor] = React.useState([1, 1])
  const [search, setSearch] = React.useState('')
  const [limit, setLimit] = React.useState(250)
  const [selected, setSelected] = React.useState(() => initialFile(files))
  const [draft, setDraft] = React.useState<Draft>(new Map())
  const [dialog, setDialog] = React.useState<'add' | 'publish'>()
  const [path, setPath] = React.useState('')
  const [message, setMessage] = React.useState('')
  const [formatting, setFormatting] = React.useState(false)
  const qc = useQueryClient()
  const navigate = useNavigate()
  const sizes = React.useMemo(() => new Map(files.map((f) => [f.path, f.size])), [files])
  const paths = React.useMemo(() => [...new Set([...sizes.keys(), ...draft.keys()])].sort(), [sizes, draft])
  const available = React.useMemo(() => new Set(paths), [paths])
  const matches = React.useMemo(
    () => paths.filter((p) => p.toLowerCase().includes(search.toLowerCase())),
    [paths, search],
  )
  const visible = React.useMemo(() => matches.slice(0, limit).map((path) => ({ path })), [matches, limit])
  const dirty = draft.size > 0
  const blocker = useBlocker({
    shouldBlockFn: () => dirty,
    disabled: !dirty,
    withResolver: true,
    enableBeforeUnload: dirty,
  })
  const saved = sizes.has(selected)
  const editable = editableFile(selected, sizes.get(selected))
  const deleted = draft.get(selected) === null
  const file = useSnapshotText(org, base, selected, saved && editable && !deleted)
  const text = draft.get(selected) ?? file.data
  const parserPath = /\.svg$/i.test(selected) ? 'file.html' : selected
  const canFormat = !!text && !!parserFor(parserPath, text)
  const embed = embedCode(url)
  function update(next: Draft) {
    setDraft(next)
    onDirty(next.size > 0)
  }
  function change(value: string | null) {
    update(changeFile(draft, selected, value, file.data, saved))
    if (value === null && !saved) setSelected(initialFile(files))
  }
  function restore() {
    const next = new Map(draft)
    next.delete(selected)
    update(next)
    if (!saved) setSelected(initialFile(files))
  }
  async function format() {
    if (!text) return
    setFormatting(true)
    try {
      const { formatScript } = await import('@/lib/worker-language/client')
      change(await formatScript(text, new AbortController().signal, parserPath))
    } catch {
      toast(a.formatError)
    } finally {
      setFormatting(false)
    }
  }
  const publish = useMutation({
    mutationFn: () =>
      api.patchStatic(org, svc.id, {
        ...patchFiles(draft),
        base_deployment_id: base,
        environment_id: env.id,
        message: message.trim(),
      }),
    onSuccess: (d) => {
      setDialog(undefined)
      update(new Map())
      setMessage('')
      for (const queryKey of [
        qk.services(org, svc.project_id),
        qk.deployments(org, svc.id, env.id),
        qk.artifacts(org),
        qk.quota(org),
        qk.pendingApprovals(org),
      ])
        void qc.invalidateQueries({ queryKey })
      if (d.unchanged) {
        toast(w.unchanged)
        return
      }
      void navigate({
        to: '/o/$org/services/$service/deployments/$deployment',
        params: { org, service: svc.id, deployment: d.deployment_id || d.id },
        search: env.kind === 'production' ? {} : { env: env.id },
        ignoreBlocker: true,
      })
    },
    onError: () => void qc.invalidateQueries({ queryKey: qk.services(org, svc.project_id) }),
  })
  const conflict =
    live !== base || (publish.error instanceof ApiError && publish.error.code === 'version_conflict')
  const valid = validNewFile(path.trim(), paths)
  const hasFiles = paths.some((p) => draft.get(p) !== null)
  const pending = publish.isPending || formatting
  const canEdit = writable && !pending
  const canPublish = canEdit && dirty && !conflict && hasFiles
  const href = safeHttpUrl(url)
  function openPublish() {
    if (!canPublish) return
    publish.reset()
    setDialog('publish')
  }
  function select(path: string) {
    setSelected(path)
    setPane('code')
  }
  const ready = !deleted && editable && !file.error && text !== undefined
  return (
    <div
      className="flex h-full min-h-0 min-w-0 flex-col overflow-hidden bg-surface"
      data-testid="artifact-workbench"
    >
      <WorkbenchToolbar className="max-sm:h-auto max-sm:min-h-14 max-sm:flex-wrap max-sm:gap-1 max-sm:py-1">
        <Link
          to="/o/$org/services/$service"
          params={{ org, service: svc.id }}
          search={env.kind === 'production' ? {} : { env: env.id }}
          title={t.nav.backTo(svc.name)}
          aria-label={t.nav.backTo(svc.name)}
          className="flex size-8 max-sm:size-10 shrink-0 items-center justify-center rounded-[6px] text-description hover:bg-fill-weak hover:text-title"
        >
          <ArrowLeft className="size-4" />
        </Link>
        <h1 className="sr-only min-w-0 truncate text-xs font-medium text-title lg:not-sr-only lg:mr-2 lg:text-xs">
          {svc.name}
        </h1>
        <Segmented
          size="sm"
          aria-label={w.files}
          className="mr-auto rounded-[6px] border-0 max-sm:h-11 [&_button]:rounded-[5px] [&_button]:px-2 [&_button]:text-xs"
          value={mode}
          onChange={setMode}
          options={[
            { value: 'studio', label: a.studio },
            { value: 'files', label: a.fileList },
          ]}
        />
        {!writable && <span className="hidden text-xs text-description md:inline">{worker.readOnly}</span>}
        {envs.length > 1 && (
          <NativeSelect
            inputSize="sm"
            aria-label={t.service.environment}
            value={env.id}
            className="w-24 shrink rounded-[6px] text-xs max-sm:order-last max-sm:w-full max-sm:[&_button]:h-10"
            onChange={(e) => void navigate({ to: '.', search: { env: e.target.value } })}
          >
            {envs.map((e) => (
              <option key={e.id} value={e.id}>
                {envLabel(t, e)}
              </option>
            ))}
          </NativeSelect>
        )}
        {href && (
          <Button asChild className={toolIcon} size="icon-sm" variant="ghost">
            <a href={href} target="_blank" rel="noreferrer" title={a.open} aria-label={a.open}>
              <ArrowUpRight />
            </a>
          </Button>
        )}
        {embed && (
          <span title={a.embed}>
            <CopyButton value={embed} ariaLabel={a.embed} className={toolIcon} />
          </span>
        )}
        {writable && (
          <Button
            size="sm"
            variant="primary"
            className={cn(toolbarButton, 'max-sm:size-10')}
            aria-label={a.publish}
            title={a.publish}
            loading={publish.isPending}
            disabled={!canPublish}
            onClick={openPublish}
          >
            <Rocket />
            <span className="hidden sm:inline">
              {a.publish}
              {dirty && ` (${draft.size})`}
            </span>
          </Button>
        )}
      </WorkbenchToolbar>
      {conflict && <Callout>{a.conflict}</Callout>}
      {!hasFiles && <Callout>{a.lastFile}</Callout>}
      {mode === 'files' && (
        <div className="min-h-0 flex-1 overflow-auto p-4 sm:p-6">
          <StaticFilesCard key={live} org={org} deployment={live} />
        </div>
      )}
      <div
        className={cn('min-h-0 min-w-0 flex-1 flex-col overflow-hidden', mode === 'studio' ? 'flex' : 'hidden')}
      >
        <WorkbenchPanes
          panels={panels}
          pane={pane}
          onSelect={setPane}
          title={a.studio}
          sideLabel={a.preview}
          resizeSide={a.resizePreview}
          explorer={
            <>
              <WorkbenchExplorer
                files={visible}
                changes={draft}
                selected={selected}
                search={search}
                onSearch={(q) => {
                  setSearch(q)
                  setLimit(250)
                }}
                onSelect={(p) => {
                  if (!pending) select(p)
                }}
                action={
                  writable && (
                    <Button
                      size="icon-sm"
                      variant="ghost"
                      className={toolIcon}
                      disabled={!canEdit}
                      onClick={() => {
                        setPath('')
                        setDialog('add')
                      }}
                      aria-label={a.newFile}
                      title={a.newFile}
                    >
                      <Plus />
                    </Button>
                  )
                }
              />
              {matches.length > limit && (
                <Button
                  className="rounded-[6px] text-xs max-sm:h-10"
                  variant="ghost"
                  size="sm"
                  onClick={() => setLimit((l) => l + 250)}
                >
                  {w.more}
                </Button>
              )}
            </>
          }
          side={mode === 'studio' && <ArtifactPreview {...{ org, base, draft, paths, sizes, selected }} />}
        >
          <div className="flex h-full min-h-0 min-w-0 flex-col overflow-hidden">
            <WorkbenchEditor
              path={selected}
              cursor={cursor}
              dirty={dirty}
              status={<span className="hidden truncate sm:inline">{envLabel(t, env)}</span>}
              actions={
                <>
                  {writable && canFormat && !deleted && (
                    <Button
                      size="icon-sm"
                      variant="ghost"
                      className={toolIcon}
                      title={a.format}
                      aria-label={a.format}
                      loading={formatting}
                      disabled={!canEdit}
                      onClick={() => void format()}
                    >
                      <ScanLine />
                    </Button>
                  )}
                  {draft.has(selected) && (
                    <Button
                      size="icon-sm"
                      variant="ghost"
                      className={toolIcon}
                      aria-label={a.restore}
                      title={a.restore}
                      disabled={pending}
                      onClick={restore}
                    >
                      <RotateCcw />
                    </Button>
                  )}
                  {writable && !deleted && (
                    <Button
                      size="icon-sm"
                      variant="ghost"
                      className={toolIcon}
                      title={worker.deleteFile}
                      aria-label={worker.deleteFile}
                      disabled={!canEdit}
                      onClick={() => change(null)}
                    >
                      <Trash2 />
                    </Button>
                  )}
                </>
              }
            >
              {!ready &&
                (deleted ? (
                  <EmptyState icon={Trash2} title={a.deleted} />
                ) : !editable || file.error instanceof TypeError ? (
                  <Callout>{a.binary}</Callout>
                ) : file.error ? (
                  <ErrorState error={file.error} onRetry={() => void file.refetch()} />
                ) : (
                  <Skeleton className="h-full rounded-none" />
                ))}
              <div className={ready ? 'h-full' : 'hidden'}>
                <WorkerEditor
                  projectKey={`${org}/${svc.id}/${base}`}
                  plain
                  hideLanguageStatus
                  suspended={!ready}
                  availablePaths={available}
                  path={selected}
                  value={text ?? ''}
                  label={selected}
                  readOnly={!canEdit}
                  onChange={(value) => change(value)}
                  onNavigate={(target) => select(target.path)}
                  onSave={openPublish}
                  onCursor={(line, col) => setCursor([line, col])}
                />
              </div>
            </WorkbenchEditor>
          </div>
        </WorkbenchPanes>
      </div>
      <Dialog
        open={!!dialog}
        onOpenChange={(open) => {
          if (!open && !publish.isPending) setDialog(undefined)
        }}
      >
        <DialogContent title={dialog === 'add' ? a.newFile : a.publish} dismissible={!publish.isPending}>
          {dialog === 'add' ? (
            <form
              className="flex flex-col gap-4"
              onSubmit={(e) => {
                e.preventDefault()
                if (!valid || !canEdit) return
                const name = path.trim()
                update(changeFile(draft, name, ''))
                setSearch('')
                setLimit(Math.max(limit, paths.filter((p) => p < name).length + 1))
                select(name)
                setDialog(undefined)
              }}
            >
              <Field label={a.filePath} htmlFor="artifact-path" error={path && !valid ? a.invalid : undefined}>
                <Input
                  id="artifact-path"
                  value={path}
                  onChange={(e) => setPath(e.target.value)}
                  placeholder="assets/main.js"
                  required
                />
              </Field>
              <Button className="self-end" variant="primary" disabled={!valid || !canEdit}>
                {a.newFile}
              </Button>
            </form>
          ) : (
            <form
              className="flex flex-col gap-4"
              onSubmit={(e) => {
                e.preventDefault()
                if (canEdit && !conflict) publish.mutate()
              }}
            >
              <ul className="max-h-48 overflow-auto rounded-lg bg-fill-weak p-3 font-mono text-sm text-body">
                {[...draft].map(([name, value]) => (
                  <li key={name} className="[overflow-wrap:anywhere]">
                    {value === null ? '−' : sizes.has(name) ? '~' : '+'} {name}
                  </li>
                ))}
              </ul>
              <Field label={w.message} htmlFor="artifact-message">
                <Input
                  id="artifact-message"
                  value={message}
                  onChange={(e) => setMessage(e.target.value)}
                  disabled={pending}
                />
              </Field>
              {(conflict || publish.error) && (
                <Callout tone="danger">{conflict ? a.conflict : errorText(t, publish.error)}</Callout>
              )}
              <Button
                className="self-end"
                variant="primary"
                disabled={!canEdit || conflict}
                loading={publish.isPending}
              >
                {a.publish}
              </Button>
            </form>
          )}
        </DialogContent>
      </Dialog>
      <Dialog
        open={blocker.status === 'blocked'}
        onOpenChange={(open) => {
          if (!open && blocker.status === 'blocked') blocker.reset()
        }}
      >
        <DialogContent
          title={worker.leaveTitle}
          description={worker.leaveBody}
          footer={
            <>
              <Button onClick={() => blocker.status === 'blocked' && blocker.reset()}>{worker.stay}</Button>
              <Button variant="danger" onClick={() => blocker.status === 'blocked' && blocker.proceed()}>
                {worker.discard}
              </Button>
            </>
          }
        />
      </Dialog>
    </div>
  )
}
