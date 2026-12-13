import * as React from 'react'
import { Link, createFileRoute, useNavigate } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { Check, Database, HardDrive, Lock } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { BackupSchedule, DatabaseKind, DatabaseVersion } from '@/lib/types'
import { catalogVersions, creatableVersions, credentialMatches, defaultVersionId, eolState, parseVolumeSize, validCustomImage } from '@/lib/db-options'
import { can, useOrgRole } from '@/components/shell'
import { cn, serviceSlug } from '@/lib/utils'
import { errorText, useT } from '@/i18n'
import { pageDefaults } from '@/components/route-defaults'
import { DB_KINDS } from '@/components/backups'
import { BackupSchedulePicker } from '@/components/backup-schedule'
import { useBackupStorage } from '@/components/backup-storage'
import { clean, defaultSchedule } from '@/lib/backup-schedule'
import { Mono, PageHeader } from '@/components/common'
import { SourceIcon } from '@/components/source'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, Tile } from '@/components/ui/card'
import { Checkbox, Field, Input, NativeSelect } from '@/components/ui/input'
import { Callout, toast } from '@/components/ui/feedback'
import { RE } from '@/lib/form'

export const Route = createFileRoute('/o/$org/projects/$project/database')({
  loader: ({ context: { queryClient: qc }, params: { org, project } }) =>
    Promise.all([qc.ensureQueryData(q.project(org, project)), qc.ensureQueryData(q.services(org, project))]),
  ...pageDefaults,
  component: NewDatabase,
})

// The default versions (internal/panel/databases/catalog.go); the full list comes from
// GET /database-catalog, these are used until it loads or when it fails.
const DB_META: Record<DatabaseKind, { version: DatabaseVersion; port: number; url: string; token?: string; memory: number; color: string }> = {
  postgres: { version: fallback('17', 'PostgreSQL 17', 'postgres:17.11-alpine', '/var/lib/postgresql/data'), port: 5432, url: 'POSTGRES_URL', memory: 512, color: '#336791' },
  mysql: { version: fallback('8.4', 'MySQL 8.4 LTS', 'mysql:8.4.13', '/var/lib/mysql'), port: 3306, url: 'MYSQL_URL', memory: 1024, color: '#00758f' },
  redis: { version: fallback('7', 'Redis 7.4', 'redis:7.4.11-alpine', '/data'), port: 6379, url: 'REDIS_URL', memory: 256, color: '#d82c20' },
  mongodb: { version: fallback('8', 'MongoDB 8.0', 'mongo:8.0.34', '/data/db'), port: 27017, url: 'MONGODB_URL', memory: 1024, color: '#13aa52' },
  // libSQL authenticates with a token, which linked services get as a second variable.
  libsql: { version: fallback('0.24', 'libSQL server 0.24', 'ghcr.io/tursodatabase/libsql-server:v0.24.33', '/var/lib/sqld'), port: 8080, url: 'LIBSQL_URL', token: 'LIBSQL_AUTH_TOKEN', memory: 256, color: '#14b8a6' },
}

function fallback(id: string, label: string, image: string, mount: string): DatabaseVersion {
  return { id, label, engine: '', image, mount_path: mount, default: true, max_members: 5, license: '' }
}

const STORAGE_DEFAULTS = { min_gb: 1, max_gb: 16384, warn_percent: 80 }

function NewDatabase() {
  const t = useT()
  const { org, project } = Route.useParams()
  const navigate = useNavigate()
  const qc = useQueryClient()
  const role = useOrgRole(org)
  const owner = can(role, 'owner')
  const { data: services } = useSuspenseQuery(q.services(org, project))
  const catalog = useQuery(q.databaseCatalog())
  const credentials = useQuery({ queryKey: qk.registryCredentials(org), queryFn: () => api.registryCredentials(org), enabled: owner })
  const apps = services.items.filter((s) => s.source.type !== 'database')
  const [kind, setKind] = React.useState<DatabaseKind>('postgres')
  const [name, setName] = React.useState('postgres')
  const [touched, setTouched] = React.useState(false)
  const [links, setLinks] = React.useState<string[]>([])
  const [schedule, setSchedule] = React.useState<BackupSchedule>(() => defaultSchedule())
  const { state: storageState, canPreview, retentionDays, refresh } = useBackupStorage(org, project)
  const canEnable = storageState === 'configured'
  React.useEffect(() => {
    if (!canEnable) setSchedule(defaultSchedule())
  }, [canEnable])
  const [redisHA, setRedisHA] = React.useState(true)
  const [picked, setPicked] = React.useState<Partial<Record<DatabaseKind, string>>>({})
  const [customOn, setCustomOn] = React.useState(false)
  const [image, setImage] = React.useState('')
  const [credential, setCredential] = React.useState('')
  const [size, setSize] = React.useState('10')
  const meta = DB_META[kind]
  // End-of-life versions stay in the catalog for the databases that run them, not for new ones.
  const versions = creatableVersions(catalogVersions(catalog.data, kind, meta.version), new Date())
  const versionId = versions.some((v) => v.id === picked[kind]) ? picked[kind]! : defaultVersionId(versions)
  const version = versions.find((v) => v.id === versionId) ?? meta.version
  const storage = catalog.data?.storage ?? STORAGE_DEFAULTS
  const single = version.max_members <= 1
  const ha = kind === 'redis' && redisHA && !single
  const taken = services.items.some((s) => s.slug === serviceSlug(name))
  const nameOk = RE.serviceName.test(name) && !taken
  const custom = customOn && image.trim() !== ''
  const imageOk = !custom || validCustomImage(image)
  const usable = (credentials.data?.items ?? []).filter((c) => !custom || credentialMatches(image.trim(), c.server))
  // Only a credential that still matches the image's registry is sent; a stale pick is dropped.
  const pickedCredential = usable.some((c) => c.id === credential) ? credential : ''
  const sizeGB = parseVolumeSize(size, storage.min_gb, storage.max_gb)
  const valid = nameOk && imageOk && sizeGB !== null

  const create = useMutation({
    mutationFn: () => api.createDatabase(org, project, {
      name, kind, version: version.id, link_to: links, backup_schedule: clean(canEnable && schedule.enabled ? schedule : defaultSchedule()),
      replicas: kind === 'redis' ? (ha ? 3 : 1) : undefined,
      image: custom ? image.trim() : undefined, registry_credential_id: custom && owner ? pickedCredential || undefined : undefined, volume_size_gb: sizeGB ?? undefined,
    }),
    onError: (e) => {
      if (schedule.enabled && e instanceof ApiError && e.status === 422) void refresh()
    },
    onSuccess: (db) => {
      void qc.invalidateQueries({ queryKey: qk.services(org, project) })
      toast(t.db.created(db.name))
      navigate({ to: '/o/$org/services/$service/connection', params: { org, service: db.id } })
    },
  })

  return (
    <>
      <PageHeader title={t.db.newTitle} description={t.db.newSubtitle} />

      <form
        className="w-full max-w-3xl"
        onSubmit={(e) => {
          e.preventDefault()
          setTouched(true)
          if (valid) create.mutate()
        }}
        noValidate
      >
        <Card className="overflow-hidden">
          <div className="flex flex-col gap-6 pb-6">
            <div role="radiogroup" aria-label={t.db.kind} className="grid grid-cols-2 gap-2 sm:grid-cols-3 lg:grid-cols-5">
              {DB_KINDS.map((k) => {
                const active = k === kind
                return (
                  <button
                    key={k}
                    type="button"
                    role="radio"
                    aria-checked={active}
                    onClick={() => {
                      setKind(k)
                      if (!touched || name === kind) setName(k)
                    }}
                    className={cn(
                      'relative flex flex-col items-start gap-2.5 rounded-lg border border-border-light bg-surface-medium p-3 text-left transition-[border-color,background-color,box-shadow] duration-100 hover:border-border hover:bg-fill-weak',
                      active && 'border-primary bg-fill-weak shadow-[0_0_0_1px_var(--primary)] hover:border-primary',
                    )}
                  >
                    <Tile sm className="relative">
                      <Database />
                      <span
                        className="absolute -bottom-0.5 -right-0.5 size-2.5 rounded-full ring-2 ring-surface-medium"
                        style={{ background: DB_META[k].color }}
                        aria-hidden
                      />
                    </Tile>
                    <span>
                      <span className="block text-base font-medium text-title">{t.db.kinds[k]}</span>
                      <span className="block font-desc text-xs text-description">
                        {t.db.version} {k === kind ? version.id : DB_META[k].version.id}
                      </span>
                    </span>
                    {active && <Check className="absolute right-2.5 top-2.5 size-4 text-title" />}
                  </button>
                )
              })}
            </div>

            <div className="grid gap-4 sm:grid-cols-[1fr_10rem]">
              <Field
                label={t.wizard.serviceName}
                htmlFor="db-name"
                hint={t.db.nameHint(meta.port)}
                error={touched && !nameOk ? (taken ? t.db.nameTaken : t.wizard.serviceNameInvalid) : undefined}
              >
                <Input
                  id="db-name"
                  value={name}
                  onChange={(e) => {
                    setTouched(true)
                    setName(e.target.value.toLowerCase())
                  }}
                  aria-invalid={touched && !nameOk}
                  className="font-mono"
                />
              </Field>
              <Field label={t.db.version} htmlFor="db-version" hint={t.db.versionHint}>
                <NativeSelect id="db-version" value={version.id} disabled={versions.length < 2} onChange={(e) => setPicked((p) => ({ ...p, [kind]: e.target.value }))}>
                  {versions.map((v) => (
                    <option key={v.id} value={v.id}>
                      {v.label}{v.default ? ` · ${t.dbOptions.versionDefault}` : ''}
                    </option>
                  ))}
                </NativeSelect>
              </Field>
            </div>
            {(() => {
              const eol = eolState(version.eol, new Date())
              if (eol === 'none' && !single) return null
              return (
                <p className="-mt-3 flex flex-wrap items-center gap-2 font-desc text-sm text-description" data-testid="db-version-notes">
                  {eol === 'ended' && <Badge tone="warn">{t.dbOptions.versionEnded(version.eol!)}</Badge>}
                  {eol === 'supported' && <span>{t.dbOptions.versionEol(version.eol!)}</span>}
                  {single && <Badge tone="neutral">{t.dbOptions.versionSingle}</Badge>}
                </p>
              )
            })()}

            {kind === 'redis' && !single && <Field label={t.db.redisMode} htmlFor="db-redis-mode" hint={redisHA ? t.db.redisHAHint : t.db.statefulBody}>
              <NativeSelect id="db-redis-mode" value={redisHA ? 'ha' : 'single'} onChange={(e) => setRedisHA(e.target.value === 'ha')}>
                <option value="ha">{t.db.redisHA}</option>
                <option value="single">{t.db.redisSingle}</option>
              </NativeSelect>
            </Field>}

            <div className="flex flex-col gap-2">
              <div>
                <div className="text-base font-medium text-title">{t.db.linkTo}</div>
                <p className="mt-0.5 font-desc text-xs text-description">{meta.token ? t.db.linkToHintToken(meta.url, meta.token) : t.db.linkToHint(meta.url)}</p>
              </div>
              {apps.length === 0 ? (
                <p className="rounded-lg border border-dashed border-border px-3 py-4 text-center font-desc text-sm text-description">{t.db.noApps}</p>
              ) : (
                <div className="grid gap-1.5 sm:grid-cols-2">
                  {apps.map((s) => {
                    const on = links.includes(s.id)
                    return (
                      <label
                        key={s.id}
                        className={cn(
                          'flex cursor-pointer items-center gap-3 rounded-md border border-border-light px-3 py-2.5 transition-colors hover:bg-fill-weak',
                          on && 'border-primary bg-fill-weak',
                        )}
                      >
                        <Checkbox
                          checked={on}
                          onChange={(e) => setLinks((l) => (e.target.checked ? [...l, s.id] : l.filter((x) => x !== s.id)))}
                        />
                        <SourceIcon service={s} className="size-7" />
                        <span className="min-w-0 flex-1">
                          <span className="block truncate text-base font-medium text-title">{s.name}</span>
                          {on && <Mono className="block truncate text-xs text-success-fg">+ {meta.token ? `${meta.url}, ${meta.token}` : meta.url}</Mono>}
                        </span>
                      </label>
                    )
                  })}
                </div>
              )}
            </div>

            <section aria-labelledby="db-storage-title" className="flex flex-col gap-3 border-t border-border-light pt-5">
              <div className="flex items-start gap-2">
                <HardDrive className="mt-0.5 size-4 shrink-0 text-description" />
                <div className="min-w-0">
                  <div id="db-storage-title" className="text-base font-medium text-title">{t.dbOptions.storageTitle}</div>
                  <p className="mt-0.5 font-desc text-sm text-description">{t.dbOptions.persistentBody(version.mount_path)}</p>
                </div>
              </div>
              <Field
                label={t.dbOptions.sizeLabel}
                htmlFor="db-size"
                hint={t.dbOptions.sizeHint(storage.warn_percent)}
                error={sizeGB === null ? t.dbOptions.sizeInvalid(storage.min_gb, storage.max_gb) : undefined}
                className="sm:w-96"
              >
                <div className="flex items-center gap-2">
                  <Input id="db-size" inputMode="numeric" value={size} onChange={(e) => setSize(e.target.value)} aria-invalid={sizeGB === null} className="w-32 font-mono" />
                  <Badge tone="outline">{t.dbOptions.notEnforced}</Badge>
                </div>
              </Field>
            </section>

            <details className="group border-t border-border-light pt-5" open={customOn} onToggle={(e) => setCustomOn((e.target as HTMLDetailsElement).open)}>
              <summary className="cursor-pointer rounded-xs text-base font-medium text-title">{t.dbOptions.advanced}</summary>
              <div className="mt-3 flex flex-col gap-3">
                <Field
                  label={t.dbOptions.customImage}
                  htmlFor="db-image"
                  hint={t.dbOptions.customImageHint(version.label)}
                  error={!imageOk ? t.dbOptions.imageInvalid : undefined}
                  optional={t.common.optional}
                >
                  <Input id="db-image" value={image} placeholder={t.dbOptions.imagePlaceholder} onChange={(e) => setImage(e.target.value)} aria-invalid={!imageOk} className="font-mono" />
                </Field>
                <Field label={t.dbOptions.pullCredential} htmlFor="db-credential" hint={owner ? t.dbOptions.pullCredentialHint : t.dbOptions.pullCredentialOwner}>
                  <NativeSelect id="db-credential" value={pickedCredential} disabled={!owner || !custom || credentials.isError} onChange={(e) => setCredential(e.target.value)} className="sm:w-96">
                    <option value="">{t.dbOptions.pullCredentialNone}</option>
                    {usable.map((c) => <option key={c.id} value={c.id}>{c.name} · {c.server}</option>)}
                  </NativeSelect>
                </Field>
                {owner && (
                  <Button variant="link" size="sm" className="self-start text-sm" asChild>
                    <Link to="/o/$org/settings/registry-credentials" params={{ org }}>
                      {t.dbOptions.manageCredentials}
                    </Link>
                  </Button>
                )}
                <Callout tone="warn">{t.dbOptions.customImageCaveat}</Callout>
              </div>
            </details>

            <fieldset className="flex min-w-0 flex-col gap-3 border-t border-border-light pt-5">
              <legend className="text-base font-medium text-title">{t.backups.sched.title}</legend>
              <p className="-mt-1 font-desc text-xs text-description">{t.db.backupHint}</p>
              <BackupSchedulePicker org={org} value={schedule} onChange={setSchedule} disabled={!canEnable} canEnable={canEnable} canPreview={canPreview} targetRetentionDays={retentionDays} idPrefix="db-backup" />
              {!canEnable && <p className="font-desc text-sm text-description">{t.backups.backupStorage[storageState]}</p>}
            </fieldset>

            <div className="flex flex-col gap-2 rounded-lg bg-fill-weak px-3.5 py-3">
              <div className="flex items-start gap-2">
                <Lock className="mt-0.5 size-4 shrink-0 text-description" />
                <p className="font-desc text-base text-body">{t.db.privateNote}</p>
              </div>
              <div className="flex flex-wrap items-center gap-2 pl-6">
                <Badge tone={ha ? 'neutral' : 'warn'}>{ha ? t.db.rollingTitle : t.db.statefulBadge}</Badge>
                <span className="font-desc text-sm text-description">{ha ? t.db.rollingBody : kind === 'libsql' || kind === 'redis' || single ? t.db.statefulBody : t.db.clusterCreateHint}</span>
              </div>
            </div>
            {create.error != null && (
              <Callout tone="danger">
                {create.error instanceof ApiError && create.error.code === 'unavailable' ? t.db.unavailable : errorText(t, create.error)}
              </Callout>
            )}
          </div>
          <div className="flex justify-end gap-2 border-t border-border-light pt-4">
            <Button asChild variant="ghost">
              <Link to="/o/$org/projects/$project" params={{ org, project }}>
                {t.common.cancel}
              </Link>
            </Button>
            <Button type="submit" variant="primary" loading={create.isPending}>
              {!create.isPending && <Database />}
              {t.db.create}
            </Button>
          </div>
        </Card>
      </form>
    </>
  )
}
