import { ServiceReplicas } from '@/components/autoscale'
import { ScaleToZeroCard } from '@/components/scale-to-zero'
import { ServiceGeoSettings } from '@/components/geo-settings'
import { ServiceEdgeCacheSettings } from '@/components/edge-cache-settings'
import { ServiceAnalyticsSettings } from '@/components/analytics-collection'
import { ServiceOTelSettings } from '@/components/otel-service-settings'
import { BuildSettings } from '@/components/build-settings'
import { ServiceDeployHooks } from '@/components/deploy-hooks'
import { useWorkerText } from '@/components/worker/text'
import * as React from 'react'
import { Link, createFileRoute, useNavigate } from '@tanstack/react-router'
import { useForm, useStore } from '@tanstack/react-form'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ArrowRight, Database, GitBranch, Globe, Info, Package, Rocket, SlidersHorizontal, Trash2 } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { ownVolumes, type DuckDB, type DuckDBStorage, type DuckDBWriter, type MemoryPriority, type Service, type Strategy } from '@/lib/types'
import { cn } from '@/lib/utils'
import { fieldError, RE } from '@/lib/form'
import { minMemoryRequest } from '@/lib/resources'
import { isD2Database, isReplicableDatabase } from '@/lib/database-cluster'
import { isOtelConfigurableService } from '@/lib/otel'
import { commandPatch } from '@/lib/command'
import { useT } from '@/i18n'
import { useGitText } from '@/i18n/git'
import { toastError } from '@/components/toast-error'
import { can, canEditArchitecture, useEffectiveProjectRole, useMe, useOrgRole } from '@/components/shell'
import { useServiceEnv } from '@/components/service-ctx'
import { ServiceDeleteImpact } from '@/components/delete-impact'
import { ServicePauseCard } from '@/components/service-pause'
import { CommandEditor } from '@/components/command-editor'
import { ServiceKindSettings, kindFields, kindPatch } from '@/components/service-kind'
import { StaticAccessCard, StaticEdgeStatusCard } from '@/components/static-site/workbench'
import { Readiness } from '@/components/service-readiness'
import { useArtifacts } from '@/i18n/artifacts'
import { ArtifactFields } from '@/components/static-site/artifact-fields'
import { StaticSiteFields, StaticStorageFields, defaultStaticForm, toStaticConfigInput } from '@/components/static-site-fields'
import { Button } from '@/components/ui/button'
import { Field, Input, NativeSelect } from '@/components/ui/input'
import { Switch } from '@/components/ui/menu'
import { Callout, toast } from '@/components/ui/feedback'
import { SettingsCard } from '@/components/settings-card'
import { ServiceDeploymentRegions } from '@/components/deployment-regions'
import { ServiceNodeMigration } from '@/components/service-node-migration'
import { ServiceSettingsPanel, ServiceSettingsTabList } from '@/components/service-settings-tabs'
import { isServiceSettingsTab, type ServiceSettingsTab } from '@/lib/route-sections'

const SETTINGS_TAB_ALIASES: Record<string, ServiceSettingsTab> = { variables: 'deploy', domains: 'networking' }

export const Route = createFileRoute('/o/$org/services/$service/settings')({
  // `?tab=<section>` picks a section; general (the default) and unknown values drop it.
  // `variables` and `domains` open the section that links to those pages.
  validateSearch: (s: Record<string, unknown>): { tab?: ServiceSettingsTab } => {
    const tab = typeof s.tab === 'string' ? (SETTINGS_TAB_ALIASES[s.tab] ?? s.tab) : undefined
    return { tab: isServiceSettingsTab(tab) && tab !== 'general' ? tab : undefined }
  },
  component: SettingsTab,
})

type FormValues = ReturnType<typeof toValues>

/** Which section shows each field of the service form, for the unsaved-change markers. */
const FIELD_TAB: Record<keyof FormValues, ServiceSettingsTab> = {
  repoUrl: 'general',
  branch: 'general',
  subdir: 'general',
  dockerfilePath: 'general',
  image: 'general',
  registryCredential: 'general',
  databasePoolMode: 'general',
  command: 'general',
  entrypoint: 'general',
  strategy: 'deploy',
  canaryPercent: 'deploy',
  healthPath: 'deploy',
  kindFields: 'deploy',
  staticConfig: 'deploy',
  port: 'networking',
  public: 'networking',
  replicas: 'resources',
  cpu: 'resources',
  cpuRequest: 'resources',
  memoryMb: 'resources',
  memoryRequest: 'resources',
  memoryPriority: 'resources',
  stateful: 'resources',
  volumeOverlap: 'resources',
}

const STRATEGIES: Strategy[] = ['bluegreen', 'rolling', 'canary', 'recreate']

function toValues(s: Service) {
  return {
    repoUrl: s.source.repo_url ?? '',
    branch: s.source.branch ?? '',
    subdir: s.source.subdir ?? '',
    dockerfilePath: s.source.dockerfile_path ?? '',
    image: s.source.image ?? '',
    registryCredential: s.source.registry_credential_id ?? '',
    databasePoolMode: s.source.database_pool_mode ?? 'transaction',
    port: String(s.port),
    replicas: String(s.replicas),
    strategy: s.strategy,
    canaryPercent: String(s.canary_percent ?? 10),
    healthPath: s.health.path ?? '',
    kindFields: kindFields(s),
    staticConfig: defaultStaticForm(s.static),
    cpu: String(s.resources.cpu_milli / 1000),
    cpuRequest: String(s.resources.cpu_request_milli || 0),
    memoryMb: String(s.resources.memory_mb),
    memoryRequest: String(s.resources.memory_request_mb || 0),
    memoryPriority: (s.resources.memory_priority ?? '') as MemoryPriority | '',
    command: [...(s.command ?? [])],
    entrypoint: [...(s.entrypoint ?? [])],
    public: s.public,
    stateful: s.stateful,
    volumeOverlap: !!s.volume_overlap,
  }
}

/** Services with volumes (not databases) choose between stateful and sharing their volumes. */
function overlapApplies(s: Service) {
  return s.source.type !== 'database' && s.source.type !== 'worker' && (s.volumes?.length ?? 0) > 0
}

/**
 * With volumes, flipping the overlap switch decides statefulness (stateful exactly when the copies
 * may not share the volumes). Until it is flipped the server's flag stands: an older service can
 * have volumes, no overlap and stateful false, and the form must show and keep that.
 */
function effectiveStateful(s: Service, v: { stateful: boolean; volumeOverlap: boolean }) {
  if (!overlapApplies(s)) return v.stateful
  return v.volumeOverlap !== !!s.volume_overlap ? !v.volumeOverlap : s.stateful
}

function SettingsTab() {
  const t = useT()
  const w = useWorkerText()
  const { org, svc, env, envs } = useServiceEnv()
  const role = useOrgRole(org)
  const me = useMe()
  const canWrite = can(role, 'member')
  const canEditArch = canEditArchitecture(useEffectiveProjectRole(org, svc.project_id))
  const credentials = useQuery({ queryKey: qk.registryCredentials(org), queryFn: () => api.registryCredentials(org), enabled: can(role, 'owner') && svc.source.type === 'image' })
  const g = useGitText()
  // A repository chosen through a GitLab/Gitea connection is managed there.
  const gitConnId = svc.source.type === 'git' ? svc.source.git_connection_id : undefined
  const gitConns = useQuery({ ...q.gitConnections(org), enabled: !!gitConnId })
  const gitConnName = gitConns.data?.find((c) => c.id === gitConnId)?.name
  const qc = useQueryClient()
  const navigate = useNavigate()
  const search = Route.useSearch()
  const envSearch = search.env ? { env: search.env } : {}
  const showOtel = !!me.otel_plugin_enabled && isOtelConfigurableService(svc)
  const uploadOnly = svc.kind === 'static' && !svc.source.repo_url
  const tabs: ServiceSettingsTab[] = [
    'general',
    'deploy',
    'networking',
    'resources',
    ...(showOtel && svc.kind !== 'static' ? (['otel'] as const) : []),
    ...(canWrite ? (['danger'] as const) : []),
  ]
  const tab: ServiceSettingsTab = search.tab && tabs.includes(search.tab) ? search.tab : 'general'
  // Independent query-heavy cards mount lazily on first visit to their tab, then stay mounted so
  // unsaved edits survive tab switches without firing 7+ hidden-tab API requests on initial open.
  const [visitedTabs, setVisitedTabs] = React.useState<ReadonlySet<ServiceSettingsTab>>(() => new Set([tab]))
  React.useEffect(() => {
    setVisitedTabs((prev) => (prev.has(tab) ? prev : new Set(prev).add(tab)))
  }, [tab])
  const tabMounted = (t: ServiceSettingsTab) => tab === t || visitedTabs.has(t)
  const [confirm, setConfirm] = React.useState('')
  // Runs once the section it belongs to is shown (focusing or reporting on a hidden field fails).
  const pendingReveal = React.useRef<(() => void) | null>(null)
  React.useEffect(() => {
    const reveal = pendingReveal.current
    pendingReveal.current = null
    if (reveal) requestAnimationFrame(reveal)
  }, [tab])
  // A D2 database with replicas never goes back to one: its standalone server would open member
  // 0's copy, which may be behind.
  const minReplicas = isD2Database(svc) && svc.replicas > 1 ? 2 : 1

  const save = useMutation({
    mutationFn: (v: FormValues) => {
      const isStaticNext = v.kindFields.kind === 'static'
      const stateful = isStaticNext ? false : effectiveStateful(svc, v)
      const overlapChanged = !isStaticNext && overlapApplies(svc) && v.volumeOverlap !== !!svc.volume_overlap
      const statefulChanged = !isStaticNext && stateful !== svc.stateful
      const clustered = isReplicableDatabase(svc)
      const replicas = isStaticNext ? 1 : clustered ? Math.min(5, Math.max(minReplicas, Math.trunc(Number(v.replicas) || 1))) : stateful ? 1 : Math.max(1, Number(v.replicas) || 1)
      const strategy: Strategy = clustered ? 'rolling' : stateful ? 'recreate' : v.strategy === 'recreate' && v.volumeOverlap ? 'bluegreen' : v.strategy
      return api.updateService(org, svc.id, {
        source:
          svc.source.type === 'git'
            ? // PATCH merges fields into the stored source, so "" (not undefined) clears one.
              { ...svc.source, repo_url: v.repoUrl.trim(), branch: v.branch.trim(), subdir: v.subdir.trim(), dockerfile_path: v.dockerfilePath.trim() }
            : svc.source.type === 'image'
              ? { ...svc.source, image: v.image.trim(), registry_credential_id: v.registryCredential }
              : svc.source.type === 'database' && svc.source.database_kind === 'postgres' && v.databasePoolMode !== (svc.source.database_pool_mode ?? 'transaction')
                ? { ...svc.source, database_pool_mode: v.databasePoolMode }
                : svc.source,
        ...kindPatch(svc, v.kindFields, { port: Math.max(0, Number(v.port) || 0), public: v.public, healthPath: v.healthPath.trim() }),
        ...(isStaticNext ? { static: toStaticConfigInput(v.staticConfig, svc.static) } : {}),
        // Statefulness, replicas and strategy go out only when the user changed them (or the
        // overlap switch), so an unrelated save never rewrites how the service deploys.
        ...(statefulChanged || overlapChanged ? { stateful } : {}),
        ...(!isStaticNext && (statefulChanged || replicas !== svc.replicas) ? { replicas } : {}),
        ...(!isStaticNext && (statefulChanged || overlapChanged || strategy !== svc.strategy) ? { strategy } : {}),
        canary_percent: !isStaticNext && v.strategy === 'canary' ? Number(v.canaryPercent) || 10 : undefined,
        ...(!isStaticNext ? { resources: { cpu_request_milli: Math.round(Number(v.cpuRequest) || 0), cpu_milli: Math.round((Number(v.cpu) || 1) * 1000), memory_mb: Number(v.memoryMb) || 512, memory_request_mb: Math.round(Number(v.memoryRequest) || 0), memory_priority: v.memoryPriority } } : {}),
        // Only a changed argv goes out, so an untouched command is never rewritten.
        command: svc.source.type === 'database' || isStaticNext ? undefined : commandPatch(svc.command, v.command),
        entrypoint: svc.source.type === 'database' || isStaticNext ? undefined : commandPatch(svc.entrypoint, v.entrypoint),
        ...(overlapChanged ? { volume_overlap: v.volumeOverlap } : {}),
      })
    },
    onSuccess: (s) => {
      qc.setQueryData(qk.service(org, svc.id), s)
      void qc.invalidateQueries({ queryKey: qk.check(org, svc.id) })
      void qc.invalidateQueries({ queryKey: qk.services(org, svc.project_id) })
      if (svc.kind === 'static' || s.kind === 'static') void qc.invalidateQueries({ queryKey: qk.artifacts(org) })
      if (s.kind !== svc.kind) void qc.invalidateQueries({ queryKey: qk.quota(org) })
      if (s.kind === 'static' && s.static?.storage_backend === 'internal_s3') {
        void qc.invalidateQueries({ queryKey: ['org', org, 'project', svc.project_id, 'storage'] })
        void qc.invalidateQueries({ queryKey: qk.capabilities(org, svc.project_id) })
      }
      form.reset(toValues(s))
      toast(t.settings.saveOk)
    },
    onError: (e) => toastError(t, e),
  })

  const form = useForm({ defaultValues: toValues(svc), onSubmit: ({ value }) => save.mutate(value) })
  const v = useStore(form.store, (s) => s.values)
  const dirty = useStore(form.store, (s) => s.isDirty)
  // Against the saved service, so a field edited back to its value is not marked.
  const saved = toValues(svc)
  const dirtyTabs = new Set<ServiceSettingsTab>()
  if (dirty) for (const k of Object.keys(FIELD_TAB) as (keyof FormValues)[]) {
    if (k === 'staticConfig') {
      for (const key of Object.keys(v[k]) as (keyof FormValues['staticConfig'])[]) {
        if (JSON.stringify(v[k][key]) === JSON.stringify(saved[k][key])) continue
        dirtyTabs.add(key === 'artifact' ? 'general' : ['storageBackend', 'storageBucket', 'autoEnableStorage'].includes(key) ? 'resources' : 'deploy')
      }
    } else if (JSON.stringify(v[k]) !== JSON.stringify(saved[k])) dirtyTabs.add(FIELD_TAB[k])
  }
  const stateful = effectiveStateful(svc, v)
  const isDb = svc.source.type === 'database'
  const clustered = isReplicableDatabase(svc)
  const isWorker = svc.source.type === 'worker'
  const background = v.kindFields.kind === 'background'
  const isStatic = v.kindFields.kind === 'static'
  const analytics = useQuery({ ...q.artifacts(org, svc.project_id), enabled: isStatic && tabMounted('networking') })
  const evumiTracked = !!analytics.data?.evumi_available && !!analytics.data.items.find((s) => s.id === svc.id)?.evumi.tracked
  // Workers deploy like any service; one created before they ran volume-free may drop its unused volume.
  const unusedWorkerVolume = isWorker && svc.stateful && !!svc.volumes?.length
  const dropVolume = useMutation({
    mutationFn: () => api.updateService(org, svc.id, { stateful: false, volumes: [] }),
    onSuccess: (s) => {
      qc.setQueryData(qk.service(org, svc.id), s)
      void qc.invalidateQueries({ queryKey: qk.check(org, svc.id) })
      form.reset(toValues(s))
      toast(w.volumeDropped)
    },
    onError: (e) => toastError(t, e),
  })
  const replicasHint = isD2Database(svc) ? t.cluster.d2Hint : clustered ? t.cluster.membersHint : isWorker && stateful ? w.runtimeHint : t.wizard.replicasHint
  // Databases are always stateful (the API enforces it), so they get no switch for it.
  const stateToggles: ('stateful' | 'volumeOverlap')[] = isDb || isWorker ? [] : [overlapApplies(svc) ? 'volumeOverlap' : 'stateful']

  const del = useMutation({
    mutationFn: () => api.deleteService(org, svc.id),
    onSuccess: () => {
      toast(t.settings.deleteOk)
      if (svc.kind === 'static') {
        void qc.invalidateQueries({ queryKey: qk.artifacts(org) })
        void qc.invalidateQueries({ queryKey: qk.quota(org) })
      }
      void qc.invalidateQueries({ queryKey: qk.services(org, svc.project_id) })
      navigate({ to: '/o/$org/projects/$project', params: { org, project: svc.project_id } })
    },
    onError: (e) => toastError(t, e),
  })

  const text = (name: 'repoUrl' | 'branch' | 'subdir' | 'dockerfilePath' | 'image' | 'healthPath', label: string, hint?: string, validate?: (x: string) => string | undefined) => (
    <form.Field name={name} validators={validate ? { onChange: ({ value }) => validate(value) } : undefined}>
      {(f) => (
        <Field label={label} hint={name === 'repoUrl' && gitConnId ? (gitConnName ? g.serviceConnected(gitConnName) : gitConns.isPending ? undefined : g.serviceConnectedMissing) : hint} htmlFor={`s-${name}`} error={fieldError(f)}>
          <Input id={`s-${name}`} disabled={!canWrite || (isWorker && name === 'healthPath') || (name === 'repoUrl' && !!gitConnId && !!gitConnName)} value={f.state.value} onBlur={f.handleBlur} onChange={(e) => f.handleChange(e.target.value)} aria-invalid={!!fieldError(f)} className="font-mono" />
        </Field>
      )}
    </form.Field>
  )
  const num = (name: 'port' | 'replicas' | 'canaryPercent' | 'cpu' | 'cpuRequest' | 'memoryMb' | 'memoryRequest', label: string, hint?: string, disabled?: boolean) => (
    <form.Field name={name}>
      {(f) => (
        <Field label={label} hint={hint} htmlFor={`s-${name}`}>
          <Input id={`s-${name}`} type="number" min={name === 'replicas' ? minReplicas : name === 'cpuRequest' ? 0 : name === 'memoryRequest' ? minMemoryRequest(Number(v.memoryRequest), Number(v.memoryMb)) : name === 'cpu' ? 0.01 : undefined} max={name === 'replicas' && clustered ? 5 : name === 'cpuRequest' ? Math.round(Number(v.cpu) * 1000) : name === 'memoryRequest' ? Number(v.memoryMb) || undefined : name === 'cpu' ? 64 : undefined} step={name === 'cpu' ? 0.01 : 1} disabled={!canWrite || disabled} value={f.state.value} onChange={(e) => f.handleChange(e.target.value)} />
        </Field>
      )}
    </form.Field>
  )

  const toggleList = (names: readonly ('public' | 'stateful' | 'volumeOverlap')[]) => (
    <div className="divide-y divide-border-light rounded-lg bg-fill-weak">
      {names.map((name) => {
        const label = name === 'public' ? t.wizard.public : name === 'stateful' ? t.wizard.stateful : t.settings.volumeOverlap
        const hint = name === 'public' ? isStatic ? t.staticSite.workbench.publicHint : t.wizard.publicHint : name === 'stateful' ? t.wizard.statefulHint : t.settings.volumeOverlapHint
        return (
          <form.Field key={name} name={name}>
            {(f) => (
              <div className="flex items-start justify-between gap-4 px-3.5 py-3">
                <div className="min-w-0">
                  <label htmlFor={`s-${name}`} className="cursor-pointer text-base font-medium text-title">{label}</label>
                  <p className="mt-0.5 font-desc text-xs text-description">{hint}</p>
                </div>
                <Switch
                  id={`s-${name}`}
                  className="mt-0.5 shrink-0"
                  disabled={!canWrite}
                  checked={f.state.value}
                  onCheckedChange={(c) => {
                    f.handleChange(c)
                    // Sharing the volumes lifts the forced "stop then start": default to blue-green.
                    if (name === 'volumeOverlap' && c && form.getFieldValue('strategy') === 'recreate') form.setFieldValue('strategy', 'bluegreen')
                  }}
                  aria-label={label}
                />
              </div>
            )}
          </form.Field>
        )
      })}
    </div>
  )
  const openWith = (owner: ServiceSettingsTab, reveal: () => void) => {
    if (owner === tab) return requestAnimationFrame(reveal)
    pendingReveal.current = reveal
    void navigate({ to: '.', search: (prev: Record<string, unknown>) => ({ ...prev, tab: owner === 'general' ? undefined : owner }) })
  }
  const submitAll = async () => {
    // Both kinds of check cover every section, hidden ones too: an invalid field in another tab
    // opens that tab and points at the field instead of failing silently. Native checks (min/max)
    // first, then the form's own validators (repository URL, image).
    for (const el of document.querySelectorAll<HTMLFormElement>('form[data-settings-form]')) {
      if (el.checkValidity()) continue
      openWith(el.dataset.settingsForm as ServiceSettingsTab, () => el.reportValidity())
      return
    }
    await form.validateAllFields('submit')
    const bad = (Object.keys(FIELD_TAB) as (keyof FormValues)[]).find((k) => (form.getFieldMeta(k)?.errors.length ?? 0) > 0)
    if (bad) {
      openWith(FIELD_TAB[bad], () => document.getElementById(`s-${bad}`)?.focus())
      return
    }
    void form.handleSubmit()
  }
  // One save for the whole service form, shown under the open section's fields and naming any
  // other sections that hold unsaved edits.
  const artifactText = useArtifacts()
  const labels = isStatic
    ? { ...t.settings.tabs, general: uploadOnly ? artifactText.metadata : t.settings.tabs.general, deploy: t.staticSite.workbench.rules, resources: t.staticSite.workbench.hosting }
    : t.settings.tabs
  const otherDirty = tabs.filter((x) => x !== tab && dirtyTabs.has(x))
  const saveBar = (
    <div data-testid="settings-save-bar" className={cn(
      'flex flex-col gap-3 rounded-lg px-4 py-3 sm:flex-row sm:items-center sm:justify-between',
      isStatic ? 'bg-surface ring-1 ring-border-light' : 'bg-surface-blur ring-[0.5px] ring-border-light backdrop-blur-md',
      (!isStatic || dirty) && 'sticky bottom-3 z-10 shadow-popover',
    )}>
      <p className={cn('flex min-w-0 items-center gap-1.5 font-desc text-sm', dirty ? 'text-title' : 'text-description')} aria-live="polite">
        <Info className="size-3.5 shrink-0" />
        {otherDirty.length > 0 ? t.settings.unsavedIn(otherDirty.map((x) => labels[x]).join(', ')) : dirty ? t.settings.unsaved : t.settings.saveHint}
      </p>
      <div className="flex justify-end gap-2">
        <Button type="button" variant="ghost" disabled={!dirty} onClick={() => form.reset()}>
          {t.common.cancel}
        </Button>
        <Button type="button" variant="primary" disabled={!dirty} loading={save.isPending} onClick={() => void submitAll()}>
          {t.common.save}
        </Button>
      </div>
    </div>
  )
  const sectionForm = (owner: ServiceSettingsTab, children: React.ReactNode) => (
    <form
      data-settings-form={owner}
      className="flex flex-col gap-4"
      onSubmit={(e) => {
        e.preventDefault()
        void submitAll()
      }}
    >
      {children}
      {canWrite && owner === tab && saveBar}
    </form>
  )
  const linkRow = (to: '/o/$org/services/$service/variables' | '/o/$org/services/$service/domains', icon: React.ReactNode, body: string, action: string) => (
    <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg bg-fill-weak px-4 py-3">
      <span className="flex min-w-0 items-center gap-2 font-desc text-sm text-description [&_svg]:size-4 [&_svg]:shrink-0">
        {icon}
        {body}
      </span>
      <Button asChild size="sm" variant="ghost">
        <Link to={to} params={{ org, service: svc.id }} search={envSearch}>
          {action}
          <ArrowRight />
        </Link>
      </Button>
    </div>
  )

  return (
    <div className="flex flex-col gap-6">
      {!canWrite && <Callout>{t.common.readonlyHint}</Callout>}
      <ServiceSettingsTabList org={org} service={svc.id} tabs={tabs} current={tab} labels={labels} dirty={dirtyTabs} label={t.settings.tabsLabel} unsavedLabel={t.settings.unsaved} />

      <ServiceSettingsPanel tab="general" current={tab}>
        {sectionForm('general', (
          <>
          {isStatic && <ArtifactFields org={org} svc={svc} disabled={!canWrite}
            value={v.staticConfig.artifact}
            onChange={(artifact) => form.setFieldValue('staticConfig', { ...v.staticConfig, artifact })}
          />}
          {!uploadOnly && <SettingsCard icon={svc.source.type === 'git' ? <GitBranch /> : <Package />} title={t.settings.source} description={isStatic ? undefined : t.settings.sourceHint}>
            <div className="grid gap-5 sm:grid-cols-2">
              {svc.source.type === 'git' ? (
                <>
                  <div className="sm:col-span-2">
                    {text(
                      'repoUrl',
                      t.wizard.repoUrl,
                      undefined,
                      (x) => (isStatic && !x.trim() ? undefined : !RE.repoUrl.test(x.trim()) ? t.wizard.repoUrlInvalid : undefined),
                    )}
                  </div>
                  {text('branch', t.wizard.branch)}
                  {text('subdir', t.wizard.subdir, t.wizard.subdirHint)}
                  {!isStatic && text('dockerfilePath', t.wizard.dockerfile, t.wizard.dockerfileHint)}
                </>
              ) : svc.source.type === 'image' ? (
                <>
                  <div className="sm:col-span-2">{text('image', t.wizard.image, undefined, (x) => (!RE.image.test(x.trim()) ? t.wizard.imageInvalid : undefined))}</div>
                  <form.Field name="registryCredential">{(f) => <Field label={t.remoteBuild.credential} htmlFor="s-registry-credential">
                    <NativeSelect id="s-registry-credential" aria-label={t.remoteBuild.credential} disabled={!can(role, 'owner') || credentials.isError} value={f.state.value} onChange={(e) => f.handleChange(e.target.value)}>
                      <option value="">{t.remoteBuild.none}</option>
                      {f.state.value && !credentials.data?.items.some(c => c.id === f.state.value) && <option value={f.state.value}>{f.state.value}</option>}
                      {credentials.data?.items.map(c => <option key={c.id} value={c.id}>{c.name} · {c.server}</option>)}
                    </NativeSelect>
                  </Field>}</form.Field>
                </>
              ) : null}
              {isDb && svc.source.database_kind === 'postgres' && (
                <form.Field name="databasePoolMode">{(f) => (
                  <Field label={t.db.poolMode} hint={t.db.poolModeHint} htmlFor="s-database-pool-mode">
                    <NativeSelect id="s-database-pool-mode" disabled={!canWrite} value={f.state.value} onChange={(e) => f.handleChange(e.target.value as 'transaction' | 'session')}>
                      <option value="transaction">{t.db.poolTransaction}</option>
                      <option value="session">{t.db.poolSession}</option>
                    </NativeSelect>
                  </Field>
                )}</form.Field>
              )}
              {isDb ? (
                <p className="sm:col-span-2 font-desc text-sm text-description">{t.db.managedStartup}</p>
              ) : isStatic ? null : (
                <div className="sm:col-span-2">
                  <form.Field name="command">
                    {(f) => (
                      <Field label={t.wizard.command} hint={t.wizard.commandHint}>
                        <CommandEditor id="s-command" disabled={!canWrite || isWorker} value={f.state.value} onChange={(x) => f.handleChange(x)} />
                      </Field>
                    )}
                  </form.Field>
                  <form.Field name="entrypoint">
                    {(f) => (
                      <Field label={t.wizard.entrypoint} hint={t.wizard.entrypointHint}>
                        <CommandEditor id="s-entrypoint" label={t.wizard.entrypoint} disabled={!canWrite || isWorker} value={f.state.value} onChange={(x) => f.handleChange(x)} />
                      </Field>
                    )}
                  </form.Field>
                </div>
              )}
            </div>
          </SettingsCard>}
          </>
        ))}
      </ServiceSettingsPanel>

      <ServiceSettingsPanel tab="deploy" current={tab}>
        {tabMounted('deploy') && !uploadOnly && svc.source.type === 'git' && <BuildSettings key={svc.id + JSON.stringify(svc.build) + svc.production_deploy} org={org} svc={svc} />}
        {sectionForm('deploy', (
          <SettingsCard icon={<Rocket />} title={isStatic ? t.staticSite.sectionTitle : t.settings.deployCard} description={isStatic ? t.staticSite.sectionHint : t.settings.deployCardHint}>
            <div className="flex flex-col gap-6">
              {!isStatic && (
                <>
                  <div>
                    <div className="mb-1.5 text-base font-medium text-title">{t.wizard.strategy}</div>
                    <form.Field name="strategy">
                      {(f) => (
                        <div role="radiogroup" aria-label={t.wizard.strategy} className="grid gap-2 sm:grid-cols-2">
                          {STRATEGIES.map((s) => {
                            const active = (clustered ? 'rolling' : stateful ? 'recreate' : f.state.value) === s
                            return (
                              <button
                                key={s}
                                type="button"
                                role="radio"
                                aria-checked={active}
                                disabled={!canWrite || (clustered ? s !== 'rolling' : stateful && s !== 'recreate')}
                                onClick={() => f.handleChange(s)}
                                className={cn(
                                  'flex items-start gap-2.5 rounded-lg border border-transparent bg-fill-weak px-3.5 py-2.5 text-left transition-[border-color,background-color] duration-100 hover:border-border hover:bg-fill disabled:cursor-not-allowed disabled:opacity-50 disabled:hover:border-transparent disabled:hover:bg-fill-weak',
                                  active && 'border-primary bg-surface shadow-xs hover:border-primary hover:bg-surface',
                                )}
                              >
                                <span className={cn('mt-0.5 grid size-4 shrink-0 place-items-center rounded-full border border-border', active && 'border-primary')}>
                                  {active && <span className="size-2 rounded-full bg-primary" />}
                                </span>
                                <span>
                                  <span className="block text-base font-medium text-title">{t.wizard.strategies[s].name}</span>
                                  <span className="block font-desc text-xs text-description">{t.wizard.strategies[s].hint}</span>
                                </span>
                              </button>
                            )
                          })}
                        </div>
                      )}
                    </form.Field>
                  </div>
                  {v.strategy === 'canary' && !stateful && <div className="sm:w-1/2">{num('canaryPercent', t.wizard.canaryPercent)}</div>}
                </>
              )}
              {uploadOnly ? null : isDb || isWorker ? (
                text('healthPath', t.wizard.healthPath, t.wizard.healthPathHint)
              ) : (
                <form.Field name="kindFields">
                  {(f) => (
                    <ServiceKindSettings
                      value={f.state.value}
                      saved={kindFields(svc).kind}
                      onChange={(x) => f.handleChange(x)}
                      disabled={!canWrite}
                      healthPath={text('healthPath', t.wizard.healthPath, t.wizard.healthPathHint)}
                    />
                  )}
                </form.Field>
              )}
              {isStatic && (
                <form.Field name="staticConfig">
                  {(f) => (
                    <StaticSiteFields
                      org={org}
                      projectId={svc.project_id}
                      value={f.state.value}
                      onChange={(sc) => f.handleChange(sc)}
                      disabled={!canWrite}
                      showBuildFields={!!v.repoUrl.trim() || !!svc.source.github_repo_id || !!svc.source.git_repo_id}
                      showStorage={false}
                      idPrefix="settings-static"
                    />
                  )}
                </form.Field>
              )}
            </div>
          </SettingsCard>
        ))}
        {!uploadOnly && linkRow('/o/$org/services/$service/variables', <SlidersHorizontal />, t.settings.variablesLink, t.settings.variablesOpen)}
        {tabMounted('deploy') && !isDb && !uploadOnly && <ServiceDeployHooks org={org} svc={svc} canWrite={canWrite} />}
      </ServiceSettingsPanel>

      <ServiceSettingsPanel tab="networking" current={tab}>
        {tabMounted('networking') && svc.kind === 'static' && <StaticAccessCard />}
        {sectionForm('networking', (
          <SettingsCard description={isStatic ? undefined : t.settings.networkCardHint}>
            <div className="flex flex-col gap-6">
              {background ? (
                <p className="font-desc text-sm text-description">{t.serviceKind.backgroundNote}</p>
              ) : isStatic ? (
                toggleList(['public'])
              ) : (
                <>
                  <div className="grid gap-5 sm:grid-cols-2">{num('port', t.wizard.port, t.wizard.portHint, isWorker)}</div>
                  {toggleList(['public'])}
                </>
              )}
            </div>
          </SettingsCard>
        ))}
        {!isDb && linkRow('/o/$org/services/$service/domains', <Globe />, t.settings.domainsLink, t.settings.domainsOpen)}
        {tabMounted('networking') && svc.public && (svc.port > 0 || svc.kind === 'static') && !isDb && <ServiceEdgeCacheSettings org={org} service={svc.id} />}
        {tabMounted('networking') && svc.public && (isStatic ? evumiTracked : svc.port > 0) && !isDb && <ServiceAnalyticsSettings org={org} service={svc.id} />}
        {tabMounted('networking') && svc.public && svc.port > 0 && !isDb && !svc.stateful && !svc.volumes?.length && <ServiceGeoSettings org={org} service={svc.id} />}
      </ServiceSettingsPanel>

      <ServiceSettingsPanel tab="resources" current={tab}>
        {isStatic ? (
          <>
            {tabMounted('resources') && <StaticEdgeStatusCard />}
            {sectionForm('resources', (
              <StaticStorageFields
                org={org}
                projectId={svc.project_id}
                value={v.staticConfig}
                onChange={(sc) => form.setFieldValue('staticConfig', sc)}
                disabled={!canWrite}
                idPrefix="settings-static"
              />
            ))}
            {tabMounted('resources') && svc.kind === 'static' && (
              <Readiness org={org} service={svc.id} database={false} worker={false} legacyWorkerVolume={false} />
            )}
          </>
        ) : (
          <>
            {sectionForm('resources', (
              <SettingsCard description={t.settings.resourcesCardHint}>
                <div className="flex flex-col gap-6">
                  {unusedWorkerVolume && (
                    <Callout
                      tone="info"
                      title={w.unusedVolumeTitle}
                      action={canWrite ? <Button type="button" size="sm" loading={dropVolume.isPending} onClick={() => dropVolume.mutate()}>{w.dropVolume}</Button> : undefined}
                    >
                      {w.unusedVolumeBody}
                    </Callout>
                  )}
                  <div className="grid gap-5 sm:grid-cols-2">
                    <div className="sm:col-span-2">
                      <ServiceReplicas
                        org={org}
                        svc={svc}
                        canWrite={canWrite}
                        production={env.kind === 'production'}
                        envId={env.id}
                        entered={v.replicas}
                        fixedInput={num('replicas', t.wizard.replicasLabel, replicasHint, stateful && !clustered)}
                      />
                    </div>
                    {num('cpu', t.wizard.cpu)}
                    {num('cpuRequest', t.wizard.cpuRequest, t.wizard.cpuRequestHint)}
                    {num('memoryMb', t.wizard.memory)}
                    {num('memoryRequest', t.wizard.memoryRequest, t.wizard.memoryRequestHint)}
                    <form.Field name="memoryPriority">
                      {(f) => (
                        <Field label={t.wizard.memoryPriority} hint={t.wizard.memoryPriorityHint} htmlFor="s-memoryPriority">
                          <NativeSelect id="s-memoryPriority" disabled={!canWrite} value={f.state.value} onChange={(e) => f.handleChange(e.target.value as MemoryPriority | '')}>
                            <option value="">{t.wizard.memoryPriorities.auto}</option>
                            <option value="low">{t.wizard.memoryPriorities.low}</option>
                            <option value="normal">{t.wizard.memoryPriorities.normal}</option>
                            <option value="high">{t.wizard.memoryPriorities.high}</option>
                          </NativeSelect>
                        </Field>
                      )}
                    </form.Field>
                  </div>
                  {stateToggles.length > 0 && toggleList(stateToggles)}
                  {overlapApplies(svc) && v.volumeOverlap && (
                    <Callout tone="warn" title={t.settings.volumeOverlapWarnTitle}>
                      {t.settings.volumeOverlapWarn}
                    </Callout>
                  )}
                </div>
              </SettingsCard>
            ))}
            {tabMounted('resources') && svc.source.type !== 'database' && svc.source.type !== 'worker' && <ScaleToZeroCard org={org} svc={svc} canWrite={canEditArch} />}
            {tabMounted('resources') && svc.source.type !== 'database' && svc.source.type !== 'worker' && <DuckDBCard org={org} svc={svc} canWrite={canWrite} />}
            {tabMounted('resources') && <ServiceDeploymentRegions org={org} svc={svc} env={env} canWrite={canWrite} />}
            {tabMounted('resources') && me.platform_admin && ownVolumes(svc).length > 0 && <ServiceNodeMigration org={org} svc={svc} env={env} />}
          </>
        )}
      </ServiceSettingsPanel>

      {showOtel && (
        <ServiceSettingsPanel tab="otel" current={tab}>
          {tabMounted('otel') && <ServiceOTelSettings org={org} svc={svc} env={env} canWrite={canWrite} />}
        </ServiceSettingsPanel>
      )}

      {canWrite && (
        <ServiceSettingsPanel tab="danger" current={tab}>
          {tabMounted('danger') && <ServicePauseCard org={org} svc={svc} />}
          <SettingsCard
            danger
            icon={<Trash2 />}
            title={t.settings.deleteService}
            description={svc.owner_service_id ? t.settings.deleteOwnedHint : t.settings.deleteServiceHint}
            footer={
              <>
                <span className="hidden sm:block" />
                <Button type="button" variant="danger" disabled={!!svc.owner_service_id || confirm !== svc.name} loading={del.isPending} onClick={() => del.mutate()}>
                  {t.settings.deleteService}
                </Button>
              </>
            }
          >
            {!svc.owner_service_id && <div className="flex flex-col gap-3">
              {tabMounted('danger') && <ServiceDeleteImpact org={org} svc={svc} envs={envs} />}
              <p className="font-desc text-xs text-description">{t.deleteImpact.offline}</p>
              <Input
                placeholder={t.common.typeToConfirm(svc.name)}
                aria-label={t.common.typeToConfirm(svc.name)}
                value={confirm}
                onChange={(e) => setConfirm(e.target.value)}
                className="sm:max-w-80"
              />
            </div>}
          </SettingsCard>
        </ServiceSettingsPanel>
      )}

    </div>
  )
}

function duckValues(d: DuckDB | null | undefined, addressing?: boolean) {
  return {
    mountPath: d?.mount_path ?? '/data/duckdb',
    writer: (d?.writer ?? '') as DuckDBWriter | '',
    addressing: !!addressing,
    storage: (d?.storage ?? 'local') as DuckDBStorage,
    bucket: d?.r2?.bucket ?? '',
    endpoint: d?.r2?.endpoint ?? '',
    region: d?.r2?.region ?? 'auto',
    prefix: d?.r2?.prefix ?? '',
  }
}

/**
 * The service's embedded DuckDB database. It has its own save: adding one changes how the
 * service deploys (stateful, 1 replica), and the server fixes where the data lives after the
 * first deploy (a 422 explains it).
 */
function DuckDBCard({ org, svc, canWrite }: { org: string; svc: Service; canWrite: boolean }) {
  const t = useT()
  const d = t.settings.duckdb
  const qc = useQueryClient()
  const [adding, setAdding] = React.useState(false)
  const [v, setV] = React.useState(() => duckValues(svc.duckdb, svc.instance_addressing))
  const [migrated, setMigrated] = React.useState(false)
  React.useEffect(() => {
    setV(duckValues(svc.duckdb, svc.instance_addressing))
    setAdding(false)
    setMigrated(false)
  }, [svc.id, svc.duckdb, svc.instance_addressing])
  // Moving an existing database to lease-v1 moves it into the bucket: the owner confirms the
  // data is already there, the API refuses it otherwise once the service has deployed.
  const toLease = !!svc.duckdb && svc.duckdb.writer !== 'lease-v1' && v.writer === 'lease-v1'
  const save = useMutation({
    mutationFn: (body: DuckDB | null) =>
      api.updateService(org, svc.id, {
        duckdb: body,
        ...(body ? { instance_addressing: v.addressing } : {}),
        // lease-v1 keeps nothing on a volume, so the move drops them (the API refuses it otherwise).
        ...(body && toLease ? { confirm_migrated: migrated, volumes: [] } : {}),
      }),
    onSuccess: (s) => {
      qc.setQueryData(qk.service(org, svc.id), s)
      void qc.invalidateQueries({ queryKey: qk.check(org, svc.id) })
      toast(t.settings.saveOk)
    },
    onError: (e) => toastError(t, e),
  })
  const submit = () =>
    save.mutate({
      mount_path: v.mountPath.trim(),
      ...(v.writer ? { writer: v.writer } : {}),
      storage: v.storage,
      ...(v.storage === 'r2' ? { r2: { bucket: v.bucket.trim(), endpoint: v.endpoint.trim(), region: v.region.trim(), prefix: v.prefix.trim() } } : {}),
    })
  const field = (name: 'mountPath' | 'bucket' | 'endpoint' | 'region' | 'prefix', label: string, hint?: string) => (
    <Field label={label} hint={hint} htmlFor={`duck-${name}`}>
      <Input id={`duck-${name}`} disabled={!canWrite} value={v[name]} onChange={(e) => setV({ ...v, [name]: e.target.value })} className="font-mono" />
    </Field>
  )
  const dirty = JSON.stringify(v) !== JSON.stringify(duckValues(svc.duckdb, svc.instance_addressing))

  if (!svc.duckdb && !adding) {
    // Most services never need DuckDB: one quiet line instead of a whole card.
    if (!canWrite) return null
    return (
      <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg bg-fill-weak px-4 py-3">
        <span className="flex min-w-0 items-center gap-2 font-desc text-sm text-description">
          <Database className="size-4 shrink-0" />
          {d.offer}
        </span>
        <Button type="button" size="sm" variant="ghost" aria-expanded={false} onClick={() => setAdding(true)}>
          {d.add}
        </Button>
      </div>
    )
  }

  return (
    <SettingsCard
      icon={<Database />}
      title={d.title}
      description={d.hint}
      footer={
        canWrite && (
          <>
            <p className="flex items-center gap-1.5 font-desc text-sm text-description">
              <Info className="size-3.5 shrink-0" />
              {d.fixedHint}
            </p>
            <div className="flex justify-end gap-2">
              {svc.duckdb ? (
                <>
                  <Button type="button" variant="ghost" disabled={save.isPending} onClick={() => save.mutate(null)}>
                    {d.remove}
                  </Button>
                  <Button type="button" variant="primary" disabled={!dirty || (toLease && !migrated)} loading={save.isPending} onClick={submit}>
                    {t.common.save}
                  </Button>
                </>
              ) : (
                <>
                  <Button type="button" variant="ghost" disabled={save.isPending} onClick={() => {
                    setV(duckValues(svc.duckdb, svc.instance_addressing))
                    setAdding(false)
                  }}>
                    {t.common.cancel}
                  </Button>
                  <Button type="button" variant="primary" loading={save.isPending} onClick={submit}>
                    {d.add}
                  </Button>
                </>
              )}
            </div>
          </>
        )
      }
    >
      <div className="flex flex-col gap-5">
        <div role="radiogroup" aria-label={d.writer} className="grid gap-2 sm:grid-cols-3">
          {(['', 'handoff-v1', 'lease-v1'] as const).map((w) => {
            const active = v.writer === w
            const text = d.writers[w || 'single']
            return (
              <button
                key={w || 'single'}
                type="button"
                role="radio"
                aria-checked={active}
                disabled={!canWrite}
                // A lease writer keeps DuckDB in object storage and reaches its peers by address.
                onClick={() => setV(w === 'lease-v1' ? { ...v, writer: w, storage: 'r2', addressing: true } : { ...v, writer: w })}
                className={cn(
                  'flex items-start gap-2.5 rounded-lg border border-transparent bg-fill-weak px-3.5 py-2.5 text-left transition-[border-color,background-color] duration-100 hover:border-border hover:bg-fill disabled:cursor-not-allowed disabled:opacity-50 disabled:hover:border-transparent disabled:hover:bg-fill-weak',
                  active && 'border-primary bg-surface shadow-xs hover:border-primary hover:bg-surface',
                )}
              >
                <span className={cn('mt-0.5 grid size-4 shrink-0 place-items-center rounded-full border border-border', active && 'border-primary')}>
                  {active && <span className="size-2 rounded-full bg-primary" />}
                </span>
                <span>
                  <span className="block text-base font-medium text-title">{text.name}</span>
                  <span className="block font-desc text-xs text-description">{text.hint}</span>
                </span>
              </button>
            )
          })}
        </div>
        {v.writer && <p className="font-desc text-sm text-description">{d.writerLabel('dev.berth.duckdb.writer', v.writer)}</p>}
        <div className="flex items-start justify-between gap-4 rounded-lg bg-fill-weak px-3.5 py-3">
          <div className="min-w-0">
            <label htmlFor="duck-addressing" className="cursor-pointer text-base font-medium text-title">{d.addressing}</label>
            <p className="mt-0.5 font-desc text-xs text-description">{d.addressingHint('BERTH_INSTANCE_HOST')}</p>
          </div>
          <Switch id="duck-addressing" className="mt-0.5 shrink-0" disabled={!canWrite} checked={v.addressing} onCheckedChange={(c) => setV({ ...v, addressing: c })} aria-label={d.addressing} />
        </div>
        {toLease && (
          <div className="flex items-start justify-between gap-4 rounded-lg bg-fill-weak px-3.5 py-3">
            <div className="min-w-0">
              <label htmlFor="duck-migrated" className="cursor-pointer text-base font-medium text-title">{d.confirmMigrated}</label>
              <p className="mt-0.5 font-desc text-xs text-description">{d.confirmMigratedHint}</p>
            </div>
            <Switch id="duck-migrated" className="mt-0.5 shrink-0" disabled={!canWrite} checked={migrated} onCheckedChange={setMigrated} aria-label={d.confirmMigrated} />
          </div>
        )}
        {field('mountPath', d.mountPath, d.mountPathHint)}
        <div role="radiogroup" aria-label={d.storage} className="grid gap-2 sm:grid-cols-2">
          {(['local', 'r2'] as const).map((s) => {
            const active = v.storage === s
            return (
              <button
                key={s}
                type="button"
                role="radio"
                aria-checked={active}
                disabled={!canWrite || (s === 'local' && v.writer === 'lease-v1')}
                onClick={() => setV({ ...v, storage: s })}
                className={cn(
                  'flex items-start gap-2.5 rounded-lg border border-transparent bg-fill-weak px-3.5 py-2.5 text-left transition-[border-color,background-color] duration-100 hover:border-border hover:bg-fill disabled:cursor-not-allowed disabled:opacity-50 disabled:hover:border-transparent disabled:hover:bg-fill-weak',
                  active && 'border-primary bg-surface shadow-xs hover:border-primary hover:bg-surface',
                )}
              >
                <span className={cn('mt-0.5 grid size-4 shrink-0 place-items-center rounded-full border border-border', active && 'border-primary')}>
                  {active && <span className="size-2 rounded-full bg-primary" />}
                </span>
                <span>
                  <span className="block text-base font-medium text-title">{d.storages[s].name}</span>
                  <span className="block font-desc text-xs text-description">{d.storages[s].hint}</span>
                </span>
              </button>
            )
          })}
        </div>
        {v.storage === 'r2' ? (
          <>
            <div className="grid gap-5 sm:grid-cols-2">
              {field('bucket', d.bucket)}
              {field('endpoint', d.endpoint, d.endpointHint)}
              {field('region', d.region)}
              {field('prefix', d.prefix, d.prefixHint)}
            </div>
            <Callout title={d.credentialsTitle}>{d.credentials('DUCKDB_S3_ACCESS_KEY_ID', 'DUCKDB_S3_SECRET_ACCESS_KEY')}</Callout>
          </>
        ) : (
          <>
            <Callout tone="warn">{d.localWarn}</Callout>
            <Callout>{d.multiRegion}</Callout>
          </>
        )}
      </div>
    </SettingsCard>
  )
}
