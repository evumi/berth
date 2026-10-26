import * as React from 'react'
import { Link, createFileRoute, useNavigate, useRouter, useRouterState } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { ChevronDown, Database, ExternalLink, FileCode2, GitPullRequest, Layers, LayoutTemplate, Link2, PanelBottom, Plus, Search, Settings2, ShieldCheck } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk, serviceStatusFor } from '@/lib/queries'
import type { Environment, Project, ProjectProtection, ProjectToolbar, ServiceWithStatus } from '@/lib/types'
import { envProtected, protectionOf, toolbarOf } from '@/lib/protection'
import { cn } from '@/lib/utils'
import { useLang, useT, relTime } from '@/i18n'
import { can, toastError, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { DeployStatusBadge, PageHeader } from '@/components/common'
import { PreviewBanner, PreviewList, envLabel, pullRequestUrl, visibleEnvs } from '@/components/preview'
import { SourceIcon, SourceLine } from '@/components/source'
import { ShareLinksDialog } from '@/components/share-links'
import { ProjectDeleteImpact } from '@/components/delete-impact'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Field, Input } from '@/components/ui/input'
import { Menu, MenuContent, MenuItem, MenuSeparator, MenuTrigger, Switch } from '@/components/ui/menu'
import { Callout, EmptyState, Skeleton, toast } from '@/components/ui/feedback'
import { EnvTabs } from '@/components/env-tabs'
import { ConfigTokenSettings } from '@/components/config-tokens'

export const Route = createFileRoute('/o/$org/projects/$project/')({
  // ?settings=1 (the header's Settings tab) is the project settings dialog: open while it is set.
  // ?share=1 (the preview toolbar's "copy share link") opens the share links of ?env.
  validateSearch: (s: Record<string, unknown>): { env?: string; settings?: '1'; share?: '1' } => ({
    ...(typeof s.env === 'string' ? { env: s.env } : {}),
    ...(s.settings === '1' || s.settings === 1 ? { settings: '1' as const } : {}),
    ...(s.share === '1' || s.share === 1 ? { share: '1' as const } : {}),
  }),
  loader: ({ context: { queryClient: qc }, params: { org, project } }) =>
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
  const router = useRouter()
  const role = useOrgRole(org)
  const { data: project } = useSuspenseQuery(q.project(org, projectId))
  const { data: envs } = useSuspenseQuery(q.environments(org, projectId))
  const { data: services } = useSuspenseQuery(q.services(org, projectId))
  // The dialog lives in the URL so the Settings tab shows as current while it is open.
  const settingsOpen = search.settings === '1'
  // Opened by a navigation on this page (pushed ?settings=1): closing goes back, so Back closes the
  // dialog and the next Back leaves the page. A deep link closes by replacing instead.
  const pushedSettings = React.useRef(false)
  const wasOpen = React.useRef(settingsOpen)
  React.useEffect(() => {
    if (settingsOpen && !wasOpen.current) pushedSettings.current = true
    if (!settingsOpen) pushedSettings.current = false
    wasOpen.current = settingsOpen
  }, [settingsOpen])
  const setSettingsOpen = (v: boolean) => {
    if (!v && pushedSettings.current) {
      pushedSettings.current = false
      router.history.back()
      return
    }
    navigate({ search: (s) => ({ ...s, settings: v ? ('1' as const) : undefined }), hash: true, replace: !v })
  }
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
            <Button variant="outline" size="icon" className="max-sm:!flex-none" aria-label={t.project.settings} title={t.project.settings} onClick={() => setSettingsOpen(true)}>
              <Settings2 />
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
          <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 xl:grid-cols-3">
            {services.items.map((s) => (
              <ServiceCard key={s.id} org={org} service={s} env={env} />
            ))}
          </div>
        )}
      </section>

      {env?.kind === 'production' &&
        (!project.previews_enabled && previewsTab && !shown.some((e) => e.kind === 'preview') ? (
          <PreviewsOff org={org} project={projectId} />
        ) : (
          <PreviewList envs={shown} enabled={project.previews_enabled} onSelect={select} />
        ))}

      <ProjectSettingsDialog
        org={org}
        project={project}
        prodEnvId={prod?.id}
        open={settingsOpen}
        onOpenChange={setSettingsOpen}
        role={role}
      />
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
            <Link to="/o/$org/projects/$project" params={{ org, project }} search={{ settings: '1' }}>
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
    <div className="group relative flex min-w-0 flex-col rounded-lg border border-border-light bg-surface-medium shadow-xs transition-[border-color,background-color] duration-100 hover:border-border hover:bg-fill-weak">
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

function ProjectSettingsDialog({
  org,
  project,
  prodEnvId,
  open,
  onOpenChange,
  role,
}: {
  org: string
  project: Project
  prodEnvId?: string
  open: boolean
  onOpenChange: (v: boolean) => void
  role: ReturnType<typeof useOrgRole>
}) {
  const t = useT()
  const qc = useQueryClient()
  const navigate = useNavigate()
  const [name, setName] = React.useState(project.name)
  const [idle, setIdle] = React.useState(String(project.preview_idle_hours || 24))
  const [confirm, setConfirm] = React.useState('')
  const [copyKeys, setCopyKeys] = React.useState<string[]>(project.preview_copy_keys ?? [])
  React.useEffect(() => {
    if (open) {
      setName(project.name)
      setIdle(String(project.preview_idle_hours || 24))
      setConfirm('')
      setCopyKeys(project.preview_copy_keys ?? [])
    }
    // Reset only when the dialog opens, not on every refetch of the project.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open])
  const keysChanged = [...copyKeys].sort().join(',') !== [...(project.preview_copy_keys ?? [])].sort().join(',')
  const key = qk.project(org, project.id)

  // Optimistic: the switch flips immediately, rolls back on error.
  const togglePreviews = useMutation({
    mutationFn: (v: boolean) => api.updateProject(org, project.id, { previews_enabled: v }),
    onMutate: async (v) => {
      await qc.cancelQueries({ queryKey: key })
      const prev = qc.getQueryData<Project>(key)
      qc.setQueryData<Project>(key, (p) => (p ? { ...p, previews_enabled: v } : p))
      return { prev }
    },
    onError: (e, _v, ctx) => {
      if (ctx?.prev) qc.setQueryData(key, ctx.prev)
      toastError(t, e)
    },
    onSettled: () => {
      void qc.invalidateQueries({ queryKey: key })
      void qc.invalidateQueries({ queryKey: qk.projects(org) })
    },
  })
  const save = useMutation({
    mutationFn: () =>
      api.updateProject(org, project.id, {
        name: name.trim(),
        ...(project.previews_enabled && { preview_idle_hours: Math.max(1, Math.floor(Number(idle) || 24)) }),
        ...(keysChanged && { preview_copy_keys: copyKeys }),
      }),
    onSuccess: (p) => {
      qc.setQueryData(key, p)
      void qc.invalidateQueries({ queryKey: qk.projects(org) })
      toast(t.orgSettings.saveOk)
      onOpenChange(false)
    },
    onError: (e) => toastError(t, e),
  })
  const del = useMutation({
    mutationFn: () => api.deleteProject(org, project.id),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.projects(org) })
      onOpenChange(false)
      navigate({ to: '/o/$org', params: { org } })
    },
    onError: (e) => toastError(t, e),
  })
  const canWrite = can(role, 'member')
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        title={t.project.settings}
        footer={
          canWrite && (
            <>
              <Button onClick={() => onOpenChange(false)}>{t.common.cancel}</Button>
              <Button variant="primary" loading={save.isPending} onClick={() => save.mutate()} disabled={!name.trim()}>
                {t.common.save}
              </Button>
            </>
          )
        }
      >
        <div className="flex flex-col gap-5">
          {!canWrite && <Callout>{t.common.readonlyHint}</Callout>}
          <Field label={t.projects.name} htmlFor="p-name">
            <Input id="p-name" value={name} disabled={!canWrite} onChange={(e) => setName(e.target.value)} />
          </Field>
          <div className="flex items-start justify-between gap-4">
            <div>
              <div className="text-base font-medium text-title">{t.project.previewsEnabled}</div>
              <p className="mt-0.5 font-desc text-xs text-description">{t.project.previewsEnabledHint}</p>
              {project.previews_enabled && <p className="mt-0.5 font-desc text-xs text-warning-fg">{t.project.previewsOffWarn}</p>}
            </div>
            <Switch
              checked={project.previews_enabled}
              disabled={!canWrite}
              onCheckedChange={(v) => togglePreviews.mutate(v)}
              aria-label={t.project.previewsEnabled}
            />
          </div>
          {project.previews_enabled && (
            <>
              <Field label={t.project.idleHours} htmlFor="p-idle" hint={t.project.idleHoursHint}>
                <Input id="p-idle" type="number" min={1} className="w-28" value={idle} disabled={!canWrite} onChange={(e) => setIdle(e.target.value)} />
              </Field>
              <PreviewCopyKeys org={org} prodEnvId={prodEnvId} value={copyKeys} onChange={setCopyKeys} disabled={!canWrite} />
            </>
          )}
          <ProtectionSettings org={org} project={project} canWrite={canWrite} />
          <ConfigTokenSettings org={org} project={project.id} canWrite={canWrite} />
          {can(role, 'owner') && (
            <div className="rounded-lg border border-danger-border bg-danger-bg p-4">
              <div className="text-base font-medium text-danger-fg">{t.project.deleteProject}</div>
              <p className="mt-0.5 font-desc text-xs text-subtitle">{t.project.deleteProjectHint}</p>
              <div className="mt-3">
                <ProjectDeleteImpact org={org} project={project.id} />
              </div>
              <p className="mt-2 font-desc text-xs text-description">{t.deleteImpact.offline}</p>
              <div className="mt-3 flex flex-col gap-2 sm:flex-row">
                <Input
                  placeholder={t.common.typeToConfirm(project.name)}
                  value={confirm}
                  onChange={(e) => setConfirm(e.target.value)}
                  aria-label={t.common.typeToConfirm(project.name)}
                />
                <Button variant="danger" disabled={confirm !== project.name} loading={del.isPending} onClick={() => del.mutate()}>
                  {t.common.delete}
                </Button>
              </div>
            </div>
          )}
        </div>
      </DialogContent>
    </Dialog>
  )
}

type ProtectionPatch = { protection?: Partial<ProjectProtection>; toolbar?: Partial<ProjectToolbar> }

/** Deployment protection and the preview toolbar. Switches save at once, like "previews". */
function ProtectionSettings({ org, project, canWrite }: { org: string; project: Project; canWrite: boolean }) {
  const t = useT()
  const qc = useQueryClient()
  const key = qk.project(org, project.id)
  const pr = protectionOf(project)
  const tb = toolbarOf(project)
  const patch = useMutation({
    mutationFn: (b: ProtectionPatch) => api.updateProject(org, project.id, b),
    onMutate: async (b) => {
      await qc.cancelQueries({ queryKey: key })
      const prev = qc.getQueryData<Project>(key)
      qc.setQueryData<Project>(key, (p) =>
        p ? { ...p, protection: { ...protectionOf(p), ...b.protection }, toolbar: { ...toolbarOf(p), ...b.toolbar } } : p,
      )
      return { prev }
    },
    onError: (e, _b, ctx) => {
      if (ctx?.prev) qc.setQueryData(key, ctx.prev)
      toastError(t, e)
    },
    onSettled: () => void qc.invalidateQueries({ queryKey: key }),
  })
  const row = (id: string, label: string, hint: string | undefined, checked: boolean, onChange: (v: boolean) => void) => (
    <div className="flex items-start justify-between gap-4 px-3.5 py-3">
      <div className="min-w-0">
        <label htmlFor={id} className="text-base font-medium text-title">
          {label}
        </label>
        {hint && <p className="mt-0.5 font-desc text-xs text-description">{hint}</p>}
      </div>
      <Switch id={id} checked={checked} disabled={!canWrite} onCheckedChange={onChange} aria-label={label} />
    </div>
  )
  return (
    <>
      <section className="flex flex-col gap-2" aria-labelledby="p-protection">
        <div>
          <h3 id="p-protection" className="flex items-center gap-1.5 text-base font-medium text-title">
            <ShieldCheck className="size-4 text-description" aria-hidden />
            {t.protection.title}
          </h3>
          <p className="mt-0.5 font-desc text-xs text-description">{t.protection.hint}</p>
        </div>
        <div className="divide-y divide-border-light rounded-lg border border-border-light">
          {row('p-protect-previews', t.protection.previews, t.protection.previewsHint, pr.previews, (v) => patch.mutate({ protection: { previews: v } }))}
          {row('p-protect-production', t.protection.production, t.protection.productionHint, pr.production, (v) =>
            patch.mutate({ protection: { production: v } }),
          )}
          {row('p-forward-user', t.protection.forwardUser, t.protection.forwardUserHint, pr.forward_user, (v) =>
            patch.mutate({ protection: { forward_user: v } }),
          )}
        </div>
      </section>
      <section className="flex flex-col gap-2" aria-labelledby="p-toolbar">
        <div>
          <h3 id="p-toolbar" className="flex items-center gap-1.5 text-base font-medium text-title">
            <PanelBottom className="size-4 text-description" aria-hidden />
            {t.protection.toolbarTitle}
          </h3>
          <p className="mt-0.5 font-desc text-xs text-description">{t.protection.toolbarHint}</p>
        </div>
        <div className="divide-y divide-border-light rounded-lg border border-border-light">
          {row('p-toolbar-previews', t.protection.toolbarPreviews, undefined, tb.previews, (v) => patch.mutate({ toolbar: { previews: v } }))}
          {row('p-toolbar-production', t.protection.toolbarProduction, undefined, tb.production, (v) => patch.mutate({ toolbar: { production: v } }))}
        </div>
      </section>
    </>
  )
}

/**
 * Which production variable keys new previews get (rule 7: nothing by default). Only keys are
 * listed; values never reach the browser, the server copies them.
 */
function PreviewCopyKeys({
  org,
  prodEnvId,
  value,
  onChange,
  disabled,
}: {
  org: string
  prodEnvId?: string
  value: string[]
  onChange: (keys: string[]) => void
  disabled?: boolean
}) {
  const t = useT()
  const vars = useQuery({ ...q.variables(org, prodEnvId ?? ''), enabled: !!prodEnvId })
  const [filter, setFilter] = React.useState('')
  const prodKeys = React.useMemo(() => [...new Set((vars.data?.items ?? []).map((v) => v.key))].sort(), [vars.data])
  const missing = value.filter((k) => !prodKeys.includes(k))
  const all = [...prodKeys, ...missing]
  const needle = filter.trim().toLowerCase()
  const shown = needle ? all.filter((k) => k.toLowerCase().includes(needle)) : all
  const toggle = (k: string, on: boolean) => onChange(on ? [...new Set([...value, k])].sort() : value.filter((x) => x !== k))
  return (
    <div className="flex flex-col gap-2">
      <div>
        <div className="flex items-baseline justify-between gap-3">
          <span className="text-base font-medium text-title">{t.project.copyKeys}</span>
          <span className="shrink-0 text-xs text-description tabular-nums">{t.project.copyKeysCount(value.length)}</span>
        </div>
        <p className="mt-0.5 font-desc text-xs text-description">{t.project.copyKeysHint}</p>
      </div>
      {vars.isPending && prodEnvId ? (
        <div className="flex flex-col gap-2 rounded-lg border border-border-light bg-fill-weak p-3">
          <Skeleton className="h-4 w-40" />
          <Skeleton className="h-4 w-32" />
        </div>
      ) : all.length === 0 ? (
        <p className="rounded-lg border border-dashed border-border px-3 py-4 text-center font-desc text-sm text-description">{t.project.copyKeysEmpty}</p>
      ) : (
        <div className="overflow-hidden rounded-lg border border-border-light">
          {all.length > 6 && (
            <div className="relative border-b border-border-light">
              <Search className="pointer-events-none absolute left-3.5 top-1/2 size-3.5 -translate-y-1/2 text-helper" />
              <input
                value={filter}
                onChange={(e) => setFilter(e.target.value)}
                placeholder={t.project.copyKeysFilter}
                aria-label={t.project.copyKeysFilter}
                className="h-10 w-full bg-transparent pl-9 pr-3 font-mono text-sm text-title outline-none placeholder:font-sans placeholder:text-helper focus-visible:shadow-[inset_0_0_0_2px_var(--focus)]"
              />
            </div>
          )}
          <ul className="max-h-56 divide-y divide-border-light overflow-y-auto scrollbar-thin">
            {shown.map((k) => {
              const on = value.includes(k)
              const gone = !prodKeys.includes(k)
              return (
                <li key={k}>
                  <label className={cn('flex min-h-10 cursor-pointer items-center gap-3 px-3.5 py-2 hover:bg-fill-weak', disabled && 'cursor-not-allowed opacity-60')}>
                    <input
                      type="checkbox"
                      checked={on}
                      disabled={disabled}
                      onChange={(e) => toggle(k, e.target.checked)}
                      className="size-4 shrink-0 accent-primary"
                    />
                    <span className="min-w-0 flex-1 truncate font-mono text-sm text-title">{k}</span>
                    {gone && <Badge tone="warn">{t.project.copyKeysMissing}</Badge>}
                  </label>
                </li>
              )
            })}
            {shown.length === 0 && <li className="px-3 py-3 text-center font-desc text-sm text-description">{t.logs.noMatch}</li>}
          </ul>
        </div>
      )}
    </div>
  )
}
