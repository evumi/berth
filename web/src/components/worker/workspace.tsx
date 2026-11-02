import * as React from 'react'
import { Link, useBlocker } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ArrowLeft, Braces, FileCode2, MoreHorizontal, Package, Pencil, Plus, Rocket, Save, Search, Trash2, X } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { cn } from '@/lib/utils'
import { formattedSource, sourceForSave, sourceProvenances, renameProvenance } from '@/lib/worker-format'
import { errorText, useT } from '@/i18n'
import { appEntryFile, fileLanguage, functionTemplate, interceptorTemplate, sourceFingerprint, sourceOf, validAppPath, validDependency, validWorkerPath, workerApi, workerKeys, type WorkerDocument, type WorkerSource, type WorkerVersion } from '@/lib/worker'
import { can, useOrgRole } from '../shell'
import { Button } from '../ui/button'
import { Dialog, DialogContent } from '../ui/dialog'
import { EnvironmentScopeTabs } from '../capability-env-tabs'
import { Field, Input } from '../ui/input'
import { Menu, MenuContent, MenuItem, MenuTrigger } from '../ui/menu'
import { Skeleton, toast } from '../ui/feedback'
import { PanelSeparator, useWorkerPanels } from './panels'
import { MIN_EXPANDED_HEIGHT, panelDefaults } from './panel-sizes'
import { WorkerFiles } from './files'
import { WorkerEditor } from './editor'
import { WorkerDebugger } from './debugger'
import { WorkerActivity } from './activity'
import { WorkerDeclaration } from './declaration'
import { useWorkerText } from './text'
import type { LanguageDeclaration, LanguageDefinition } from '@/lib/worker-language/protocol'

export function WorkerWorkspace({ org, project }: { org: string; project: string }) {
  const w = useWorkerText()
  const t = useT()
  const writable = can(useOrgRole(org), 'member')
  const projectInfo = useQuery(q.project(org, project))
  const projectName = projectInfo.data?.name ?? project
  const document = useQuery({ queryKey: workerKeys.document(org, project), queryFn: () => workerApi.get(org, project), retry: false })
  if (document.isPending) return <div className="flex h-full min-h-0 flex-col overflow-hidden bg-surface" aria-label={w.creating}><header className="flex h-12 shrink-0 items-center gap-2 border-b border-border-light px-3"><WorkerHeading org={org} project={project} name={projectName} /></header><div className="grid min-h-0 flex-1 grid-cols-[220px_1fr] gap-px bg-border-light"><Skeleton className="h-full rounded-none" /><Skeleton className="h-full rounded-none" /></div></div>
  if (document.isError) {
    if (document.error instanceof ApiError && document.error.status === 404) return <div className="flex h-full min-h-0 flex-col overflow-hidden bg-surface"><header className="flex h-12 shrink-0 items-center gap-2 border-b border-border-light px-3"><WorkerHeading org={org} project={project} name={projectName} /></header><section className="flex min-h-0 flex-1 flex-col items-start justify-center gap-4 overflow-auto p-6 sm:p-10"><Braces className="size-8 text-helper" /><h1 className="text-2xl font-medium text-title">{w.emptyTitle}</h1>{writable && <Button asChild size="sm" variant="primary"><Link to="/o/$org/projects/$project/new" params={{ org, project }}>{t.newFunction.title}</Link></Button>}</section></div>
    return <div className="flex h-full min-h-0 flex-col overflow-hidden bg-surface"><header className="flex h-12 shrink-0 items-center gap-2 border-b border-border-light px-3"><WorkerHeading org={org} project={project} name={projectName} /></header><div role="alert" className="flex min-h-0 flex-1 items-center justify-center gap-3 overflow-auto p-6 text-danger-fg">{errorText(t, document.error)}<Button size="sm" className="rounded-[6px] text-xs" onClick={() => document.refetch()}>{w.retry}</Button></div></div>
  }
  return <PreparedWorkbench key={`${org}/${project}/${document.data.service.id}`} org={org} project={project} projectName={projectName} document={document.data} writable={writable} />
}

function WorkerHeading({ org, project, name }: { org: string; project: string; name: string }) {
  const w = useWorkerText()
  return <>
    <Link to="/o/$org/projects/$project" params={{ org, project }} aria-label={w.backProject} title={w.backProject} className="flex size-8 shrink-0 items-center justify-center rounded-[6px] text-description hover:bg-fill-weak hover:text-title"><ArrowLeft className="size-4" /></Link>
    <div className="mr-auto flex min-w-0 items-center gap-2 text-xs">
      <span className="truncate font-medium text-title" title={name}>{name}</span>
      <span className="hidden text-disabled sm:inline" aria-hidden>/</span>
      <h1 className="sr-only shrink-0 text-description sm:not-sr-only sm:text-xs">{w.title}</h1>
    </div>
  </>
}

type WorkbenchProps = { org: string; project: string; projectName: string; document: WorkerDocument; writable: boolean }
type PreparedDocument = { document: WorkerDocument; displayed: WorkerSource }

function PreparedWorkbench(props: WorkbenchProps) {
  const w = useWorkerText()
  const [initial, setInitial] = React.useState<PreparedDocument>()
  React.useEffect(() => {
    if (initial) return
    const request = new AbortController()
    void formattedSource(props.document, request.signal).then(displayed => {
      if (!request.signal.aborted) setInitial({ document: props.document, displayed })
    }, () => {})
    return () => request.abort()
  }, [props.document, initial])
  if (!initial) return <div className="flex h-full flex-col gap-3 p-4" role="status" aria-label={w.creating}><Skeleton className="h-10" /><Skeleton className="min-h-0 flex-1" /></div>
  return <Workbench {...props} initial={initial} />
}

function Workbench({ org, project, projectName, document, writable, initial }: WorkbenchProps & { initial: PreparedDocument }) {
  const w = useWorkerText()
  const t = useT()
  const qc = useQueryClient()
  const isGit = document.mode === 'git'
  const isApp = document.mode === 'app'
  const firstFile = (files: WorkerSource['files']) => isApp ? appEntryFile(files) : files.find((file) => file.path.startsWith('functions/'))?.path ?? files[0]?.path ?? ''
  const [ref, setRef] = React.useState('')
  const reloadFormat = React.useRef<AbortController | null>(null)
  React.useEffect(() => () => reloadFormat.current?.abort(), [])
  const [base, setBase] = React.useState(initial.document)
  const [editorGeneration, setEditorGeneration] = React.useState(0)
  const [draft, setDraft] = React.useState<WorkerSource>(() => sourceOf(initial.displayed))
  const [provenance, setProvenance] = React.useState(() => sourceProvenances(initial.displayed, initial.document))
  const [file, setFile] = React.useState(() => firstFile(document.files))
  const [search, setSearch] = React.useState('')
  const panels = useWorkerPanels()
  const { sizes } = panels
  const [activityOpen, setActivityOpen] = React.useState<boolean | null>(null)
  const short = panels.bounds.height < MIN_EXPANDED_HEIGHT
  const activityCollapsed = activityOpen === null ? short : !activityOpen
  const activityHeight = short ? 120 : sizes.activity
  const [pane, setPane] = React.useState<'explorer' | 'code' | 'debug'>('code')
  const [cursor, setCursor] = React.useState([1, 1])
  const [definition, setDefinition] = React.useState<LanguageDefinition>()
  const [declaration, setDeclaration] = React.useState<{ target: LanguageDefinition; declaration: LanguageDeclaration }>()
  const [envId, setEnvId] = React.useState('')
  const [fileAction, setFileAction] = React.useState<'function' | 'module' | 'interceptor' | 'file' | 'rename' | null>(null)
  const [fileName, setFileName] = React.useState('')
  const [packageOpen, setPackageOpen] = React.useState(false)
  const [packageName, setPackageName] = React.useState('')
  const [packageVersion, setPackageVersion] = React.useState('')
  const [confirm, setConfirm] = React.useState<'reload' | 'delete' | 'publish' | 'promote' | WorkerVersion | null>(null)
  const envs = useQuery({ ...q.environments(org, project), refetchInterval: 5000 })
  const availableEnvs = (envs.data?.items ?? []).filter((env) => env.status !== 'deleted')
  const activeEnvs = availableEnvs.filter((env) => env.status === 'active')
  const scopeEnvs = [availableEnvs.find((env) => env.kind === 'production'), availableEnvs.find((env) => env.kind === 'preview' && env.name === 'preview') ?? availableEnvs.find((env) => env.kind === 'preview' && !env.pr_number)].filter((env): env is NonNullable<typeof env> => !!env)
  // An app from a template deploys to production first; other Workers start in preview.
  const environment = scopeEnvs.find((env) => env.id === envId) ?? (isApp ? scopeEnvs.find((env) => env.kind === 'production') : undefined) ?? scopeEnvs.find((env) => env.kind === 'preview' && env.name === 'preview') ?? scopeEnvs.find((env) => env.kind === 'preview') ?? scopeEnvs[0]
  const deployments = useQuery({ ...q.deployments(org, document.service.id, environment?.id ?? ''), enabled: !!environment, refetchInterval: 5000 })
  // Query live deployments independently: a long run of failed builds must not hide the serving image.
  const live = useQuery({ queryKey: ['org', org, 'service', document.service.id, 'worker-live'], queryFn: () => api.deploymentPage(org, document.service.id, { status: ['live'], limit: 100 }), refetchInterval: 5000 })
  const allDeployments = live.data?.items ?? []
  const envDeployments = [...(deployments.data?.items ?? []), ...allDeployments.filter((d) => d.environment_id === environment?.id && !deployments.data?.items.some((item) => item.id === d.id))]
  const serving = environment?.status === 'active' && allDeployments.some((d) => d.environment_id === environment?.id)
  const saveSource = React.useMemo(() => sourceForSave(draft, provenance), [draft, provenance])
  const dirty = !isGit && sourceFingerprint(saveSource) !== sourceFingerprint(base)
  const selected = draft.files.find((f) => f.path === file)
  const production = activeEnvs.find((env) => env.kind === 'production')
  const previewIds = new Set(activeEnvs.filter((env) => env.kind === 'preview').map((env) => env.id))
  const promotable = allDeployments.find((d) => d.status === 'live' && previewIds.has(d.environment_id) && (environment?.kind !== 'preview' || d.environment_id === environment.id) && (isGit || d.commit_sha === base.revision))
  const blocker = useBlocker({ shouldBlockFn: ({ current, next }) => dirty && current.pathname !== next.pathname, disabled: !dirty, withResolver: true, enableBeforeUnload: dirty })

  function accept(doc: WorkerDocument, displayed: WorkerSource, preserveHistory = false) { if (!preserveHistory) { setProvenance(sourceProvenances(displayed, doc)); setEditorGeneration(n => n + 1) } setBase(doc); setDraft(sourceOf(displayed)); setFile((path) => doc.files.some((f) => f.path === path) ? path : doc.files[0]?.path ?? '') }
  React.useEffect(() => {
    if (dirty || document.revision === base.revision) return
    const request = new AbortController()
    void formattedSource(document, request.signal).then(displayed => {
      if (!request.signal.aborted) accept(document, displayed)
    }, () => {})
    // Any intervening edit or newer server revision cancels the replacement.
    return () => request.abort()
  }, [document, base.revision, dirty, draft])
  const save = useMutation({ mutationFn: async () => ({ doc: await workerApi.save(org, project, { ...saveSource, revision: base.revision }), displayed: sourceOf(draft) }), onSuccess: ({ doc, displayed }) => {
    accept(doc, displayed, true); qc.setQueryData(workerKeys.document(org, project), doc)
    void qc.invalidateQueries({ queryKey: workerKeys.versions(org, project) })
    toast(w.saved)
  } })
  const publish = useMutation({ mutationFn: (promote: boolean) => workerApi.deploy(org, project, {
    environment_id: (promote ? production?.id : environment?.id) ?? '', ...(isGit ? (!promote && ref.trim() ? { ref: ref.trim() } : {}) : { revision: base.revision }),
    ...(promote && promotable ? { source_deployment_id: promotable.id } : {}),
  }), onSuccess: () => { toast(w.deploying); void deployments.refetch(); void live.refetch(); void qc.invalidateQueries({ queryKey: qk.services(org, project) }) } })
  const resume = useMutation({ mutationFn: () => environment?.status === 'archived' ? api.resumeEnvironment(org, environment.id) : api.wakeEnvironment(org, environment!.id), onSuccess: () => { void envs.refetch(); void deployments.refetch(); void live.refetch() } })
  const reload = useMutation({ mutationFn: async () => { reloadFormat.current?.abort(); const request = new AbortController(); reloadFormat.current = request; const doc = await workerApi.get(org, project); return { doc, displayed: await formattedSource(doc, request.signal) } }, onSuccess: ({ doc, displayed }) => { accept(doc, displayed); save.reset(); qc.setQueryData(workerKeys.document(org, project), doc) } })
  const busy = save.isPending || reload.isPending
  const editable = writable && !busy && !isGit
  const fileValid = (isApp ? validAppPath : validWorkerPath)(fileName.trim()) && !draft.files.some((f) => f.path.toLowerCase() === fileName.trim().toLowerCase() && !(fileAction === 'rename' && f.path === file))
  function openFile(action: NonNullable<typeof fileAction>) { setFileAction(action); setFileName(action === 'rename' ? file : action === 'file' ? (file.includes('/') ? file.slice(0, file.lastIndexOf('/') + 1) : 'src/') : action === 'interceptor' ? '__interceptor__.ts' : action === 'module' ? 'lib/utils.ts' : 'functions/hello.ts') }
  function applyFile() {
    if (!fileValid || !editable) return
    const path = fileName.trim()
    setProvenance(p => fileAction === 'rename' ? renameProvenance(p, file, path) : new Map([...p].filter(([key]) => key !== path)))
    setDraft((d) => ({ ...d, files: fileAction === 'rename' ? d.files.map((f) => f.path === file ? { ...f, path } : f) : [...d.files, { path, content: fileAction === 'file' ? '' : fileAction === 'interceptor' ? interceptorTemplate : fileAction === 'module' ? 'export const greeting = "Hello from Berth"\n' : functionTemplate }] }))
    setFile(path); setFileAction(null); setPane('code')
  }
  function restore(version: WorkerVersion) { setProvenance(sourceProvenances(version, version)); setDraft({ ...sourceOf(version), database: base.database }); setFile(firstFile(version.files)); toast(w.restoreHint) }
  function confirmAction() {
    const action = confirm; setConfirm(null)
    if (action === 'reload') reload.mutate()
    else if (action === 'publish' || action === 'promote') publish.mutate(action === 'promote')
    else if (action === 'delete') { setDraft((d) => ({ ...d, files: d.files.filter((f) => f.path !== file) })); setFile(draft.files.find((f) => f.path !== file)?.path ?? '') }
    else if (action) restore(action)
  }
  const conflict = save.error instanceof ApiError && save.error.status === 409
  const latestDeployment = envDeployments[0]
  const publishLabel = environment?.kind === 'production' ? w.publish : w.publishPreview
  return <div className="flex h-full min-h-0 min-w-0 flex-col overflow-hidden bg-surface" data-testid="worker-workbench">
    <header className="flex h-14 shrink-0 items-center gap-2 border-b border-border-light px-2 sm:px-4" data-testid="worker-toolbar">
      <WorkerHeading org={org} project={project} name={projectName} />
      {!writable && <span className="hidden shrink-0 text-[11px] text-helper md:inline">{w.readOnly}</span>}
      <EnvironmentScopeTabs envs={scopeEnvs} current={environment?.id} onSelect={setEnvId} />
      {!isGit && <Button size="sm" className="w-8 rounded-[6px] p-0 text-xs sm:w-auto sm:px-3 has-[>svg:first-child]:pl-0 sm:has-[>svg:first-child]:pl-2" aria-label={w.save} title={w.save} disabled={!editable || !dirty} loading={save.isPending} onClick={() => save.mutate()}>{!save.isPending && <Save />}<span className="hidden sm:inline">{w.save}</span></Button>}
      <Button size="sm" variant="primary" className="w-8 rounded-[6px] p-0 text-xs sm:w-auto sm:px-3 has-[>svg:first-child]:pl-0 sm:has-[>svg:first-child]:pl-2" aria-label={publishLabel} loading={publish.isPending} disabled={!writable || dirty || busy || environment?.status !== 'active'} title={dirty ? w.saveFirst : publishLabel} onClick={() => environment?.kind === 'production' ? setConfirm('publish') : publish.mutate(false)}>{!publish.isPending && <Rocket />}<span className="hidden sm:inline">{publishLabel}</span></Button>
      {production && promotable && <Button size="sm" className="hidden rounded-[6px] text-xs lg:inline-flex" disabled={!writable || dirty || publish.isPending} onClick={() => setConfirm('promote')}>{w.promote}</Button>}
      <Menu><MenuTrigger asChild><Button size="icon-sm" variant="ghost" className="rounded-[6px]" aria-label={w.settings}><MoreHorizontal /></Button></MenuTrigger><MenuContent align="end">
        {production && promotable && <MenuItem className="lg:hidden" disabled={!writable || dirty || publish.isPending} onSelect={() => setConfirm('promote')}>{w.promote}</MenuItem>}
        <MenuItem onSelect={() => dirty ? setConfirm('reload') : reload.mutate()}>{w.reload}</MenuItem>
        <MenuItem asChild><Link to="/o/$org/services/$service/variables" params={{ org, service: document.service.id }} search={{ env: environment?.id }}>{w.variables}</Link></MenuItem>
        <MenuItem asChild><Link to="/o/$org/services/$service/settings" params={{ org, service: document.service.id }}>{w.settings}</Link></MenuItem>
      </MenuContent></Menu>
    </header>
    {environment?.kind === 'preview' && environment.status !== 'active' && <div className="flex shrink-0 items-center gap-3 border-b border-border-light bg-fill-weak px-3 py-2 text-xs text-description"><span className="min-w-0 flex-1">{environment.status === 'archiving' ? t.preview.archivingBody : environment.status === 'archived' ? t.preview.archivedBody : t.preview.sleepingBody(24)}</span>{writable && ['archived', 'sleeping'].includes(environment.status) && <Button size="sm" className="shrink-0" loading={resume.isPending} onClick={() => resume.mutate()}>{environment.status === 'archived' ? t.preview.resume : t.project.wake}</Button>}</div>}
    {(resume.error || save.error || publish.error || reload.error || envs.error || deployments.error || live.error) && <div role="alert" className="flex shrink-0 items-center gap-2 border-b border-danger/20 bg-danger/5 px-3 py-2 text-xs text-danger-fg"><span className="min-w-0 flex-1">{conflict ? w.conflict : errorText(t, resume.error ?? save.error ?? publish.error ?? reload.error ?? envs.error ?? deployments.error ?? live.error)}</span>{conflict && <Button size="sm" className="rounded-[6px] text-xs" variant="ghost" onClick={() => setConfirm('reload')}>{w.reload}</Button>}</div>}
    <div className={cn("h-9 shrink-0 border-b border-border-light", sizes.narrow ? "flex" : "hidden")} aria-label={w.title}>{(isGit ? ['code', 'debug'] as const : ['explorer', 'code', 'debug'] as const).map((key) => <button type="button" key={key} aria-pressed={pane === key} onClick={() => setPane(key)} className={cn('flex-1 border-b-2 border-transparent text-xs text-description', pane === key && 'border-primary text-title')}>{isGit && key === 'code' ? w.source : w[key]}</button>)}</div>
    <div ref={panels.container} className="grid min-h-0 min-w-0 flex-1 overflow-hidden" style={{ gridTemplateColumns: sizes.narrow ? "minmax(0,1fr)" : isGit ? `minmax(0,1fr) 7px ${sizes.debug}px` : `${sizes.explorer}px 7px minmax(0,1fr) 7px ${sizes.debug}px`, gridTemplateRows: "minmax(0,1fr)" }} data-testid="worker-panes">
      {!isGit && <aside className={cn('min-h-0 min-w-0 flex-col overflow-auto bg-surface-medium', !sizes.narrow || pane === 'explorer' ? 'flex' : 'hidden')} aria-label={w.files} data-testid="worker-explorer">
        <div className="flex h-10 shrink-0 items-center justify-between border-b border-border-light px-3 text-xs font-medium text-subtitle" data-testid="worker-explorer-heading">{w.files}<Menu><MenuTrigger asChild><Button size="icon-sm" variant="ghost" className="rounded-[6px]" disabled={!editable} aria-label={w.addFile}><Plus /></Button></MenuTrigger><MenuContent>{isApp ? <MenuItem onSelect={() => openFile('file')}><FileCode2 />{w.addAppFile}</MenuItem> : <><MenuItem onSelect={() => openFile('function')}><FileCode2 />{w.addFile}</MenuItem><MenuItem onSelect={() => openFile('module')}><Braces />{w.addModule}</MenuItem><MenuItem disabled={draft.files.some((f) => f.path === '__interceptor__.ts')} onSelect={() => openFile('interceptor')}><Braces />{w.addInterceptor}</MenuItem></>}</MenuContent></Menu></div>
        {isApp && <p className="mx-3 mt-2 text-[11px] leading-relaxed text-helper" data-testid="worker-app-hint">{w.appHint}</p>}
        <div className="relative m-2 shrink-0"><Search className="pointer-events-none absolute left-2 top-2.5 size-3 text-helper" /><Input inputSize="sm" aria-label={w.search} placeholder={w.search} value={search} onChange={(e) => setSearch(e.target.value)} className="rounded-[6px] pl-7 text-xs" /></div>
        <WorkerFiles files={saveSource.files} saved={base.files} selected={file} search={search} onSelect={(path) => { setFile(path); setPane('code') }} />
        {!isApp && <div className="shrink-0 border-t border-border-light">
          <div className="flex h-10 items-center gap-2 px-3 text-xs font-medium text-subtitle"><Package className="size-3.5" />{w.dependencies}<span className="font-mono text-[10px] text-helper">{Object.keys(draft.dependencies).length}</span><Button className="ml-auto rounded-[6px]" size="icon-sm" variant="ghost" disabled={!editable} aria-label={w.addDependency} onClick={() => { setPackageName(''); setPackageVersion(''); setPackageOpen(true) }}><Plus /></Button></div>
          <div className="max-h-40 overflow-auto pb-2">{!Object.keys(draft.dependencies).length && <p className="px-3 pb-1 text-[11px] text-helper">{w.noDependencies}</p>}{Object.entries(draft.dependencies).map(([name, version]) => <div key={name} className="flex h-8 items-center gap-1 px-3 text-[11px]"><span className="min-w-0 flex-1 truncate font-mono text-subtitle" title={`${name}@${version}`}>{name} <span className="text-helper">{version}</span></span><Button size="icon-sm" variant="ghost" className="rounded-[6px]" disabled={!editable} aria-label={`${w.removeDependency} ${name}`} onClick={() => setDraft((d) => { const dependencies = { ...d.dependencies }; delete dependencies[name]; return { ...d, dependencies } })}><X /></Button></div>)}</div>
        </div>}
      </aside>}
      {!isGit && !sizes.narrow && <PanelSeparator label={w.resizeExplorer} value={sizes.explorer} min={168} max={sizes.explorerMax} defaultValue={panelDefaults.explorer} onChange={(value) => panels.update('explorer', value)} onCommit={panels.commit} />}
      <section className={cn('min-h-0 min-w-0 overflow-auto', !sizes.narrow || pane === 'code' ? 'block' : 'hidden')} aria-label={w.code} data-testid="worker-editor-pane">
        <div className="flex h-full min-w-0 flex-col overflow-hidden" style={{ minHeight: activityCollapsed ? 264 : MIN_EXPANDED_HEIGHT }}>
        {isGit ? <div className="min-h-0 flex-1 overflow-auto p-5" data-testid="worker-git-source">
          <h2 className="text-sm font-medium text-title">{w.git}</h2><p className="mt-2 text-xs text-helper">{w.gitHint}</p>
          <dl className="my-5 grid gap-3 text-xs">{[[t.wizard.repoUrl, document.service.source.repo_url], [t.wizard.branch, document.service.source.branch || 'main'], [t.wizard.subdir, document.service.source.subdir || '.'], [w.commit, allDeployments.find((d) => d.environment_id === environment?.id)?.commit_sha || w.noCommit]].map(([label, value]) => <div key={label}><dt className="text-helper">{label}</dt><dd className="mt-1 break-all font-mono text-subtitle">{value}</dd></div>)}</dl>
          {writable && <Field label={w.gitRef} hint={w.gitRefHint}><Input aria-label={w.gitRef} value={ref} onChange={(event) => setRef(event.target.value)} className="font-mono" /></Field>}
        </div> : <>
        <div className="flex h-10 shrink-0 items-center gap-2 border-b border-border-light px-3 text-xs" data-testid="worker-editor-heading"><FileCode2 className="size-3.5 shrink-0 text-helper" /><span className="min-w-0 flex-1 truncate font-mono text-subtitle">{file || w.noSelection}</span>{selected && <><Button size="icon-sm" variant="ghost" className="rounded-[6px]" disabled={!editable} aria-label={w.rename} onClick={() => openFile('rename')}><Pencil /></Button><Button size="icon-sm" variant="ghost" className="rounded-[6px]" disabled={!editable || draft.files.length === 1} aria-label={w.deleteFile} onClick={() => setConfirm('delete')}><Trash2 /></Button></>}</div>
        <div className="min-h-0 min-w-0 flex-1 overflow-hidden" data-testid="worker-editor-content">{selected ? <WorkerEditor key={editorGeneration} provenance={provenance.get(file)} projectKey={`${org}/${project}`} plain={isApp} source={draft} target={definition} onNavigate={(target, declaration) => { if (target.readOnly) { if (declaration) setDeclaration({ target, declaration }); return } setDefinition(target); setFile(target.path); setPane('code') }} path={file} value={selected.content} label={w.editorLabel} readOnly={!editable} onChange={(content, baseline) => { setProvenance(p => { const next = new Map(p); if (baseline) next.set(file, baseline); else next.delete(file); return next }); setDraft((d) => ({ ...d, files: d.files.map((f) => f.path === file ? { ...f, content } : f) })) }} onSave={() => { if (editable && dirty) save.mutate() }} onCursor={(line, column) => setCursor([line, column])} /> : <p className="p-6 text-xs text-helper">{w.noSelection}</p>}</div>
        <div className="flex h-6 shrink-0 items-center gap-3 border-t border-border-light px-3 text-[10px] text-helper"><span className="mr-auto truncate">{dirty ? w.unsaved : w.saved}</span><span className="hidden truncate sm:inline" title={`${w.latestDeployment}: ${t.statusHelp[latestDeployment?.status ?? 'none']}`}>{environment?.name} · {t.status[latestDeployment?.status ?? 'none']}</span><span className="shrink-0 font-mono">{w.line} {cursor[0]}, {w.column} {cursor[1]}</span><span className="hidden sm:inline">{languageLabel(file)}</span></div>
        </>}
        {!activityCollapsed && <PanelSeparator horizontal reverse label={w.resizeActivity} value={activityHeight} min={120} max={Math.max(120, sizes.activityMax)} defaultValue={panelDefaults.activity} onChange={(value) => panels.update('activity', value)} onCommit={panels.commit} />}
        <WorkerActivity git={isGit} height={activityHeight} collapsed={activityCollapsed} onCollapsedChange={(collapsed) => setActivityOpen(!collapsed)} org={org} project={project} service={document.service.id} environment={environment?.id ?? ''} environmentName={environment?.name} deployments={envDeployments} canWrite={editable} onRestore={(version) => dirty ? setConfirm(version) : restore(version)} />
        </div>
      </section>
      {!sizes.narrow && <PanelSeparator reverse label={w.resizeDebug} value={sizes.debug} min={280} max={sizes.debugMax} defaultValue={panelDefaults.debug} onChange={(value) => panels.update('debug', value)} onCommit={panels.commit} />}
      <div className={cn('min-h-0 min-w-0 overflow-hidden', !sizes.narrow || pane === 'debug' ? 'block' : 'hidden')} data-testid="worker-debugger-pane"><WorkerDebugger git={isGit} org={org} project={project} environment={environment?.id ?? ''} file={file} source={selected?.content ?? ''} canInvoke={writable && serving} deploymentStatus={latestDeployment?.status ?? 'none'} /></div>
    </div>
    <WorkerDeclaration value={declaration} onClose={() => setDeclaration(undefined)} />
    <Dialog open={fileAction !== null} onOpenChange={(open) => { if (!open) setFileAction(null) }}><DialogContent className="[&_button]:h-8 [&_button]:rounded-[6px] [&_button]:text-xs [&_input]:h-8 [&_input]:rounded-[6px] [&_input]:text-xs" title={fileAction === 'rename' ? w.rename : fileAction === 'file' ? w.addAppFile : fileAction === 'module' ? w.addModule : fileAction === 'interceptor' ? w.addInterceptor : w.addFile} footer={<><Button onClick={() => setFileAction(null)}>{w.cancel}</Button><Button variant="primary" type="submit" form="worker-file" disabled={!fileValid}>{w.confirm}</Button></>}><form id="worker-file" onSubmit={(e) => { e.preventDefault(); applyFile() }}><Field label={w.fileName} htmlFor="worker-file-path" hint={isApp ? w.appFileHint : w.fileHint} error={fileName && !fileValid ? w.invalidFile : undefined}><Input id="worker-file-path" autoFocus value={fileName} disabled={fileAction === 'interceptor'} onChange={(e) => setFileName(e.target.value)} className="font-mono" /></Field></form></DialogContent></Dialog>
    <Dialog open={packageOpen} onOpenChange={setPackageOpen}><DialogContent className="[&_button]:h-8 [&_button]:rounded-[6px] [&_button]:text-xs [&_input]:h-8 [&_input]:rounded-[6px] [&_input]:text-xs" title={w.addDependency} description={w.packageHint} footer={<><Button onClick={() => setPackageOpen(false)}>{w.cancel}</Button><Button variant="primary" form="worker-package" type="submit" disabled={!validDependency(packageName.trim(), packageVersion.trim())}>{w.confirm}</Button></>}><form id="worker-package" className="flex flex-col gap-4" onSubmit={(e) => { e.preventDefault(); if (!validDependency(packageName.trim(), packageVersion.trim()) || !editable) return; setDraft((d) => ({ ...d, dependencies: { ...d.dependencies, [packageName.trim()]: packageVersion.trim() } })); setPackageOpen(false) }}><Field label={w.packageName} htmlFor="worker-package-name"><Input id="worker-package-name" autoFocus placeholder="zod" value={packageName} onChange={(e) => setPackageName(e.target.value)} /></Field><Field label={w.packageVersion} htmlFor="worker-package-version"><Input id="worker-package-version" placeholder="^4.0.0" value={packageVersion} onChange={(e) => setPackageVersion(e.target.value)} /></Field></form></DialogContent></Dialog>
    <Dialog open={confirm !== null} onOpenChange={(open) => { if (!open) setConfirm(null) }}><DialogContent className="[&_button]:h-8 [&_button]:rounded-[6px] [&_button]:text-xs [&_input]:h-8 [&_input]:rounded-[6px] [&_input]:text-xs" title={confirm === 'promote' ? w.promoteTitle : confirm === 'publish' ? w.productionTitle : confirm === 'delete' ? w.deleteFile : w.reloadTitle} description={confirm === 'promote' ? w.promoteBody : confirm === 'publish' ? (isGit ? w.gitProductionBody : isApp ? w.appProductionBody : w.productionBody) : confirm === 'delete' ? file : w.reloadBody} footer={<><Button onClick={() => setConfirm(null)}>{w.cancel}</Button><Button variant={confirm === 'delete' ? 'danger' : 'primary'} onClick={confirmAction}>{w.confirm}</Button></>} /></Dialog>
    <Dialog open={blocker.status === 'blocked'} onOpenChange={(open) => { if (!open && blocker.status === 'blocked') blocker.reset() }}><DialogContent className="[&_button]:h-8 [&_button]:rounded-[6px] [&_button]:text-xs [&_input]:h-8 [&_input]:rounded-[6px] [&_input]:text-xs" title={w.leaveTitle} description={w.leaveBody} footer={<><Button onClick={() => blocker.status === 'blocked' && blocker.reset()}>{w.stay}</Button><Button variant="danger" onClick={() => blocker.status === 'blocked' && blocker.proceed()}>{w.discard}</Button></>} /></Dialog>
  </div>
}

function languageLabel(path: string): string {
  const lang = fileLanguage(path)
  if (/\.tsx$/.test(path)) return 'TSX'
  if (/\.jsx$/.test(path)) return 'JSX'
  return ({ typescript: 'TypeScript', javascript: 'JavaScript', json: 'JSON', css: 'CSS', sql: 'SQL', html: 'HTML', yaml: 'YAML', toml: 'TOML', bash: 'Shell' } as Record<string, string>)[lang] ?? (path.endsWith('.md') ? 'Markdown' : 'Text')
}
