import { Link, Outlet, createFileRoute, useNavigate, useRouterState } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { ArrowLeft, ArrowUpRight, Braces, Layers, Rocket } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk, serviceStatusFor } from '@/lib/queries'
import { useT } from '@/i18n'
import { ScopeTabs, can, scopeTabCls, toastError, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { parseStatusGroup } from '@/components/deployment'
import { useServiceEnv } from '@/components/service-ctx'
import { PreviewBanner, envLabel, pullRequestUrl } from '@/components/preview'
import { DeployStatusBadge } from '@/components/common'
import { SourceIcon, SourceLine } from '@/components/source'
import { Button } from '@/components/ui/button'
import { NativeSelect } from '@/components/ui/input'
import { Callout, toast } from '@/components/ui/feedback'
import { useWorkerText } from '@/components/worker/text'

const SERVICE_TABS = ['overview', 'deployments', 'logs', 'connection', 'data', 'variables', 'domains', 'backups', 'metrics', 'terminal', 'settings'] as const
export type ServiceTab = (typeof SERVICE_TABS)[number]

export interface ServiceSearch {
  /** Environment id; absent = production. */
  env?: string
  /** Deep link to a tab (`?tab=logs`, e.g. from GitHub commit statuses); the index route redirects. */
  tab?: ServiceTab
}

export const Route = createFileRoute('/o/$org/services/$service')({
  validateSearch: (s: Record<string, unknown>): ServiceSearch => ({
    ...(typeof s.env === 'string' && s.env ? { env: s.env } : {}),
    ...(typeof s.tab === 'string' && (SERVICE_TABS as readonly string[]).includes(s.tab) ? { tab: s.tab as ServiceTab } : {}),
  }),
  loader: async ({ context: { queryClient: qc }, params: { org, service } }) => {
    const svc = await qc.ensureQueryData(q.service(org, service))
    await Promise.all([
      qc.ensureQueryData(q.project(org, svc.project_id)),
      qc.ensureQueryData(q.environments(org, svc.project_id)),
    ])
  },
  ...pageDefaults,
  component: ServiceLayout,
})

const ALL_TABS = [
  { to: '/o/$org/services/$service', key: 'overview', exact: true },
  { to: '/o/$org/services/$service/deployments', key: 'deployments' },
  { to: '/o/$org/services/$service/logs', key: 'logs' },
  { to: '/o/$org/projects/$project/functions', key: 'functions', worker: true },
  // Viewers never get a terminal; members see the tab and why it may be off for them.
  { to: '/o/$org/services/$service/terminal', key: 'terminal', member: true },
  { to: '/o/$org/services/$service/connection', key: 'connection', db: true },
  { to: '/o/$org/services/$service/data', key: 'data', db: true, member: true },
  { to: '/o/$org/services/$service/variables', key: 'variables' },
  { to: '/o/$org/services/$service/domains', key: 'domains', app: true },
  { to: '/o/$org/services/$service/backups', key: 'backups', db: true },
  { to: '/o/$org/services/$service/metrics', key: 'metrics' },
  { to: '/o/$org/services/$service/settings', key: 'settings' },
] as const

function ServiceLayout() {
  const t = useT()
  const w = useWorkerText()
  const { org, service } = Route.useParams()
  const search = Route.useSearch()
  const envSearch = search.env ? { env: search.env } : {}
  const navigate = useNavigate()
  const qc = useQueryClient()
  const role = useOrgRole(org)
  const { data: svc } = useSuspenseQuery(q.service(org, service))
  const { data: project } = useSuspenseQuery(q.project(org, svc.project_id))
  const { env, envs } = useServiceEnv()
  const { data: list } = useQuery(q.services(org, svc.project_id))
  const summary = list?.items.find((s) => s.id === svc.id)
  const st = summary ? serviceStatusFor(summary, env.id) : undefined
  const path = useRouterState({ select: (s) => s.location.pathname })
  const onDeploymentList = /\/deployments\/?$/.test(path)
  // A deployment's own page carries its actions (open, cancel, rollback, redeploy this version)
  // and its environment, so the service-level picker and buttons would only repeat them.
  const onDeploymentDetail = /\/deployments\/[^/]+\/?$/.test(path)
  // Database services are never public: connection and backups instead of domains.
  const isDb = svc.source.type === 'database'
  const isWorker = svc.source.type === 'worker'

  const deploy = useMutation({
    mutationFn: () => api.deploy(org, svc.id, { environment_id: env.id }),
    onSuccess: (d) => {
      toast(t.deployments.deployOk)
      void qc.invalidateQueries({ queryKey: qk.deployments(org, svc.id, env.id) })
      void qc.invalidateQueries({ queryKey: qk.services(org, svc.project_id) })
      // POST returns only a summary; the detail query must load its persisted events.
      // On the deployments pages, follow the new deployment; elsewhere the overview shows it.
      if (path.includes('/deployments'))
        navigate({ to: '/o/$org/services/$service/deployments/$deployment', params: { org, service, deployment: d.id }, search: envSearch })
      else navigate({ to: '/o/$org/services/$service', params: { org, service }, search: envSearch })
    },
    onError: (e) => {
      // "unavailable" gets a lasting explanation below the header instead of a toast.
      if (!(e instanceof ApiError && e.code === 'unavailable')) toastError(t, e)
    },
  })
  const deployUnavailable = deploy.error instanceof ApiError && deploy.error.code === 'unavailable'

  return (
    <>
      {/* Below md the header has no project crumb: the way back is here. */}
      <Link
        to="/o/$org/projects/$project"
        params={{ org, project: svc.project_id }}
        search={envSearch}
        aria-label={t.nav.backTo(project.name)}
        className="-mb-3 -ml-1 inline-flex max-w-full items-center gap-1.5 self-start rounded-full px-1 py-0.5 text-sm font-medium text-description transition-colors hover:text-title md:hidden"
      >
        <ArrowLeft className="size-4 shrink-0" />
        <span className="truncate">{project.name}</span>
      </Link>
      <div className="flex flex-col gap-4 md:flex-row md:items-center md:justify-between">
        <div className="flex min-w-0 items-center gap-3.5">
          <SourceIcon service={svc} className="size-11 rounded-full bg-surface shadow-xs [&_svg]:size-5" />
          <div className="flex min-w-0 flex-col gap-1">
            <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1.5">
              <h1 className="min-w-0 truncate text-3xl font-medium tracking-[-0.02em] text-title max-sm:text-2xl">{svc.name}</h1>
              <DeployStatusBadge status={st?.status ?? 'none'} />
            </div>
            <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 font-desc text-sm text-description">
              <SourceLine source={svc.source} className="text-sm text-description [&_svg]:size-3.5" />
              <span className="inline-flex items-center gap-1.5">
                <Layers className="size-3.5 shrink-0" />
                {envLabel(t, env)}
              </span>
            </div>
          </div>
        </div>
        {!onDeploymentDetail && (
          <div className="flex shrink-0 items-center gap-2">
            {envs.length > 1 && (
              <NativeSelect
                inputSize="md"
                aria-label={t.service.environment}
                value={env.id}
                onChange={(e) => {
                  const id = e.target.value
                  // On the deployments list the picker drives its filter (no ?env there means all
                  // environments, so production goes by id) and keeps the status filter.
                  if (onDeploymentList) {
                    const status = parseStatusGroup((search as { status?: unknown }).status)
                    navigate({ to: '/o/$org/services/$service/deployments', params: { org, service }, search: { env: id, ...(status ? { status } : {}) }, replace: true })
                    return
                  }
                  navigate({ to: '.', search: id === envs.find((x) => x.kind === 'production')?.id ? {} : { env: id }, replace: true })
                }}
                className="min-w-0 flex-1 md:w-48 md:flex-none"
              >
                {envs.map((e) => (
                  <option key={e.id} value={e.id}>
                    {envLabel(t, e)}
                    {e.kind === 'preview' && e.status !== 'active' ? ` · ${t.envStatus[e.status]}` : ''}
                  </option>
                ))}
              </NativeSelect>
            )}
            {st?.url && (
              <Button asChild variant="outline" className="bg-surface max-sm:w-9 max-sm:!px-0" aria-label={t.service.open}>
                <a href={st.url} target="_blank" rel="noreferrer">
                  <ArrowUpRight />
                  <span className="hidden sm:inline">{t.service.open}</span>
                </a>
              </Button>
            )}
            {isWorker ? (
              <Button asChild variant="primary">
                <Link to="/o/$org/projects/$project/functions" params={{ org, project: svc.project_id }}>
                  <Braces />
                  {w.openWorkspace}
                </Link>
              </Button>
            ) : can(role, 'member') && (
              <Button variant="primary" loading={deploy.isPending} onClick={() => deploy.mutate()} disabled={env.status === 'pending_approval'}>
                {!deploy.isPending && <Rocket />}
                {st?.status ? t.service.redeploy : t.service.deploy}
              </Button>
            )}
          </div>
        )}
      </div>
      {env.kind === 'preview' && (
        <PreviewBanner
          org={org}
          project={svc.project_id}
          env={env}
          canWrite={can(role, 'member')}
          prUrl={pullRequestUrl(list?.items ?? [svc], env.pr_number)}
          idleHours={project.preview_idle_hours}
        />
      )}
      {deployUnavailable && (
        <div role="alert">
          <Callout
            tone="warn"
            title={t.service.deployUnavailableTitle}
            action={
              <Button size="sm" variant="ghost" onClick={() => deploy.reset()}>
                {t.common.close}
              </Button>
            }
          >
            {t.service.deployUnavailableBody}
          </Callout>
        </div>
      )}

      <ScopeTabs label={svc.name}>
        {ALL_TABS.filter((tab) => (isDb ? !('app' in tab) : !('db' in tab)) && (!('worker' in tab) || isWorker) && (!('member' in tab) || can(role, 'member'))).map((tab) => {
          if (tab.key === 'functions') return (
            <Link key={tab.key} to={tab.to} params={{ org, project: svc.project_id }} className={scopeTabCls(false)}>
              <span>{w.title}</span>
            </Link>
          )
          const href = tab.to.replace('$org', org).replace('$service', service)
          const active = 'exact' in tab ? path === href || path === href + '/' : path.startsWith(href)
          return (
            <Link
              key={tab.key}
              to={tab.to}
              params={{ org, service }}
              search={envSearch}
              aria-current={active ? 'page' : undefined}
              className={scopeTabCls(active)}
            >
              <span>{t.service.tabs[tab.key]}</span>
            </Link>
          )
        })}
      </ScopeTabs>
      <div className="min-w-0">
        <Outlet />
      </div>
    </>
  )
}
