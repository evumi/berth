import * as React from 'react'
import { Link, createFileRoute, redirect, useNavigate, useRouterState } from '@tanstack/react-router'
import { useSuspenseQuery } from '@tanstack/react-query'
import { ChevronDown, Database, ExternalLink, FileCode2, GitPullRequest, Layers, LayoutTemplate, Link2, Plus, Settings2 } from 'lucide-react'
import { q, serviceStatusFor } from '@/lib/queries'
import type { Environment, ServiceWithStatus } from '@/lib/types'
import { envProtected } from '@/lib/protection'
import { cn } from '@/lib/utils'
import { useLang, useT, relTime } from '@/i18n'
import { can, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { DeployStatusBadge, PageHeader } from '@/components/common'
import { PreviewBanner, PreviewList, envLabel, pullRequestUrl, visibleEnvs } from '@/components/preview'
import { SourceIcon, SourceLine } from '@/components/source'
import { ShareLinksDialog } from '@/components/share-links'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Menu, MenuContent, MenuItem, MenuSeparator, MenuTrigger } from '@/components/ui/menu'
import { EmptyState } from '@/components/ui/feedback'
import { EnvTabs } from '@/components/env-tabs'

export const Route = createFileRoute('/o/$org/projects/$project/')({
  // ?settings=1 was the settings dialog; old links land on the settings page now.
  // ?share=1 (the preview toolbar's "copy share link") opens the share links of ?env.
  validateSearch: (s: Record<string, unknown>): { env?: string; settings?: '1'; share?: '1' } => ({
    ...(typeof s.env === 'string' ? { env: s.env } : {}),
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
  const { org, project: projectId } = Route.useParams()
  const search = Route.useSearch()
  const navigate = useNavigate({ from: Route.fullPath })
  const role = useOrgRole(org)
  const { data: project } = useSuspenseQuery(q.project(org, projectId))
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
  const select = (id: string) => navigate({ search: id === prod?.id ? {} : { env: id }, replace: true })
  const canWrite = can(role, 'member')
  const prodUrl = prod ? services.items.map((s) => serviceStatusFor(s, prod.id)?.url).find(Boolean) : undefined
  const envIsProtected = env ? envProtected(project, env) : false
  const envName = env ? envLabel(t, env) : ''

  return (
    <>
      <PageHeader
        title={project.name}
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

      <EnvTabs envs={shown} current={env?.id} onSelect={select} />

      {env && env.kind === 'preview' && (
        <PreviewBanner
          org={org}
          project={projectId}
          env={env}
          canWrite={canWrite}
          prUrl={pullRequestUrl(services.items, env.pr_number)}
          idleHours={project.preview_idle_hours}
          onShare={env.status !== 'pending_approval' ? () => setShareOpen(true) : undefined}
        />
      )}

      <section className="flex flex-col gap-3">
        <h2 className="flex items-baseline gap-2 text-lg font-medium text-title">
          {t.project.services}
          <span className="text-sm font-medium tabular-nums text-description">{services.items.length}</span>
        </h2>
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
        ) : (
          // Same column rule as the projects list: by content width, at most four.
          <div className="@container">
            <div className="grid grid-cols-1 gap-5 @md:grid-cols-2 @3xl:grid-cols-3 @5xl:grid-cols-4">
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
          <PreviewList envs={shown} enabled={project.previews_enabled} onSelect={select} />
        ))}

      {env && (
        <ShareLinksDialog
          org={org}
          envId={env.id}
          envLabel={envName}
          isProtected={envIsProtected}
          canWrite={canWrite}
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
  const status = st?.status ?? 'none'
  const internal = !service.public || !service.port
  return (
    <div className="group relative flex min-w-0 flex-col rounded-xl bg-surface-medium shadow-tile transition-shadow duration-150 hover:shadow-tile-hover">
      <div className="flex items-start gap-3 px-4 pt-4">
        <SourceIcon service={service} />
        <div className="min-w-0 flex-1">
          <div className="flex min-w-0 items-start justify-between gap-2">
            <Link
              to="/o/$org/services/$service"
              params={{ org, service: service.id }}
              search={env && env.kind !== 'production' ? { env: env.id } : {}}
              className="block min-w-0 truncate rounded-xs text-md font-medium text-title after:absolute after:inset-0 after:rounded-lg focus-visible:shadow-none focus-visible:after:shadow-[0_0_0_2px_var(--bg),0_0_0_4px_var(--focus)]"
            >
              {service.name}
            </Link>
            <DeployStatusBadge status={status} className="relative z-10 -mt-0.5" />
          </div>
          <SourceLine source={service.source} className="mt-0.5 flex" />
        </div>
      </div>
      <div className={cn('flex min-w-0 items-center px-4', st?.url || internal ? 'min-h-12 py-3' : 'h-4')}>
        {st?.url ? (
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
        <span>{t.project.replicas(service.replicas)}</span>
        {st?.url && internal && <Badge tone="outline">{t.project.internal}</Badge>}
        {st?.updated_at && <span className="ml-auto tabular-nums">{relTime(lang, st.updated_at)}</span>}
      </div>
    </div>
  )
}
