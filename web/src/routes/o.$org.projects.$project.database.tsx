import * as React from 'react'
import { Link, createFileRoute, useNavigate } from '@tanstack/react-router'
import { useMutation, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { Check, Database, Lock } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { DatabaseKind } from '@/lib/types'
import { cn, serviceSlug } from '@/lib/utils'
import { errorText, useLang, useT } from '@/i18n'
import { pageDefaults } from '@/components/route-defaults'
import { DB_KINDS } from '@/components/backups'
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

// Pinned server side (internal/panel/databases): one supported major version per kind.
const DB_META: Record<DatabaseKind, { version: string; port: number; url: string; token?: string; memory: number; color: string }> = {
  postgres: { version: '17', port: 5432, url: 'POSTGRES_URL', memory: 512, color: '#336791' },
  mysql: { version: '8.4', port: 3306, url: 'MYSQL_URL', memory: 1024, color: '#00758f' },
  redis: { version: '7', port: 6379, url: 'REDIS_URL', memory: 256, color: '#d82c20' },
  mongodb: { version: '8', port: 27017, url: 'MONGODB_URL', memory: 1024, color: '#13aa52' },
  // libSQL authenticates with a token, which linked services get as a second variable.
  libsql: { version: '0.24', port: 8080, url: 'LIBSQL_URL', token: 'LIBSQL_AUTH_TOKEN', memory: 256, color: '#14b8a6' },
}

function NewDatabase() {
  const t = useT()
  const lang = useLang()
  const { org, project } = Route.useParams()
  const navigate = useNavigate()
  const qc = useQueryClient()
  const { data: services } = useSuspenseQuery(q.services(org, project))
  const apps = services.items.filter((s) => s.source.type !== 'database')
  const [kind, setKind] = React.useState<DatabaseKind>('postgres')
  const [name, setName] = React.useState('postgres')
  const [touched, setTouched] = React.useState(false)
  const [links, setLinks] = React.useState<string[]>([])
  const [hour, setHour] = React.useState(3)
  const [redisHA, setRedisHA] = React.useState(true)
  const meta = DB_META[kind]
  const taken = services.items.some((s) => s.slug === serviceSlug(name))
  const nameOk = RE.serviceName.test(name) && !taken

  const create = useMutation({
    mutationFn: () => api.createDatabase(org, project, { name, kind, version: meta.version, link_to: links, backup_hour: hour, replicas: kind === 'redis' ? (redisHA ? 2 : 1) : undefined }),
    onSuccess: (db) => {
      void qc.invalidateQueries({ queryKey: qk.services(org, project) })
      toast(t.db.created(db.name))
      navigate({ to: '/o/$org/services/$service/connection', params: { org, service: db.id } })
    },
  })

  const local = (h: number) =>
    new Date(Date.UTC(2000, 0, 1, h)).toLocaleTimeString(lang === 'zh' ? 'zh-CN' : 'en-GB', { hour: '2-digit', minute: '2-digit', hour12: false })

  return (
    <>
      <PageHeader title={t.db.newTitle} description={t.db.newSubtitle} />

      <form
        className="w-full max-w-3xl"
        onSubmit={(e) => {
          e.preventDefault()
          setTouched(true)
          if (nameOk) create.mutate()
        }}
        noValidate
      >
        <Card className="overflow-hidden">
          <div className="flex flex-col gap-6 p-4 sm:p-5">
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
                        {t.db.version} {DB_META[k].version}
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
                <NativeSelect id="db-version" value={meta.version} disabled>
                  <option value={meta.version}>{meta.version}</option>
                </NativeSelect>
              </Field>
            </div>

            {kind === 'redis' && <Field label={t.db.redisMode} htmlFor="db-redis-mode" hint={redisHA ? t.db.redisHAHint : t.db.statefulBody}>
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
                          type="checkbox"
                          checked={on}
                          onChange={(e) => setLinks((l) => (e.target.checked ? [...l, s.id] : l.filter((x) => x !== s.id)))}
                          className="size-4 shrink-0 accent-primary"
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

            <Field label={t.backups.schedule} htmlFor="db-hour" hint={t.db.backupHint}>
              <NativeSelect id="db-hour" value={String(hour)} onChange={(e) => setHour(Number(e.target.value))} className="sm:w-72">
                <option value="-1">{t.backups.scheduleNone}</option>
                {Array.from({ length: 24 }, (_, h) => (
                  <option key={h} value={h}>
                    {t.backups.daily(t.backups.hourLabel(`${String(h).padStart(2, '0')}:00`, local(h)))}
                  </option>
                ))}
              </NativeSelect>
            </Field>

            <div className="flex flex-col gap-2 rounded-md border border-border-light bg-fill-weak px-3 py-2.5">
              <div className="flex items-start gap-2">
                <Lock className="mt-0.5 size-4 shrink-0 text-description" />
                <p className="font-desc text-base text-body">{t.db.privateNote}</p>
              </div>
              <div className="flex flex-wrap items-center gap-2 pl-6">
                <Badge tone={kind === 'redis' && redisHA ? 'neutral' : 'warn'}>{kind === 'redis' && redisHA ? t.db.rollingTitle : t.db.statefulBadge}</Badge>
                <span className="font-desc text-sm text-description">{kind === 'redis' && redisHA ? t.db.rollingBody : kind === 'libsql' || kind === 'redis' ? t.db.statefulBody : t.db.clusterCreateHint}</span>
              </div>
            </div>
            {create.error != null && (
              <Callout tone="danger">
                {create.error instanceof ApiError && create.error.code === 'unavailable' ? t.db.unavailable : errorText(t, create.error)}
              </Callout>
            )}
          </div>
          <div className="flex justify-end gap-2 border-t border-border-light px-4 py-3 sm:px-5">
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
