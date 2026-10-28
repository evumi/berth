import * as React from 'react'
import { Link, useBlocker } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ArrowLeft, Braces, Database, FileCode2, MoreHorizontal, Package, Pencil, Plus, Rocket, Save, Search, Trash2, X } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { cn } from '@/lib/utils'
import { errorText, useT } from '@/i18n'
import { functionTemplate, interceptorTemplate, sourceFingerprint, sourceOf, validDependency, validWorkerPath, workerApi, workerKeys, type WorkerGitSource, type WorkerDocument, type WorkerSource, type WorkerVersion } from '@/lib/worker'
import { can, useOrgRole } from '../shell'
import { Button } from '../ui/button'
import { Dialog, DialogContent } from '../ui/dialog'
import { Field, Input, NativeSelect } from '../ui/input'
import { Menu, MenuContent, MenuItem, MenuTrigger } from '../ui/menu'
import { Skeleton, toast } from '../ui/feedback'
import { PanelSeparator, useWorkerPanels } from './panels'
import { MIN_EXPANDED_HEIGHT, panelDefaults } from './panel-sizes'
import { WorkerSourcePicker } from './source'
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
  const qc = useQueryClient()
  const writable = can(useOrgRole(org), 'member')
  const projectInfo = useQuery(q.project(org, project))
  const projectName = projectInfo.data?.name ?? project
  const [source, setSource] = React.useState<WorkerGitSource>()
  const [database, setDatabase] = React.useState<WorkerSource['database']>('sqlite')
  const document = useQuery({ queryKey: workerKeys.document(org, project), queryFn: () => workerApi.get(org, project), retry: false })
  const create = useMutation({ mutationFn: () => workerApi.create(org, project, database, source), onSuccess: (doc) => {
    qc.setQueryData(workerKeys.document(org, project), doc)
    void qc.invalidateQueries({ queryKey: qk.services(org, project) })
    void qc.invalidateQueries({ queryKey: qk.environments(org, project) })
  } })
  if (document.isPending) return <div className="flex h-full min-h-0 flex-col overflow-hidden bg-surface" aria-label={w.creating}><header className="flex h-12 shrink-0 items-center gap-2 border-b border-border-light px-3"><WorkerHeading org={org} project={project} name={projectName} /></header><div className="grid min-h-0 flex-1 grid-cols-[220px_1fr] gap-px bg-border-light"><Skeleton className="h-full rounded-none" /><Skeleton className="h-full rounded-none" /></div></div>
  if (document.isError) {
    if (document.error instanceof ApiError && document.error.status === 404) return <div className="flex h-full min-h-0 flex-col overflow-hidden bg-surface"><header className="flex h-12 shrink-0 items-center gap-2 border-b border-border-light px-3"><WorkerHeading org={org} project={project} name={projectName} /></header><section className="flex min-h-0 flex-1 flex-col items-start justify-center gap-4 overflow-auto p-6 sm:p-10"><Braces className="size-8 text-helper" /><h1 className="text-2xl font-medium text-title">{w.emptyTitle}</h1><p className="max-w-lg text-description">{w.emptyBody}</p>{create.error && <p role="alert" className="text-danger-fg">{errorText(t, create.error)}</p>}<div className="w-full max-w-lg"><WorkerSourcePicker org={org} source={source} onChange={setSource} disabled={!writable || create.isPending} returnTo={`/o/${org}/projects/${project}/functions`} /></div><label className="flex flex-col gap-2 text-xs text-description">{w.database}<NativeSelect inputSize="sm" className="[&_[data-select-trigger]]:rounded-[6px] [&_[data-select-trigger]]:text-xs" aria-label={w.database} value={database} disabled={create.isPending} onChange={(e) => setDatabase(e.target.value as WorkerSource['database'])}><option value="sqlite">SQLite</option><option value="libsql">libSQL</option></NativeSelect></label>{database === 'libsql' && <p className="max-w-lg text-xs text-helper">{w.dbHint}</p>}<Button size="sm" className="rounded-[6px] text-xs" variant="primary" disabled={!writable || !!source && !source.repo_url.trim()} loading={create.isPending} onClick={() => create.mutate()}><Plus />{w.create}</Button></section></div>
    return <div className="flex h-full min-h-0 flex-col overflow-hidden bg-surface"><header className="flex h-12 shrink-0 items-center gap-2 border-b border-border-light px-3"><WorkerHeading org={org} project={project} name={projectName} /></header><div role="alert" className="flex min-h-0 flex-1 items-center justify-center gap-3 overflow-auto p-6 text-danger-fg">{errorText(t, document.error)}<Button size="sm" className="rounded-[6px] text-xs" onClick={() => document.refetch()}>{w.retry}</Button></div></div>
  }
  return <Workbench key={document.data.service.id} org={org} project={project} projectName={projectName} document={document.data} writable={writable} />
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

function Workbench({ org, project, projectName, document, writable }: { org: string; project: string; projectName: string; document: WorkerDocument; writable: boolean }) {
  const w = useWorkerText()
  const t = useT()
  const qc = useQueryClient()
  const isGit = document.mode === 'git'
  const [ref, setRef] = React.useState('')
  const [base, setBase] = React.useState(document)
  const [draft, setDraft] = React.useState<WorkerSource>(() => sourceOf(document))
  const [file, setFile] = React.useState(document.files.find((file) => file.path.startsWith('functions/'))?.path ?? document.files[0]?.path ?? '')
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
  const [fileAction, setFileAction] = React.useState<'function' | 'module' | 'interceptor' | 'rename' | null>(null)
  const [fileName, setFileName] = React.useState('')
  const [packageOpen, setPackageOpen] = React.useState(false)
  const [packageName, setPackageName] = React.useState('')
  const [packageVersion, setPackageVersion] = React.useState('')
  const [confirm, setConfirm] = React.useState<'reload' | 'delete' | 'publish' | 'promote' | WorkerVersion | null>(null)
  const envs = useQuery(q.environments(org, project))
  const activeEnvs = (envs.data?.items ?? []).filter((env) => env.status === 'active')
  const environment = activeEnvs.find((env) => env.id === envId) ?? activeEnvs.find((env) => env.kind === 'preview' && env.name === 'preview') ?? activeEnvs.find((env) => env.kind === 'preview') ?? activeEnvs[0]
  const deployments = useQuery({ ...q.deployments(org, document.service.id, environment?.id ?? ''), enabled: !!environment, refetchInterval: 5000 })
  // Query live deployments independently: a long run of failed builds must not hide the serving image.
  const live = useQuery({ queryKey: ['org', org, 'service', document.service.id, 'worker-live'], queryFn: () => api.deploymentPage(org, document.service.id, { status: ['live'], limit: 100 }), refetchInterval: 5000 })
  const allDeployments = live.data?.items ?? []
  const envDeployments = [...(deployments.data?.items ?? []), ...allDeployments.filter((d) => d.environment_id === environment?.id && !deployments.data?.items.some((item) => item.id === d.id))]
  const serving = allDeployments.some((d) => d.environment_id === environment?.id)
  const dirty = !isGit && sourceFingerprint(draft) !== sourceFingerprint(base)
  const selected = draft.files.find((f) => f.path === file)
  const production = activeEnvs.find((env) => env.kind === 'production')
  const previewIds = new Set(activeEnvs.filter((env) => env.kind === 'preview').map((env) => env.id))
  const promotable = allDeployments.find((d) => d.status === 'live' && previewIds.has(d.environment_id) && (environment?.kind !== 'preview' || d.environment_id === environment.id) && (isGit || d.commit_sha === base.revision))
  const blocker = useBlocker({ shouldBlockFn: ({ current, next }) => dirty && current.pathname !== next.pathname, disabled: !dirty, withResolver: true, enableBeforeUnload: dirty })

  function accept(doc: WorkerDocument) { setBase(doc); setDraft(sourceOf(doc)); setFile((path) => doc.files.some((f) => f.path === path) ? path : doc.files[0]?.path ?? '') }
  React.useEffect(() => { if (!dirty && document.revision !== base.revision) accept(document) }, [document, base.revision, dirty])
  const save = useMutation({ mutationFn: () => workerApi.save(org, project, { ...draft, revision: base.revision }), onSuccess: (doc) => {
    accept(doc); qc.setQueryData(workerKeys.document(org, project), doc)
    void qc.invalidateQueries({ queryKey: workerKeys.versions(org, project) })
    toast(w.saved)
  } })
  const publish = useMutation({ mutationFn: (promote: boolean) => workerApi.deploy(org, project, {
    environment_id: (promote ? production?.id : environment?.id) ?? '', ...(isGit ? (!promote && ref.trim() ? { ref: ref.trim() } : {}) : { revision: base.revision }),
    ...(promote && promotable ? { source_deployment_id: promotable.id } : {}),
  }), onSuccess: () => { toast(w.deploying); void deployments.refetch(); void live.refetch(); void qc.invalidateQueries({ queryKey: qk.services(org, project) }) } })
  const reload = useMutation({ mutationFn: () => workerApi.get(org, project), onSuccess: (doc) => { accept(doc); save.reset(); qc.setQueryData(workerKeys.document(org, project), doc) } })
  const busy = save.isPending || reload.isPending
  const editable = writable && !busy && !isGit
  const fileValid = validWorkerPath(fileName.trim()) && !draft.files.some((f) => f.path.toLowerCase() === fileName.trim().toLowerCase() && !(fileAction === 'rename' && f.path === file))
  function openFile(action: NonNullable<typeof fileAction>) { setFileAction(action); setFileName(action === 'rename' ? file : action === 'interceptor' ? '__interceptor__.ts' : action === 'module' ? 'lib/utils.ts' : 'functions/hello.ts') }
  function applyFile() {
    if (!fileValid || !editable) return
    const path = fileName.trim()
    setDraft((d) => ({ ...d, files: fileAction === 'rename' ? d.files.map((f) => f.path === file ? { ...f, path } : f) : [...d.files, { path, content: fileAction === 'interceptor' ? interceptorTemplate : fileAction === 'module' ? 'export const greeting = "Hello from Berth"\n' : functionTemplate }] }))
    setFile(path); setFileAction(null); setPane('code')
  }
  function restore(version: WorkerVersion) { setDraft({ ...sourceOf(version), database: base.database }); setFile(version.files.find((file) => file.path.startsWith('functions/'))?.path ?? version.files[0]?.path ?? ''); toast(w.restoreHint) }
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
      <NativeSelect aria-label={w.environment} inputSize="sm" className="w-24 shrink-0 sm:w-36 [&_[data-select-trigger]]:rounded-[6px] [&_[data-select-trigger]]:px-2 [&_[data-select-trigger]]:pr-6 [&_[data-select-trigger]]:text-xs [&>svg]:right-2" value={environment?.id ?? ''} onChange={(e) => setEnvId(e.target.value)}>{!activeEnvs.length && <option value="">{w.noEnvironment}</option>}{activeEnvs.map((env) => <option key={env.id} value={env.id}>{env.name}</option>)}</NativeSelect>
      {!isGit && <Button size="sm" className="w-8 rounded-[6px] p-0 text-xs sm:w-auto sm:px-3 has-[>svg:first-child]:pl-0 sm:has-[>svg:first-child]:pl-2" aria-label={w.save} title={w.save} disabled={!editable || !dirty} loading={save.isPending} onClick={() => save.mutate()}>{!save.isPending && <Save />}<span className="hidden sm:inline">{w.save}</span></Button>}
      <Button size="sm" variant="primary" className="w-8 rounded-[6px] p-0 text-xs sm:w-auto sm:px-3 has-[>svg:first-child]:pl-0 sm:has-[>svg:first-child]:pl-2" aria-label={publishLabel} loading={publish.isPending} disabled={!writable || dirty || busy || !environment} title={dirty ? w.saveFirst : publishLabel} onClick={() => environment?.kind === 'production' ? setConfirm('publish') : publish.mutate(false)}>{!publish.isPending && <Rocket />}<span className="hidden sm:inline">{publishLabel}</span></Button>
      {production && promotable && <Button size="sm" className="hidden rounded-[6px] text-xs lg:inline-flex" disabled={!writable || dirty || publish.isPending} onClick={() => setConfirm('promote')}>{w.promote}</Button>}
      <Menu><MenuTrigger asChild><Button size="icon-sm" variant="ghost" className="rounded-[6px]" aria-label={w.settings}><MoreHorizontal /></Button></MenuTrigger><MenuContent align="end">
        {production && promotable && <MenuItem className="lg:hidden" disabled={!writable || dirty || publish.isPending} onSelect={() => setConfirm('promote')}>{w.promote}</MenuItem>}
        <MenuItem onSelect={() => dirty ? setConfirm('reload') : reload.mutate()}>{w.reload}</MenuItem>
        <MenuItem asChild><Link to="/o/$org/services/$service/variables" params={{ org, service: document.service.id }} search={{ env: environment?.id }}>{w.variables}</Link></MenuItem>
        <MenuItem asChild><Link to="/o/$org/services/$service/settings" params={{ org, service: document.service.id }}>{w.settings}</Link></MenuItem>
      </MenuContent></Menu>
    </header>
    {(save.error || publish.error || reload.error || envs.error || deployments.error || live.error) && <div role="alert" className="flex shrink-0 items-center gap-2 border-b border-danger/20 bg-danger/5 px-3 py-2 text-xs text-danger-fg"><span className="min-w-0 flex-1">{conflict ? w.conflict : errorText(t, save.error ?? publish.error ?? reload.error ?? envs.error ?? deployments.error ?? live.error)}</span>{conflict && <Button size="sm" className="rounded-[6px] text-xs" variant="ghost" onClick={() => setConfirm('reload')}>{w.reload}</Button>}</div>}
    <div className={cn("h-9 shrink-0 border-b border-border-light", sizes.narrow ? "flex" : "hidden")} aria-label={w.title}>{(isGit ? ['code', 'debug'] as const : ['explorer', 'code', 'debug'] as const).map((key) => <button type="button" key={key} aria-pressed={pane === key} onClick={() => setPane(key)} className={cn('flex-1 border-b-2 border-transparent text-xs text-description', pane === key && 'border-primary text-title')}>{isGit && key === 'code' ? w.source : w[key]}</button>)}</div>
    <div ref={panels.container} className="grid min-h-0 min-w-0 flex-1 overflow-hidden" style={{ gridTemplateColumns: sizes.narrow ? "minmax(0,1fr)" : isGit ? `minmax(0,1fr) 7px ${sizes.debug}px` : `${sizes.explorer}px 7px minmax(0,1fr) 7px ${sizes.debug}px`, gridTemplateRows: "minmax(0,1fr)" }} data-testid="worker-panes">
      {!isGit && <aside className={cn('min-h-0 min-w-0 flex-col overflow-auto bg-surface-medium', !sizes.narrow || pane === 'explorer' ? 'flex' : 'hidden')} aria-label={w.files} data-testid="worker-explorer">
        <div className="flex h-10 shrink-0 items-center justify-between border-b border-border-light px-3 text-xs font-medium text-subtitle" data-testid="worker-explorer-heading">{w.files}<Menu><MenuTrigger asChild><Button size="icon-sm" variant="ghost" className="rounded-[6px]" disabled={!editable} aria-label={w.addFile}><Plus /></Button></MenuTrigger><MenuContent><MenuItem onSelect={() => openFile('function')}><FileCode2 />{w.addFile}</MenuItem><MenuItem onSelect={() => openFile('module')}><Braces />{w.addModule}</MenuItem><MenuItem disabled={draft.files.some((f) => f.path === '__interceptor__.ts')} onSelect={() => openFile('interceptor')}><Braces />{w.addInterceptor}</MenuItem></MenuContent></Menu></div>
        <div className="relative m-2 shrink-0"><Search className="pointer-events-none absolute left-2 top-2.5 size-3 text-helper" /><Input inputSize="sm" aria-label={w.search} placeholder={w.search} value={search} onChange={(e) => setSearch(e.target.value)} className="rounded-[6px] pl-7 text-xs" /></div>
        <WorkerFiles files={draft.files} saved={base.files} selected={file} search={search} onSelect={(path) => { setFile(path); setPane('code') }} />
        <div className="shrink-0 border-t border-border-light">
          <div className="flex h-10 items-center gap-2 px-3 text-xs font-medium text-subtitle"><Package className="size-3.5" />{w.dependencies}<span className="font-mono text-[10px] text-helper">{Object.keys(draft.dependencies).length}</span><Button className="ml-auto rounded-[6px]" size="icon-sm" variant="ghost" disabled={!editable} aria-label={w.addDependency} onClick={() => { setPackageName(''); setPackageVersion(''); setPackageOpen(true) }}><Plus /></Button></div>
          <div className="max-h-40 overflow-auto pb-2">{!Object.keys(draft.dependencies).length && <p className="px-3 pb-1 text-[11px] text-helper">{w.noDependencies}</p>}{Object.entries(draft.dependencies).map(([name, version]) => <div key={name} className="flex h-8 items-center gap-1 px-3 text-[11px]"><span className="min-w-0 flex-1 truncate font-mono text-subtitle" title={`${name}@${version}`}>{name} <span className="text-helper">{version}</span></span><Button size="icon-sm" variant="ghost" className="rounded-[6px]" disabled={!editable} aria-label={`${w.removeDependency} ${name}`} onClick={() => setDraft((d) => { const dependencies = { ...d.dependencies }; delete dependencies[name]; return { ...d, dependencies } })}><X /></Button></div>)}</div>
        </div>
        <div className="flex h-10 shrink-0 items-center gap-2 border-t border-border-light px-3 text-[11px] text-helper" title={`${w.databaseFixed}${draft.database === 'libsql' ? ` ${w.dbHint}` : ''}`}><Database className="size-3.5" /><span>{w.database}</span><span className="ml-auto font-mono text-subtitle">{draft.database === 'sqlite' ? 'SQLite' : 'libSQL'}</span>{draft.database === 'libsql' && <Link className="text-info-fg hover:underline" to="/o/$org/services/$service/variables" params={{ org, service: document.service.id }} search={{ env: environment?.id }}>{w.configureDatabase}</Link>}</div>
      </aside>}
      {!isGit && !sizes.narrow && <PanelSeparator label={w.resizeExplorer} value={sizes.explorer} min={168} max={sizes.explorerMax} defaultValue={panelDefaults.explorer} onChange={(value) => panels.update('explorer', value)} onCommit={panels.commit} />}
      <section className={cn('min-h-0 min-w-0 overflow-auto', !sizes.narrow || pane === 'code' ? 'block' : 'hidden')} aria-label={w.code} data-testid="worker-editor-pane">
        <div className="flex h-full min-w-0 flex-col overflow-hidden" style={{ minHeight: activityCollapsed ? 264 : MIN_EXPANDED_HEIGHT }}>
        {isGit ? <div className="min-h-0 flex-1 overflow-auto p-5" data-testid="worker-git-source">
          <h2 className="text-sm font-medium text-title">{w.git}</h2><p className="mt-2 text-xs text-helper">{w.gitHint}</p>
          <dl className="my-5 grid gap-3 text-xs">{[[t.wizard.repoUrl, document.service.source.repo_url], [t.wizard.branch, document.service.source.branch || 'main'], [t.wizard.subdir, document.service.source.subdir || '.'], [w.commit, allDeployments.find((d) => d.environment_id === environment?.id)?.commit_sha || w.noCommit], [w.database, document.database]].map(([label, value]) => <div key={label}><dt className="text-helper">{label}</dt><dd className="mt-1 break-all font-mono text-subtitle">{value}</dd></div>)}</dl>
          {writable && <Field label={w.gitRef} hint={w.gitRefHint}><Input aria-label={w.gitRef} value={ref} onChange={(event) => setRef(event.target.value)} className="font-mono" /></Field>}
        </div> : <>
        <div className="flex h-10 shrink-0 items-center gap-2 border-b border-border-light px-3 text-xs" data-testid="worker-editor-heading"><FileCode2 className="size-3.5 shrink-0 text-helper" /><span className="min-w-0 flex-1 truncate font-mono text-subtitle">{file || w.noSelection}</span>{selected && <><Button size="icon-sm" variant="ghost" className="rounded-[6px]" disabled={!editable} aria-label={w.rename} onClick={() => openFile('rename')}><Pencil /></Button><Button size="icon-sm" variant="ghost" className="rounded-[6px]" disabled={!editable || draft.files.length === 1} aria-label={w.deleteFile} onClick={() => setConfirm('delete')}><Trash2 /></Button></>}</div>
        <div className="min-h-0 min-w-0 flex-1 overflow-hidden" data-testid="worker-editor-content">{selected ? <WorkerEditor projectKey={`${org}/${project}`} source={draft} target={definition} onNavigate={(target, declaration) => { if (target.readOnly) { if (declaration) setDeclaration({ target, declaration }); return } setDefinition(target); setFile(target.path); setPane('code') }} path={file} value={selected.content} label={w.editorLabel} readOnly={!editable} onChange={(content) => setDraft((d) => ({ ...d, files: d.files.map((f) => f.path === file ? { ...f, content } : f) }))} onSave={() => { if (editable && dirty) save.mutate() }} onCursor={(line, column) => setCursor([line, column])} /> : <p className="p-6 text-xs text-helper">{w.noSelection}</p>}</div>
        <div className="flex h-6 shrink-0 items-center gap-3 border-t border-border-light px-3 text-[10px] text-helper"><span className="mr-auto truncate">{dirty ? w.unsaved : w.saved}</span><span className="hidden truncate sm:inline" title={`${w.latestDeployment}: ${t.statusHelp[latestDeployment?.status ?? 'none']}`}>{environment?.name} · {t.status[latestDeployment?.status ?? 'none']}</span><span className="shrink-0 font-mono">{w.line} {cursor[0]}, {w.column} {cursor[1]}</span><span className="hidden sm:inline">{file.endsWith('.json') ? 'JSON' : file.endsWith('.js') ? 'JavaScript' : 'TypeScript'}</span></div>
        </>}
        {!activityCollapsed && <PanelSeparator horizontal reverse label={w.resizeActivity} value={activityHeight} min={120} max={Math.max(120, sizes.activityMax)} defaultValue={panelDefaults.activity} onChange={(value) => panels.update('activity', value)} onCommit={panels.commit} />}
        <WorkerActivity git={isGit} height={activityHeight} collapsed={activityCollapsed} onCollapsedChange={(collapsed) => setActivityOpen(!collapsed)} org={org} project={project} service={document.service.id} environment={environment?.id ?? ''} environmentName={environment?.name} deployments={envDeployments} canWrite={editable} onRestore={(version) => dirty ? setConfirm(version) : restore(version)} />
        </div>
      </section>
      {!sizes.narrow && <PanelSeparator reverse label={w.resizeDebug} value={sizes.debug} min={280} max={sizes.debugMax} defaultValue={panelDefaults.debug} onChange={(value) => panels.update('debug', value)} onCommit={panels.commit} />}
      <div className={cn('min-h-0 min-w-0 overflow-hidden', !sizes.narrow || pane === 'debug' ? 'block' : 'hidden')} data-testid="worker-debugger-pane"><WorkerDebugger git={isGit} org={org} project={project} environment={environment?.id ?? ''} file={file} source={selected?.content ?? ''} canInvoke={writable && serving} deploymentStatus={latestDeployment?.status ?? 'none'} /></div>
    </div>
    <WorkerDeclaration value={declaration} onClose={() => setDeclaration(undefined)} />
    <Dialog open={fileAction !== null} onOpenChange={(open) => { if (!open) setFileAction(null) }}><DialogContent className="[&_button]:h-8 [&_button]:rounded-[6px] [&_button]:text-xs [&_input]:h-8 [&_input]:rounded-[6px] [&_input]:text-xs" title={fileAction === 'rename' ? w.rename : fileAction === 'module' ? w.addModule : fileAction === 'interceptor' ? w.addInterceptor : w.addFile} footer={<><Button onClick={() => setFileAction(null)}>{w.cancel}</Button><Button variant="primary" type="submit" form="worker-file" disabled={!fileValid}>{w.confirm}</Button></>}><form id="worker-file" onSubmit={(e) => { e.preventDefault(); applyFile() }}><Field label={w.fileName} htmlFor="worker-file-path" hint={w.fileHint} error={fileName && !fileValid ? w.invalidFile : undefined}><Input id="worker-file-path" autoFocus value={fileName} disabled={fileAction === 'interceptor'} onChange={(e) => setFileName(e.target.value)} className="font-mono" /></Field></form></DialogContent></Dialog>
    <Dialog open={packageOpen} onOpenChange={setPackageOpen}><DialogContent className="[&_button]:h-8 [&_button]:rounded-[6px] [&_button]:text-xs [&_input]:h-8 [&_input]:rounded-[6px] [&_input]:text-xs" title={w.addDependency} description={w.packageHint} footer={<><Button onClick={() => setPackageOpen(false)}>{w.cancel}</Button><Button variant="primary" form="worker-package" type="submit" disabled={!validDependency(packageName.trim(), packageVersion.trim())}>{w.confirm}</Button></>}><form id="worker-package" className="flex flex-col gap-4" onSubmit={(e) => { e.preventDefault(); if (!validDependency(packageName.trim(), packageVersion.trim()) || !editable) return; setDraft((d) => ({ ...d, dependencies: { ...d.dependencies, [packageName.trim()]: packageVersion.trim() } })); setPackageOpen(false) }}><Field label={w.packageName} htmlFor="worker-package-name"><Input id="worker-package-name" autoFocus placeholder="zod" value={packageName} onChange={(e) => setPackageName(e.target.value)} /></Field><Field label={w.packageVersion} htmlFor="worker-package-version"><Input id="worker-package-version" placeholder="^4.0.0" value={packageVersion} onChange={(e) => setPackageVersion(e.target.value)} /></Field></form></DialogContent></Dialog>
    <Dialog open={confirm !== null} onOpenChange={(open) => { if (!open) setConfirm(null) }}><DialogContent className="[&_button]:h-8 [&_button]:rounded-[6px] [&_button]:text-xs [&_input]:h-8 [&_input]:rounded-[6px] [&_input]:text-xs" title={confirm === 'promote' ? w.promoteTitle : confirm === 'publish' ? w.productionTitle : confirm === 'delete' ? w.deleteFile : w.reloadTitle} description={confirm === 'promote' ? w.promoteBody : confirm === 'publish' ? (isGit ? w.gitProductionBody : w.productionBody) : confirm === 'delete' ? file : w.reloadBody} footer={<><Button onClick={() => setConfirm(null)}>{w.cancel}</Button><Button variant={confirm === 'delete' ? 'danger' : 'primary'} onClick={confirmAction}>{w.confirm}</Button></>} /></Dialog>
    <Dialog open={blocker.status === 'blocked'} onOpenChange={(open) => { if (!open && blocker.status === 'blocked') blocker.reset() }}><DialogContent className="[&_button]:h-8 [&_button]:rounded-[6px] [&_button]:text-xs [&_input]:h-8 [&_input]:rounded-[6px] [&_input]:text-xs" title={w.leaveTitle} description={w.leaveBody} footer={<><Button onClick={() => blocker.status === 'blocked' && blocker.reset()}>{w.stay}</Button><Button variant="danger" onClick={() => blocker.status === 'blocked' && blocker.proceed()}>{w.discard}</Button></>} /></Dialog>
  </div>
}
