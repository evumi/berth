import { NewStaticSiteDialog } from '@/components/static-site/new-static-dialog'
import { StaticSummary } from '@/components/static-site/workbench'
import * as React from 'react'
import { Link, createFileRoute, redirect, useNavigate, useRouterState } from '@tanstack/react-router'
import { useSuspenseQuery } from '@tanstack/react-query'
import { Globe, ChevronDown, Clock, Database, ExternalLink, FileCode2, GitPullRequest, Layers, LayoutGrid, LayoutTemplate, Link2, Network, Plus, Settings2, ShieldCheck } from 'lucide-react'
import { q, serviceStatusFor } from '@/lib/queries'
import type { Environment, ServiceWithStatus } from '@/lib/types'
import { envStatusKey } from '@/lib/release'
import { envProtected } from '@/lib/protection'
import { useLang, useT, relTime } from '@/i18n'
import { formatDemoRemaining, useDemoNow, useDemoText } from '@/i18n/demo'
import { useProjectCanvasText } from '@/i18n/project-canvas'
import { canEditArchitecture, canWriteEnv, useEffectiveProjectRole, useMe } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { DeployStatusBadge, PageHeader, Segmented } from '@/components/common'
import { servingAfterFailedDeploy } from '@/lib/release-state'
import { PreviewBanner, PreviewList, envLabel, pullRequestUrl, visibleEnvs } from '@/components/preview'
import { ProjectCanvas } from '@/components/project-canvas'
import { SourceIcon, SourceLine } from '@/components/source'
import { ShareLinksDialog } from '@/components/share-links'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Menu, MenuContent, MenuItem, MenuSeparator, MenuTrigger } from '@/components/ui/menu'
import { EmptyState } from '@/components/ui/feedback'
import { EnvTabs } from '@/components/env-tabs'

type ProjectViewMode = 'canvas' | 'grid'

export const Route = createFileRoute('/o/$org/projects/$project/')({
  // ?settings=1 was the settings dialog; old links land on the settings page now.
  // ?share=1 (the preview toolbar's "copy share link") opens the share links of ?env.
  // ?view=grid switches back to the card grid; canvas is the default project overview.
  validateSearch: (s: Record<string, unknown>): { env?: string; view?: ProjectViewMode; settings?: '1'; share?: '1' } => ({
    ...(typeof s.env === 'string' ? { env: s.env } : {}),
    ...(s.view === 'grid' || s.view === 'canvas' ? { view: s.view } : {}),
    ...(s.settings === '1' || s.settings === 1 ? { settings: '1' as const } : {}),
    ...(s.share === '1' || s.share === 1 ? { share: '1' as const } : {}),
  }),
  beforeLoad: ({ search, params }) => {
    if (search.settings === '1') throw redirect({ to: '/o/$org/projects/$project/settings', params, replace: true })
  },
  loader:({ context: { queryClient: qc }, params: { org, project } }) =>
    Promise.all([
      qc.ensureQueryData(q.project(org, project)),
      qc.ensureQueryData(q.environments(org, project)),
      qc.ensureQueryData(q.services(org, project)),
    ]),
  ...pageDefaults,
  component: ProjectPage,
})

function ProjectPage() {
  const t = useT()
  const lang = useLang()
  const d = useDemoText()
  const [staticOpen, setStaticOpen] = React.useState(false)
  const ct = useProjectCanvasText()
  const { org, project: projectId } = Route.useParams()
  const search = Route.useSearch()
  const navigate = useNavigate({ from: Route.fullPath })
  const me = useMe()
  const effRole = useEffectiveProjectRole(org, projectId)
  const { data: project } = useSuspenseQuery(q.project(org, projectId))
  const inDemoOrg = !!me.demo_mode && me.demo_org_id === org
  const demoNow = useDemoNow(inDemoOrg && !project.demo_protected)
  const demoLeft = inDemoOrg && !project.demo_protected ? formatDemoRemaining(lang, project.created_at, me.demo_ttl_seconds ?? 14400, demoNow) : null
  const { data: envs } = useSuspenseQuery(q.environments(org, projectId))
  const { data: services } = useSuspenseQuery(q.services(org, projectId))
  const previewsTab = useRouterState({ select: (s) => s.location.hash.replace(/^#/, '') === 'previews' })
  const [shareOpen, setShareOpen] = React.useState(false)
  React.useEffect(() => {
    if (!search.share) return
    setShareOpen(true)
    navigate({ search: (s) => ({ ...s, share: undefined }), hash: true, replace: true })
  }, [search.share, navigate])

  const shown = visibleEnvs(envs.items)
  const prod = shown.find((e) => e.kind === 'production')
  const env = shown.find((e) => e.id === search.env) ?? prod
  const viewMode: ProjectViewMode = search.view === 'grid' ? 'grid' : 'canvas'
  const select = (id: string) =>
    navigate({
      search: (prev) => ({
        ...(prev.view ? { view: prev.view } : {}),
        ...(id === prod?.id ? {} : { env: id }),
      }),
      replace: true,
    })
  const setViewMode = (mode: ProjectViewMode) =>
    navigate({
      search: (prev) => ({
        ...(prev.env ? { env: prev.env } : {}),
        ...(mode === 'canvas' ? {} : { view: mode }),
      }),
      replace: true,
    })
  const canWrite = canEditArchitecture(effRole)
  const prodUrl = prod ? services.items.map((s) => serviceStatusFor(s, prod.id)?.url).find(Boolean) : undefined
  const envIsProtected = env ? envProtected(project, env) : false
  const envName = env ? envLabel(t, env) : ''

  return (
    <>
      <PageHeader
        title={
          <span className="flex min-w-0 items-center gap-2">
            <span className="truncate">{project.name}</span>
            {inDemoOrg && project.demo_protected && (
              <Badge className="inline-flex shrink-0 items-center gap-1">
                <ShieldCheck aria-hidden className="size-3" />
                {d.showcaseBadge}
              </Badge>
            )}
            {inDemoOrg && !project.demo_protected && (
              <Badge className="inline-flex shrink-0 items-center gap-1 tabular-nums">
                <Clock aria-hidden className="size-3" />
                {demoLeft ? d.clearsIn(demoLeft) : d.clearingSoon}
              </Badge>
            )}
          </span>
        }
        description={prodUrl ? (
          <a href={prodUrl} target="_blank" rel="noreferrer" className="inline-flex max-w-full items-center gap-1.5 rounded-xs font-mono text-sm text-subtitle hover:text-title hover:underline hover:underline-offset-4">
            <ExternalLink className="size-3.5 shrink-0" />
            <span className="truncate">{prodUrl.replace(/^https?:\/\//, '')}</span>
          </a>
        ) : (
          t.projects.services(services.items.length)
        )}
        actions={
          <>
            {env?.kind === 'production' && envIsProtected && (
              <Button variant="outline" onClick={() => setShareOpen(true)}>
                <Link2 />
                {t.protection.share}
              </Button>
            )}
            <Button variant="outline" size="icon" className="max-sm:!flex-none" asChild>
              <Link to="/o/$org/projects/$project/settings" params={{ org, project: projectId }} aria-label={t.project.settings} title={t.project.settings}>
                <Settings2 />
              </Link>
            </Button>
            {canWrite && (
              <Menu>
                <MenuTrigger asChild>
                  <Button variant="primary" className="pr-3">
                    {t.nav.addNew}
                    <ChevronDown />
                  </Button>
                </MenuTrigger>
                <MenuContent align="end" className="w-60">
                  <MenuItem asChild>
                    <Link to="/o/$org/projects/$project/new" params={{ org, project: projectId }}>
                      <Plus />
                      {t.project.newService}
                    </Link>
                  </MenuItem>
                  <MenuItem onSelect={() => setStaticOpen(true)}><Globe />{t.staticSite.wizardCardTitle}</MenuItem>
                  <MenuItem asChild>
                    <Link to="/o/$org/projects/$project/database" params={{ org, project: projectId }}>
                      <Database />
                      {t.project.addDatabase}
                    </Link>
                  </MenuItem>
                  <MenuSeparator />
                  <MenuItem asChild>
                    <Link to="/o/$org/projects/$project/templates" params={{ org, project: projectId }}>
                      <LayoutTemplate />
                      {t.wizard.fromTemplate}
                    </Link>
                  </MenuItem>
                  <MenuItem asChild>
                    <Link to="/o/$org/projects/$project/compose" params={{ org, project: projectId }}>
                      <FileCode2 />
                      {t.wizard.fromCompose}
                    </Link>
                  </MenuItem>
                </MenuContent>
              </Menu>
            )}
          </>
        }
      />

      <NewStaticSiteDialog org={org} project={projectId} open={staticOpen} onOpenChange={setStaticOpen} />
      <EnvTabs envs={shown} current={env?.id} onSelect={select} />

      {env && env.kind === 'preview' && (
        <PreviewBanner
          org={org}
          project={projectId}
          env={env}
          canWrite={canWriteEnv(effRole, 'preview')}
          prUrl={pullRequestUrl(services.items, env.pr_number)}
          idleHours={project.preview_idle_hours}
          onShare={env.status !== 'pending_approval' ? () => setShareOpen(true) : undefined}
          services={services.items}
        />
      )}

      <section className="flex flex-col gap-3">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h2 className="flex items-baseline gap-2 text-lg font-medium text-title">
            {t.project.services}
            <span className="text-sm font-medium tabular-nums text-description">{services.items.length}</span>
          </h2>
          {services.items.length > 0 && (
            <Segmented
              aria-label={ct.views.label}
              size="sm"
              value={viewMode}
              onChange={(v) => setViewMode(v as ProjectViewMode)}
              options={[
                {
                  value: 'canvas',
                  label: (
                    <span className="inline-flex items-center gap-1.5">
                      <Network className="size-3.5" />
                      {ct.views.canvas}
                    </span>
                  ),
                },
                {
                  value: 'grid',
                  label: (
                    <span className="inline-flex items-center gap-1.5">
                      <LayoutGrid className="size-3.5" />
                      {ct.views.grid}
                    </span>
                  ),
                },
              ]}
            />
          )}
        </div>
        {services.items.length === 0 ? (
          <EmptyState
            className="rounded-lg border border-dashed border-border bg-surface-medium"
            icon={Layers}
            title={t.project.emptyTitle}
            body={t.project.emptyBody}
            action={
              canWrite && (
                <Button variant="primary" asChild>
                  <Link to="/o/$org/projects/$project/new" params={{ org, project: projectId }}>
                    <Plus />
                    {t.project.newService}
                  </Link>
                </Button>
              )
            }
          />
        ) : viewMode === 'canvas' ? (
          <ProjectCanvas
            org={org}
            project={projectId}
            env={env}
            services={services.items}
            canWrite={canWrite}
          />
        ) : (
          // Same column rule as the projects list: by content width, at most four.
          <div className="@container">
            <div className="grid grid-cols-1 items-stretch gap-3 @md:grid-cols-2 @3xl:grid-cols-3 @5xl:grid-cols-4">
              {services.items.map((s) => (
                <ServiceCard key={s.id} org={org} service={s} env={env} />
              ))}
            </div>
          </div>
        )}
      </section>

      {env?.kind === 'production' &&
        (!project.previews_enabled && previewsTab && !shown.some((e) => e.kind === 'preview') ? (
          <PreviewsOff org={org} project={projectId} />
        ) : (
          <PreviewList envs={shown} services={services.items} enabled={project.previews_enabled} onSelect={select} />
        ))}

      {env && (
        <ShareLinksDialog
          org={org}
          envId={env.id}
          envLabel={envName}
          isProtected={envIsProtected}
          canWrite={canWriteEnv(effRole, env.kind)}
          open={shareOpen}
          onOpenChange={setShareOpen}
        />
      )}
    </>
  )
}

/** What the Previews tab shows on a project that has them switched off. */
function PreviewsOff({ org, project }: { org: string; project: string }) {
  const t = useT()
  return (
    <section id="previews" aria-labelledby="previews-off" className="flex scroll-mt-16 flex-col gap-3">
      <h2 className="text-lg font-medium text-title">{t.project.previews}</h2>
      <EmptyState
        className="rounded-lg border border-dashed border-border bg-surface-medium"
        icon={GitPullRequest}
        title={<span id="previews-off">{t.project.previewsOffTitle}</span>}
        body={t.project.previewsOffBody}
        action={
          <Button variant="outline" asChild>
            <Link to="/o/$org/projects/$project/settings/previews" params={{ org, project }}>
              <Settings2 />
              {t.project.previewsOffAction}
            </Link>
          </Button>
        }
      />
    </section>
  )
}

function ServiceCard({ org, service, env }: { org: string; service: ServiceWithStatus; env?: Environment }) {
  const t = useT()
  const lang = useLang()
  const st = env ? serviceStatusFor(service, env.id) : undefined
  const status = envStatusKey(st)
  const isStatic = service.kind === 'static'
  const internal = !isStatic && (!service.public || !service.port)
  return (
    <article className="resource-card" data-testid="service-card">
      <div className="flex items-start gap-3 px-4 pt-4">
        <SourceIcon service={service} />
        <div className="min-w-0 flex-1">
          <div className="flex min-w-0 items-start justify-between gap-2">
            <Link
              to="/o/$org/services/$service"
              params={{ org, service: service.id }}
              search={env && env.kind !== 'production' ? { env: env.id } : {}}
              className="resource-card-link block min-w-0 truncate text-lg font-medium text-title"
              title={service.name}
            >
              {service.name}
            </Link>
            <DeployStatusBadge paused={service.paused} sleeping={(!env || env.kind === 'production') && !!service.sleeping} runtimeStatus={st?.runtime_status} servingAfterFailure={servingAfterFailedDeploy(st, isStatic)} status={status} className="relative z-10 -mt-0.5" />
          </div>
          <SourceLine kind={service.kind} source={service.source} className="mt-0.5 flex" />
        </div>
      </div>
      <div className="flex min-h-12 min-w-0 items-center px-4 py-3">
        {(isStatic || st?.live_deployment_id) && st?.url ? (
          <a
            href={st.url}
            target="_blank"
            rel="noreferrer"
            className="relative z-10 inline-flex min-w-0 max-w-full items-center gap-1.5 rounded-full bg-fill-weak px-2.5 py-1 font-mono text-xs font-medium text-title transition-colors hover:bg-fill"
          >
            <ExternalLink className="size-3 shrink-0 text-description" />
            <span className="truncate">{st.url.replace(/^https?:\/\//, '')}</span>
          </a>
        ) : internal ? (
          <Badge tone="outline">{t.project.internal}</Badge>
        ) : null}
      </div>
      <div className="mt-auto flex items-center gap-3 border-t border-border-light px-4 py-2.5 font-desc text-sm text-description">
        {isStatic ? <StaticSummary status={st} /> : <span>{t.project.replicas(service.replicas)}</span>}
        {st?.url && internal && <Badge tone="outline">{t.project.internal}</Badge>}
        {/* The badge above says "degraded"; the failed release is a second fact. */}
        {st?.runtime_status === 'degraded' && st.last_failure && <span className="text-warning-fg">{t.releaseFailure.short}</span>}
        {st?.updated_at && <span className="ml-auto tabular-nums" title={st.updated_at}>{relTime(lang, st.updated_at)}</span>}
      </div>
    </article>
  )
}
