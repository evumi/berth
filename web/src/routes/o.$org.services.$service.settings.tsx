import { ServiceGeoSettings } from '@/components/geo-settings'
import { ServiceEdgeCacheSettings } from '@/components/edge-cache-settings'
import { ServiceAnalyticsSettings } from '@/components/analytics-collection'
import { BuildSettings } from '@/components/build-settings'
import { useWorkerText } from '@/components/worker/text'
import * as React from 'react'
import { createFileRoute, useNavigate } from '@tanstack/react-router'
import { useForm, useStore } from '@tanstack/react-form'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Database, GitBranch, Info, Package, SlidersHorizontal, Trash2 } from 'lucide-react'
import { api } from '@/lib/api'
import { qk } from '@/lib/queries'
import type { DuckDB, DuckDBStorage, DuckDBWriter, Service, Strategy } from '@/lib/types'
import { cn } from '@/lib/utils'
import { fieldError, RE } from '@/lib/form'
import { isD2Database, isReplicableDatabase } from '@/lib/database-cluster'
import { commandPatch } from '@/lib/command'
import { useT } from '@/i18n'
import { can, toastError, useOrgRole } from '@/components/shell'
import { useServiceEnv } from '@/components/service-ctx'
import { ServiceDeleteImpact } from '@/components/delete-impact'
import { CommandEditor } from '@/components/command-editor'
import { Button } from '@/components/ui/button'
import { Field, Input } from '@/components/ui/input'
import { Switch } from '@/components/ui/menu'
import { Callout, toast } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/services/$service/settings')({
  component: SettingsTab,
})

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
    cpu: String(s.resources.cpu_milli / 1000),
    cpuRequest: String(s.resources.cpu_request_milli || 0),
    memoryMb: String(s.resources.memory_mb),
    command: [...(s.command ?? [])],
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
  const { org, svc, envs } = useServiceEnv()
  const role = useOrgRole(org)
  const canWrite = can(role, 'member')
  const credentials = useQuery({ queryKey: qk.registryCredentials(org), queryFn: () => api.registryCredentials(org), enabled: can(role, 'owner') && svc.source.type === 'image' })
  const qc = useQueryClient()
  const navigate = useNavigate()
  const [confirm, setConfirm] = React.useState('')
  // A D2 database with replicas never goes back to one: its standalone server would open member
  // 0's copy, which may be behind.
  const minReplicas = isD2Database(svc) && svc.replicas > 1 ? 2 : 1

  const save = useMutation({
    mutationFn: (v: ReturnType<typeof toValues>) => {
      const stateful = effectiveStateful(svc, v)
      const overlapChanged = overlapApplies(svc) && v.volumeOverlap !== !!svc.volume_overlap
      const statefulChanged = stateful !== svc.stateful
      const clustered = isReplicableDatabase(svc)
      const replicas = clustered ? Math.min(5, Math.max(minReplicas, Math.trunc(Number(v.replicas) || 1))) : stateful ? 1 : Math.max(1, Number(v.replicas) || 1)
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
        port: Math.max(0, Number(v.port) || 0),
        public: v.public,
        // Statefulness, replicas and strategy go out only when the user changed them (or the
        // overlap switch), so an unrelated save never rewrites how the service deploys.
        ...(statefulChanged || overlapChanged ? { stateful } : {}),
        ...(statefulChanged || replicas !== svc.replicas ? { replicas } : {}),
        ...(statefulChanged || overlapChanged || strategy !== svc.strategy ? { strategy } : {}),
        canary_percent: v.strategy === 'canary' ? Number(v.canaryPercent) || 10 : undefined,
        health: { path: v.healthPath.trim() },
        resources: { cpu_request_milli: Math.round(Number(v.cpuRequest) || 0), cpu_milli: Math.round((Number(v.cpu) || 1) * 1000), memory_mb: Number(v.memoryMb) || 512 },
        // Only a changed argv goes out, so an untouched command is never rewritten.
        command: svc.source.type === 'database' ? undefined : commandPatch(svc.command, v.command),
        ...(overlapChanged ? { volume_overlap: v.volumeOverlap } : {}),
      })
    },
    onSuccess: (s) => {
      qc.setQueryData(qk.service(org, svc.id), s)
      void qc.invalidateQueries({ queryKey: qk.check(org, svc.id) })
      void qc.invalidateQueries({ queryKey: qk.services(org, svc.project_id) })
      form.reset(toValues(s))
      toast(t.settings.saveOk)
    },
    onError: (e) => toastError(t, e),
  })

  const form = useForm({ defaultValues: toValues(svc), onSubmit: ({ value }) => save.mutate(value) })
  const v = useStore(form.store, (s) => s.values)
  const dirty = useStore(form.store, (s) => s.isDirty)
  const stateful = effectiveStateful(svc, v)
  const isDb = svc.source.type === 'database'
  const clustered = isReplicableDatabase(svc)
  const isWorker = svc.source.type === 'worker'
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
  const toggles: ('public' | 'stateful' | 'volumeOverlap')[] = ['public']
  if (!isDb && !isWorker) toggles.push(overlapApplies(svc) ? 'volumeOverlap' : 'stateful')

  const del = useMutation({
    mutationFn: () => api.deleteService(org, svc.id),
    onSuccess: () => {
      toast(t.settings.deleteOk)
      void qc.invalidateQueries({ queryKey: qk.services(org, svc.project_id) })
      navigate({ to: '/o/$org/projects/$project', params: { org, project: svc.project_id } })
    },
    onError: (e) => toastError(t, e),
  })

  const text = (name: 'repoUrl' | 'branch' | 'subdir' | 'dockerfilePath' | 'image' | 'healthPath', label: string, hint?: string, validate?: (x: string) => string | undefined) => (
    <form.Field name={name} validators={validate ? { onChange: ({ value }) => validate(value) } : undefined}>
      {(f) => (
        <Field label={label} hint={hint} htmlFor={`s-${name}`} error={fieldError(f)}>
          <Input id={`s-${name}`} disabled={!canWrite || (isWorker && name === 'healthPath')} value={f.state.value} onBlur={f.handleBlur} onChange={(e) => f.handleChange(e.target.value)} aria-invalid={!!fieldError(f)} className="font-mono" />
        </Field>
      )}
    </form.Field>
  )
  const num = (name: 'port' | 'replicas' | 'canaryPercent' | 'cpu' | 'cpuRequest' | 'memoryMb', label: string, hint?: string, disabled?: boolean) => (
    <form.Field name={name}>
      {(f) => (
        <Field label={label} hint={hint} htmlFor={`s-${name}`}>
          <Input id={`s-${name}`} type="number" min={name === 'replicas' ? minReplicas : name === 'cpuRequest' ? 0 : name === 'cpu' ? 0.01 : undefined} max={name === 'replicas' && clustered ? 5 : name === 'cpuRequest' ? Math.round(Number(v.cpu) * 1000) : name === 'cpu' ? 64 : undefined} step={name === 'cpu' ? 0.01 : 1} disabled={!canWrite || disabled} value={f.state.value} onChange={(e) => f.handleChange(e.target.value)} />
        </Field>
      )}
    </form.Field>
  )

  return (
    <> <form
      className="flex flex-col gap-6"
      onSubmit={(e) => {
        e.preventDefault()
        void form.handleSubmit()
      }}
    >
      {!canWrite && <Callout>{t.common.readonlyHint}</Callout>}
      <SettingsCard icon={svc.source.type === 'git' ? <GitBranch /> : <Package />} title={t.settings.source} description={t.settings.sourceHint}>
        <div className="grid gap-5 sm:grid-cols-2">
          {svc.source.type === 'git' ? (
            <>
              <div className="sm:col-span-2">{text('repoUrl', t.wizard.repoUrl, undefined, (x) => (!RE.repoUrl.test(x.trim()) ? t.wizard.repoUrlInvalid : undefined))}</div>
              {text('branch', t.wizard.branch)}
              {text('subdir', t.wizard.subdir, t.wizard.subdirHint)}
              {text('dockerfilePath', t.wizard.dockerfile, t.wizard.dockerfileHint)}
            </>
          ) : svc.source.type === 'image' ? (
            <>
              <div className="sm:col-span-2">{text('image', t.wizard.image, undefined, (x) => (!RE.image.test(x.trim()) ? t.wizard.imageInvalid : undefined))}</div>
              <form.Field name="registryCredential">{(f) => <Field label={t.remoteBuild.credential}>
                <select aria-label={t.remoteBuild.credential} className="h-9 w-full rounded-md border border-border-light bg-surface-medium px-3 text-sm disabled:opacity-50" disabled={!can(role, 'owner') || credentials.isError} value={f.state.value} onChange={(e) => f.handleChange(e.target.value)}>
                  <option value="">{t.remoteBuild.none}</option>
                  {f.state.value && !credentials.data?.items.some(c => c.id === f.state.value) && <option value={f.state.value}>{f.state.value}</option>}
                  {credentials.data?.items.map(c => <option key={c.id} value={c.id}>{c.name} · {c.server}</option>)}
                </select>
              </Field>}</form.Field>
            </>
          ) : null}
          {isDb && svc.source.database_kind === 'postgres' && (
            <form.Field name="databasePoolMode">{(f) => (
              <Field label={t.db.poolMode} hint={t.db.poolModeHint} htmlFor="s-database-pool-mode">
                <select id="s-database-pool-mode" className="h-9 w-full rounded-md border border-border-light bg-surface-medium px-3 text-sm disabled:opacity-50" disabled={!canWrite} value={f.state.value} onChange={(e) => f.handleChange(e.target.value as 'transaction' | 'session')}>
                  <option value="transaction">{t.db.poolTransaction}</option>
                  <option value="session">{t.db.poolSession}</option>
                </select>
              </Field>
            )}</form.Field>
          )}
          {isDb ? <p className="sm:col-span-2 font-desc text-sm text-description">{t.db.managedStartup}</p> : <div className="sm:col-span-2">
            <form.Field name="command">
              {(f) => (
                <Field label={t.wizard.command} hint={t.wizard.commandHint}>
                  <CommandEditor id="s-command" disabled={!canWrite || isWorker} value={f.state.value} onChange={(x) => f.handleChange(x)} />
                </Field>
              )}
            </form.Field>
          </div>}
        </div>
      </SettingsCard>

      {svc.source.type === 'git' && <BuildSettings key={svc.id + JSON.stringify(svc.build) + svc.production_deploy} org={org} svc={svc} />}

      <SettingsCard
        icon={<SlidersHorizontal />}
        title={t.settings.runtime}
        description={t.settings.runtimeHint}
        footer={
          canWrite && (
            <>
              <p className="flex items-center gap-1.5 font-desc text-sm text-description">
                <Info className="size-3.5 shrink-0" />
                {t.settings.saveHint}
              </p>
              <div className="flex justify-end gap-2">
                <Button type="button" variant="ghost" disabled={!dirty} onClick={() => form.reset()}>
                  {t.common.cancel}
                </Button>
                <Button type="submit" variant="primary" disabled={!dirty} loading={save.isPending}>
                  {t.common.save}
                </Button>
              </div>
            </>
          )
        }
      >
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
            {num('port', t.wizard.port, t.wizard.portHint, isWorker)}
            {num('replicas', t.wizard.replicasLabel, replicasHint, stateful && !clustered)}
            {num('cpu', t.wizard.cpu)}
            {num('cpuRequest', t.wizard.cpuRequest, t.wizard.cpuRequestHint)}
            {num('memoryMb', t.wizard.memory)}
          </div>
          {text('healthPath', t.wizard.healthPath, t.wizard.healthPathHint)}
          <div>
            <div className="mb-1.5 text-base font-medium text-title">{t.wizard.strategy}</div>
            <form.Field name="strategy">
              {(f) => (
                <div role="radiogroup" className="grid gap-2 sm:grid-cols-2">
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
                          'flex items-start gap-2.5 rounded-lg border border-border-light bg-surface-medium px-3 py-2.5 text-left transition-[border-color,background-color] duration-100 hover:border-border hover:bg-fill-weak disabled:cursor-not-allowed disabled:opacity-50 disabled:hover:bg-surface-medium',
                          active && 'border-primary bg-fill-weak hover:border-primary',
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
          <div className="divide-y divide-border-light rounded-lg border border-border-light bg-fill-weak">
            {toggles.map((name) => {
              const label = name === 'public' ? t.wizard.public : name === 'stateful' ? t.wizard.stateful : t.settings.volumeOverlap
              const hint = name === 'public' ? t.wizard.publicHint : name === 'stateful' ? t.wizard.statefulHint : t.settings.volumeOverlapHint
              return (
                <form.Field key={name} name={name}>
                  {(f) => (
                    <div className="flex items-center justify-between gap-4 px-3 py-2.5">
                      <div className="min-w-0">
                        <div className="text-base font-medium text-title">{label}</div>
                        <p className="mt-0.5 font-desc text-xs text-description">{hint}</p>
                      </div>
                      <Switch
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
          {overlapApplies(svc) && v.volumeOverlap && (
            <Callout tone="warn" title={t.settings.volumeOverlapWarnTitle}>
              {t.settings.volumeOverlapWarn}
            </Callout>
          )}
        </div>
      </SettingsCard>

      {svc.source.type !== 'database' && svc.source.type !== 'worker' && <DuckDBCard org={org} svc={svc} canWrite={canWrite} />}

      {canWrite && (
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
            <ServiceDeleteImpact org={org} svc={svc} envs={envs} />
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
      )}
    </form>
    {svc.public && svc.port > 0 && !isDb && <ServiceEdgeCacheSettings org={org} service={svc.id} />}
    {svc.public && svc.port > 0 && !isDb && <ServiceAnalyticsSettings org={org} service={svc.id} />}
    {svc.public && svc.port > 0 && !isDb && !svc.stateful && !svc.volumes?.length && <ServiceGeoSettings org={org} service={svc.id} />}
    </>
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
      <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-dashed border-border-light px-4 py-3">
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
                  'flex items-start gap-2.5 rounded-lg border border-border-light bg-surface-medium px-3 py-2.5 text-left transition-[border-color,background-color] duration-100 hover:border-border hover:bg-fill-weak disabled:cursor-not-allowed disabled:opacity-50',
                  active && 'border-primary bg-fill-weak hover:border-primary',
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
        <div className="flex items-center justify-between gap-4 rounded-lg border border-border-light bg-fill-weak px-3 py-2.5">
          <div className="min-w-0">
            <div className="text-base font-medium text-title">{d.addressing}</div>
            <p className="mt-0.5 font-desc text-xs text-description">{d.addressingHint('BERTH_INSTANCE_HOST')}</p>
          </div>
          <Switch disabled={!canWrite} checked={v.addressing} onCheckedChange={(c) => setV({ ...v, addressing: c })} aria-label={d.addressing} />
        </div>
        {toLease && (
          <div className="flex items-center justify-between gap-4 rounded-lg border border-border-light bg-fill-weak px-3 py-2.5">
            <div className="min-w-0">
              <div className="text-base font-medium text-title">{d.confirmMigrated}</div>
              <p className="mt-0.5 font-desc text-xs text-description">{d.confirmMigratedHint}</p>
            </div>
            <Switch disabled={!canWrite} checked={migrated} onCheckedChange={setMigrated} aria-label={d.confirmMigrated} />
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
                  'flex items-start gap-2.5 rounded-lg border border-border-light bg-surface-medium px-3 py-2.5 text-left transition-[border-color,background-color] duration-100 hover:border-border hover:bg-fill-weak disabled:cursor-not-allowed disabled:opacity-50',
                  active && 'border-primary bg-fill-weak hover:border-primary',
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

/** A Vercel-style settings group: title, description and fields, with an optional footer bar. */
function SettingsCard({
  icon,
  title,
  description,
  footer,
  danger,
  children,
}: {
  icon?: React.ReactNode
  title: React.ReactNode
  description?: React.ReactNode
  footer?: React.ReactNode
  danger?: boolean
  children: React.ReactNode
}) {
  return (
    <section className="min-w-0 overflow-hidden rounded-lg bg-surface-medium shadow-xs">
      <div className="flex flex-col gap-5 p-5 sm:p-6">
        <div className="flex items-start gap-2.5">
          {icon && <span className={cn('mt-1 shrink-0 [&_svg]:size-[18px]', danger ? 'text-danger-fg' : 'text-description')}>{icon}</span>}
          <div className="min-w-0">
            <h2 className={cn('text-2xl font-medium', danger ? 'text-danger-fg' : 'text-title')}>{title}</h2>
            {description && <p className="mt-1 text-pretty font-desc text-base text-description">{description}</p>}
          </div>
        </div>
        {children}
      </div>
      {footer && (
        <div
          className={cn(
            'flex flex-col gap-3 border-t px-5 py-3 sm:flex-row sm:items-center sm:justify-between sm:px-6',
            'border-border-light bg-fill-weak',
          )}
        >
          {footer}
        </div>
      )}
    </section>
  )
}
