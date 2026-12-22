import * as React from 'react'
import { SettingsSkeleton } from './settings-skeleton'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Building2,
  ChevronDown,
  ExternalLink,
  GitBranch,
  Lock,
  Plus,
  Search,
  Settings2,
  ShieldCheck,
  TriangleAlert,
  Unplug,
  User,
} from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { goToGitHub, type GitHubReturn } from '@/lib/github-nav'
import { q, qk } from '@/lib/queries'
import type { GitHubAppStatus, GitHubInstallationView, GitHubRepo } from '@/lib/types'
import { cn } from '@/lib/utils'
import { fmtDate, useLang, useT } from '@/i18n'
import { useCloudComputeText } from '@/i18n/cloud-compute'
import { useGitText } from '@/i18n/git'
import { GitHubMark } from './source'
import { CopyButton, ErrorState, Mono, Segmented } from './common'
import { ConfirmDialog } from './confirm'
import { SEC_HEAD } from './project-settings'
import { toastError } from './toast-error'
import { Badge } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardHeader } from './ui/card'
import { Callout, toast } from './ui/feedback'
import { Field, Input } from './ui/input'
import { Switch } from './ui/menu'

export type { GitHubReturn } from '@/lib/github-nav'

/** Repositories of the org's installations grouped per installation (account). */
export function groupByInstallation(repos: GitHubRepo[]) {
  const m = new Map<number, { installationId: number; account: string; repos: GitHubRepo[] }>()
  for (const r of repos) {
    const g = m.get(r.installation_id) ?? { installationId: r.installation_id, account: r.full_name.split('/')[0] ?? '', repos: [] }
    g.repos.push(r)
    m.set(r.installation_id, g)
  }
  return [...m.values()].sort((a, b) => a.account.localeCompare(b.account))
}

/** GitHub state for an org: the app, the org's installations and their repositories. */
export function useGitHub(org: string) {
  const app = useQuery(q.githubApp())
  const configured = !!app.data?.configured
  const installs = useQuery({ ...q.githubInstallations(org), enabled: configured })
  const repos = useQuery({ ...q.githubRepos(org), enabled: configured })
  return { app, configured, installs, repos }
}

export function returnText(t: ReturnType<typeof useT>, reason?: string, table: Record<string, string> = t.github.errorReasons): string {
  // The reason comes from the URL: only the table's own keys count (not `__proto__` & co.).
  const v = reason && Object.hasOwn(table, reason) ? table[reason] : undefined
  return typeof v === 'string' && v ? v : table.default!
}

/** The outcome of a connection, shown above the GitHub sections. */
export function GitHubReturnCallout({ returned, className }: { returned?: GitHubReturn | null; className?: string }) {
  const t = useT()
  if (!returned) return null
  if (returned.github === 'connected')
    return (
      <Callout tone="ok" title={t.github.connectedTitle} className={className}>
        {t.github.connectedBody}
      </Callout>
    )
  if (returned.github === 'updated') return <Callout className={className}>{t.github.updatedToast}</Callout>
  if (returned.github === 'requested')
    return (
      <Callout tone="warn" title={t.github.requestedTitle} className={className}>
        {t.github.requestedBody}
      </Callout>
    )
  return (
    <Callout tone="danger" title={t.github.errorTitle} className={className}>
      {returnText(t, returned.reason)}
    </Callout>
  )
}

/** Toasts a GitHub return once and refreshes what changed. */
export function useAnnounceGitHubReturn(org: string, returned: GitHubReturn | null) {
  const t = useT()
  const qc = useQueryClient()
  const seen = React.useRef<GitHubReturn | null>(null)
  React.useEffect(() => {
    if (!returned || seen.current === returned) return
    seen.current = returned
    if (returned.github === 'connected' || returned.github === 'updated') {
      toast(returned.github === 'connected' ? t.github.connectedToast : t.github.updatedToast)
      void qc.invalidateQueries({ queryKey: qk.githubRepos(org) })
      void qc.invalidateQueries({ queryKey: qk.githubInstallations(org) })
      void qc.invalidateQueries({ queryKey: ['update-app-installations'] })
      void qc.invalidateQueries({ queryKey: qk.updates })
    } else if (returned.github === 'error') toast(t.github.errorTitle, 'danger')
  }, [returned, org, qc, t])
}

/** "Connect GitHub": asks the panel for the install link (single-use state) and leaves. */
export function ConnectGitHubButton({
  org,
  returnTo,
  variant = 'primary',
  size,
  label,
  disabled,
  className,
}: {
  org: string
  returnTo?: string
  variant?: 'primary' | 'secondary' | 'ghost'
  size?: 'sm' | 'lg'
  label?: React.ReactNode
  disabled?: boolean
  className?: string
}) {
  const t = useT()
  const go = useMutation({
    mutationFn: () => api.connectGitHub(org, returnTo),
    onSuccess: (r) => void goToGitHub(r.url),
    onError: (e) => toastError(t, e),
  })
  return (
    <Button
      variant={variant}
      size={size}
      className={className}
      loading={go.isPending || go.isSuccess}
      disabled={disabled}
      title={disabled ? t.github.memberOnly : undefined}
      onClick={() => go.mutate()}
      data-testid="github-connect"
    >
      <GitHubMark className="size-4" />
      {label ?? t.github.connect}
    </Button>
  )
}

function IconTile({ children }: { children: React.ReactNode }) {
  return (
    <span className="grid size-10 shrink-0 place-items-center rounded-[12px] border border-border-light bg-surface shadow-xs [&_svg]:size-5">
      {children}
    </span>
  )
}

/** No installation yet: one big button. */
export function ConnectGitHubEmpty({ org, canConnect, returnTo }: { org: string; canConnect: boolean; returnTo?: string }) {
  const t = useT()
  return (
    <div className="flex flex-col items-center gap-4 px-5 py-8 text-center" data-testid="github-connect-empty">
      <IconTile>
        <GitHubMark className="text-title" />
      </IconTile>
      <div className="max-w-md">
        <div className="text-md font-medium text-title">{t.github.connectBig}</div>
        <p className="mt-1 font-desc text-base text-subtitle">{t.github.connectHint}</p>
      </div>
      <ConnectGitHubButton org={org} returnTo={returnTo} size="lg" disabled={!canConnect} />
      <p className="max-w-xl font-desc text-sm text-description">{t.github.alreadyInstalled}</p>
    </div>
  )
}

/** Not a platform admin and no app: who to ask, and a link to give them. */
export function AskAdminForGitHub({ org }: { org: string }) {
  const t = useT()
  const link = typeof window === 'undefined' ? '' : `${window.location.origin}/o/${org}/settings/git?section=app`
  return (
    <div className="flex gap-3 p-5" data-testid="github-ask-admin">
      <IconTile>
        <ShieldCheck className="text-subtitle" />
      </IconTile>
      <div className="min-w-0">
        <div className="text-md font-medium text-title">{t.github.askAdminTitle}</div>
        <p className="mt-1 max-w-xl font-desc text-base text-subtitle">{t.github.askAdminBody}</p>
        <div className="mt-3 flex min-w-0 flex-wrap items-center gap-2">
          <Mono className="min-w-0 max-w-full truncate rounded-md bg-fill-weak px-2 py-1 text-xs">{link}</Mono>
          <CopyButton value={link} label={t.github.askAdminLink} />
        </div>
      </div>
    </div>
  )
}

const PERM_ORDER = ['contents', 'metadata', 'pull_requests', 'statuses']

function PermissionList({ perms }: { perms: Record<string, string> }) {
  const t = useT()
  const keys = [...PERM_ORDER.filter((k) => k in perms), ...Object.keys(perms).filter((k) => !PERM_ORDER.includes(k)).sort()]
  return (
    <ul className="flex flex-col gap-1.5" data-testid="github-permissions">
      {keys.map((k) => (
        <li key={k} className="flex min-w-0 items-start gap-2 font-desc text-sm text-subtitle">
          <Badge tone={perms[k] === 'write' ? 'warn' : 'outline'} className="mt-px shrink-0 font-mono">
            {k}: {perms[k] === 'write' ? t.githubApp.permWrite : t.githubApp.permRead}
          </Badge>
          <span className="min-w-0">{t.githubApp.perms[k] ?? ''}</span>
        </li>
      ))}
    </ul>
  )
}

/** Platform admin, no app yet: create it on GitHub (manifest flow). */
export function CreateGitHubAppForm({ org, compact, returnTo }: { org: string; compact?: boolean; returnTo?: string }) {
  const t = useT()
  const ct = useCloudComputeText()
  const status = useQuery(q.githubAppSettings())
  const [owner, setOwner] = React.useState<'user' | 'organization'>('user')
  const [orgName, setOrgName] = React.useState('')
  const [name, setName] = React.useState('')
  const [isPublic, setPublic] = React.useState(false)
  const [enableRunners, setEnableRunners] = React.useState(false)
  const [open, setOpen] = React.useState(!compact)
  const [err, setErr] = React.useState<{ field?: string; message: string } | null>(null)
  React.useEffect(() => {
    if (status.data && !name) setName(status.data.default_name)
  }, [status.data, name])
  const start = useMutation({
    mutationFn: () => api.startGitHubManifest({ owner, organization: owner === 'organization' ? orgName.trim() : undefined, name: name.trim(), public: isPublic, org, return_to: returnTo, ...(enableRunners ? { enable_runners: true } : {}) }),
    onSuccess: (r) => void goToGitHub(r.form_url),
    onError: (e) => {
      if (e instanceof ApiError && e.field) setErr({ field: e.field, message: e.message })
      else toastError(t, e)
    },
  })
  // `compact` sits in the new-service wizard's bordered box, which gives no padding of its own.
  if (status.isPending) return <div className={compact ? 'px-5' : undefined}><SettingsSkeleton embedded /></div>
  if (status.isError) return <ErrorState className="m-4" error={status.error} onRetry={() => status.refetch()} />
  const s = status.data
  const otherOrigin = typeof window !== 'undefined' && s.panel_url && !s.panel_url.startsWith(window.location.origin)
  // Not a <form>: the new-service wizard renders this inside its own form, and a nested form makes
  // the browser submit (and reload) the page instead of starting the manifest flow.
  const submit = () => {
    if (start.isPending || start.isSuccess) return
    setErr(null)
    start.mutate()
  }
  const submitOnEnter = (e: React.KeyboardEvent) => {
    if (e.key !== 'Enter' || !(e.target instanceof HTMLInputElement)) return
    e.preventDefault() // also keeps an enclosing form from submitting
    if (name.trim() && (owner !== 'organization' || orgName.trim())) submit()
  }
  return (
    <div className={cn('flex flex-col gap-4', compact ? 'p-5' : 'pb-5 pt-4')} data-testid="github-create-app">
      {compact && (
        <div className="flex gap-3">
          <IconTile>
            <GitHubMark className="text-title" />
          </IconTile>
          <div className="min-w-0">
            <div className="text-md font-medium text-title">{t.github.createTitle}</div>
            <p className="mt-1 max-w-xl font-desc text-base text-subtitle">{t.github.createBody}</p>
          </div>
        </div>
      )}
      {!s.public_https && (
        <Callout tone="warn" title={t.githubApp.httpWarnTitle}>
          {t.githubApp.httpWarnBody(s.urls.webhook_url)}
        </Callout>
      )}
      {otherOrigin && (
        <Callout tone="warn" title={t.githubApp.otherOriginTitle}>
          {t.githubApp.otherOriginBody(s.panel_url)}
        </Callout>
      )}
      {compact && !open ? (
        <div>
          <Button variant="primary" onClick={() => setOpen(true)} data-testid="github-create-open">
            <GitHubMark className="size-4" />
            {t.github.createAction}
          </Button>
        </div>
      ) : (
        <div role="group" onKeyDown={submitOnEnter} className="flex flex-col gap-4">
          <Field label={t.githubApp.ownerLabel}>
            <Segmented
              value={owner}
              onChange={setOwner}
              className="self-start"
              options={[
                { value: 'user', label: <><User />{t.githubApp.ownerUser}</> },
                { value: 'organization', label: <><Building2 />{t.githubApp.ownerOrg}</> },
              ]}
            />
          </Field>
          <div className="grid gap-4 sm:grid-cols-2">
            {owner === 'organization' && (
              <Field label={t.githubApp.orgName} htmlFor="gh-org" hint={t.githubApp.orgNameHint} error={err?.field === 'organization' ? err.message : undefined}>
                <Input id="gh-org" value={orgName} onChange={(e) => setOrgName(e.target.value)} placeholder="acme" className="font-mono" autoComplete="off" />
              </Field>
            )}
            <Field label={t.githubApp.name} htmlFor="gh-name" hint={t.githubApp.nameHint} error={err?.field === 'name' ? err.message : undefined}>
              <Input id="gh-name" value={name} maxLength={34} onChange={(e) => setName(e.target.value)} className="font-mono" autoComplete="off" />
            </Field>
          </div>
          <label className="flex cursor-pointer items-start gap-3">
            <Switch checked={isPublic} onCheckedChange={setPublic} aria-label={t.githubApp.publicLabel} className="mt-0.5" />
            <span className="min-w-0">
              <span className="block text-base font-medium text-title">{t.githubApp.publicLabel}</span>
              <span className="block font-desc text-sm text-description">{t.githubApp.publicHint}</span>
            </span>
          </label>
          <label className="flex cursor-pointer items-start gap-3">
            <Switch checked={enableRunners} onCheckedChange={setEnableRunners} aria-label={ct.runners.manifest.label} className="mt-0.5" />
            <span className="min-w-0">
              <span className="block text-base font-medium text-title">{ct.runners.manifest.label}</span>
              <span className="block font-desc text-sm text-description">{ct.runners.manifest.hint}</span>
            </span>
          </label>
          <div className="rounded-lg bg-fill-weak p-3.5">
            <div className="mb-2 text-sm font-medium text-title">{t.githubApp.permissionsTitle}</div>
            <PermissionList perms={enableRunners ? { ...s.permissions, administration: 'write' } : s.permissions} />
            <p className="mt-2.5 font-desc text-xs text-description">
              <span className="font-medium text-subtitle">{t.githubApp.eventsTitle}: </span>
              {t.githubApp.eventsBody}
              {enableRunners && <span className="font-mono text-title">{ct.runners.manifest.extraEvents}</span>}
            </p>
          </div>
          <div>
            <Button type="button" onClick={submit} variant="primary" loading={start.isPending || start.isSuccess} disabled={!name.trim() || (owner === 'organization' && !orgName.trim())} data-testid="github-create-submit">
              <GitHubMark className="size-4" />
              {start.isPending || start.isSuccess ? t.githubApp.creating : t.githubApp.create}
            </Button>
          </div>
        </div>
      )}
    </div>
  )
}

/**
 * What a page shows when it cannot list repositories yet: create the app (platform admin), ask
 * an admin, or connect an account. Children render once the org has an installation.
 */
export function GitHubGate({
  org,
  canConnect,
  returnTo,
  children,
}: {
  org: string
  canConnect: boolean
  returnTo?: string
  children?: React.ReactNode
}) {
  const t = useT()
  const { app, configured, installs } = useGitHub(org)
  if (app.isPending) return <SettingsSkeleton variant="list" embedded />
  if (app.isError) return <ErrorState className="m-4" error={app.error} onRetry={() => app.refetch()} />
  if (!configured) {
    if (app.data.can_create) return <CreateGitHubAppForm org={org} compact returnTo={returnTo} />
    if (app.data.source === 'flags')
      return (
        <div className="p-5">
          <Callout tone="warn">{t.github.flagsBroken}</Callout>
        </div>
      )
    return <AskAdminForGitHub org={org} />
  }
  if (installs.isPending) return <SettingsSkeleton variant="list" embedded />
  if (installs.isError) return <ErrorState className="m-4" error={installs.error} onRetry={() => installs.refetch()} />
  if (installs.data.items.length === 0) return <ConnectGitHubEmpty org={org} canConnect={canConnect} returnTo={returnTo} />
  return <>{children}</>
}

function AccountAvatar({ login, org }: { login: string; org?: boolean }) {
  return (
    <span
      className={cn(
        'grid size-9 shrink-0 place-items-center bg-surface text-sm font-medium text-title shadow-[var(--shadow-default),0_0_0_1px_var(--border-light)]',
        org ? 'rounded-[10px]' : 'rounded-full',
      )}
    >
      {login.slice(0, 1).toUpperCase()}
    </span>
  )
}

const REPOS_FOLDED = 4

function InstallationRow({
  org,
  inst,
  repos,
  canUnlink,
}: {
  org: string
  inst: GitHubInstallationView
  repos: GitHubRepo[]
  canUnlink: boolean
}) {
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()
  const [open, setOpen] = React.useState(false)
  const [confirm, setConfirm] = React.useState(false)
  const unlink = useMutation({
    mutationFn: () => api.unlinkInstallation(org, inst.installation_id),
    onSuccess: () => {
      setConfirm(false)
      toast(t.github.unlinked)
      void qc.invalidateQueries({ queryKey: qk.githubInstallations(org) })
      void qc.invalidateQueries({ queryKey: qk.githubRepos(org) })
      void qc.invalidateQueries({ queryKey: ['update-app-installations'] })
      void qc.invalidateQueries({ queryKey: qk.updates })
    },
    onError: (e) => {
      setConfirm(false)
      toastError(t, e)
    },
  })
  const shown = open ? repos : repos.slice(0, REPOS_FOLDED)
  const isOrg = inst.account_type === 'Organization'
  return (
    <li className="py-4" data-testid="github-installation">
      <div className="flex flex-wrap items-center gap-3">
        <AccountAvatar login={inst.account_login} org={isOrg} />
        <div className="min-w-0 flex-1">
          <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1">
            <span className="truncate font-mono text-sm font-medium text-title">{inst.account_login}</span>
            {inst.account_type && <Badge tone="outline">{isOrg ? t.github.accountOrg : t.github.accountUser}</Badge>}
            {inst.status === 'suspended' && <Badge tone="warn">{t.github.statusSuspended}</Badge>}
            {inst.status === 'missing' && <Badge tone="danger">{t.github.statusMissing}</Badge>}
            {inst.status === 'unknown' && <Badge tone="neutral">{t.github.statusUnknown}</Badge>}
          </div>
          <div className="mt-0.5 font-desc text-xs text-description">
            {[
              inst.repository_selection === 'all' ? t.github.reposAll : inst.repository_selection === 'selected' ? t.github.reposSelected : '',
              inst.status === 'active' ? t.github.repoCount(repos.length) : '',
              inst.connected_at ? fmtDate(lang, inst.connected_at) : '',
            ]
              .filter(Boolean)
              .join(' · ')}
          </div>
        </div>
        <div className="flex max-w-full shrink-0 flex-wrap items-center gap-2 max-sm:w-full max-sm:pl-12">
          {inst.manage_url && (
            <Button variant="ghost" size="sm" asChild>
              <a href={inst.manage_url} target="_blank" rel="noreferrer">
                <Settings2 />
                {t.github.manage}
              </a>
            </Button>
          )}
          <Button variant="danger-ghost" size="sm" disabled={!canUnlink} title={canUnlink ? undefined : t.github.ownerOnlyUnlink} onClick={() => setConfirm(true)}>
            <Unplug />
            {t.github.unlink}
          </Button>
        </div>
      </div>
      {inst.status === 'missing' && <p className="mt-2 font-desc text-sm text-description sm:ml-12">{t.github.missingHint}</p>}
      {inst.status === 'suspended' && <p className="mt-2 font-desc text-sm text-description sm:ml-12">{t.github.suspendedHint}</p>}
      {shown.length > 0 && (
        <ul className="mt-3 grid gap-1.5 sm:ml-12 sm:grid-cols-2">
          {shown.map((r) => (
            <li key={r.id} className="flex h-9 min-w-0 items-center gap-2 rounded-full bg-fill-weak px-3">
              {r.private ? <Lock className="size-3.5 shrink-0 text-description" aria-label={t.github.private} /> : <GitHubMark className="size-3.5 shrink-0 text-description" />}
              <a href={r.html_url} target="_blank" rel="noreferrer" className="min-w-0 flex-1 truncate rounded-xs font-mono text-xs font-medium text-title hover:underline hover:underline-offset-4">
                {r.full_name.split('/')[1]}
              </a>
              <span className="inline-flex shrink-0 items-center gap-1 font-mono text-[11px] text-description">
                <GitBranch className="size-3" />
                {r.default_branch}
              </span>
            </li>
          ))}
        </ul>
      )}
      {repos.length > REPOS_FOLDED && (
        <Button variant="ghost" size="sm" className="mt-1.5 sm:ml-11" onClick={() => setOpen((v) => !v)}>
          <ChevronDown className={cn('transition-transform', open && 'rotate-180')} />
          {open ? t.github.showLess : t.github.showAll(repos.length)}
        </Button>
      )}
      <ConfirmDialog
        open={confirm}
        onOpenChange={setConfirm}
        danger
        title={t.github.unlinkTitle(inst.account_login)}
        body={t.github.unlinkBody}
        confirmLabel={t.github.unlink}
        loading={unlink.isPending}
        onConfirm={() => unlink.mutate()}
      />
    </li>
  )
}

/** Team settings → "GitHub connections". */
export function GitHubCard({
  org,
  canConnect,
  canUnlink,
  returned,
  returnTo,
}: {
  org: string
  canConnect: boolean
  canUnlink: boolean
  returned?: GitHubReturn | null
  returnTo?: string
}) {
  const t = useT()
  const { configured, installs, repos } = useGitHub(org)
  const list = installs.data?.items ?? []
  const byInst = new Map<number, GitHubRepo[]>()
  for (const r of repos.data?.items ?? []) byInst.set(r.installation_id, [...(byInst.get(r.installation_id) ?? []), r])
  return (
    <Card data-testid="github-card">
      <CardHeader
        className={SEC_HEAD}
        title={
          <span className="inline-flex items-center gap-2">
            <GitHubMark className="size-4" />
            {t.github.connectionsTitle}
            {configured && list.length > 0 && <Badge tone="ok">{t.github.connectedBadge(list.length)}</Badge>}
          </span>
        }
        description={t.github.connectionsSubtitle}
        actions={configured && list.length > 0 ? <ConnectGitHubButton org={org} returnTo={returnTo} variant="secondary" label={t.github.addMore} disabled={!canConnect} /> : null}
      />
      <GitHubReturnCallout returned={returned} className="mt-4" />
      <GitHubGate org={org} canConnect={canConnect} returnTo={returnTo}>
        <ul className="mt-4 divide-y divide-border-light border-t border-border-light">
          {list.map((i) => (
            <InstallationRow key={i.installation_id} org={org} inst={i} repos={byInst.get(i.installation_id) ?? []} canUnlink={canUnlink} />
          ))}
        </ul>
        {repos.isError && <ErrorState className="m-4" error={repos.error} onRetry={() => repos.refetch()} />}
      </GitHubGate>
    </Card>
  )
}

/** Debounced value: the list filters after typing pauses, not on every keystroke. */
function useDebounced<T>(value: T, ms: number): T {
  const [v, setV] = React.useState(value)
  React.useEffect(() => {
    const id = setTimeout(() => setV(value), ms)
    return () => clearTimeout(id)
  }, [value, ms])
  return v
}

const PAGE = 50

/** What the picker needs of a repository: GitHub App repositories and Git connection repositories both fit. */
export interface PickerRepo {
  id: number
  full_name: string
  default_branch: string
  private: boolean
  /** false: Berth cannot create the webhook there, so pushes do not deploy. */
  can_admin?: boolean
}

/** Searchable list of the org's repositories (new-service wizard, step 1). */
export function RepoPicker<R extends PickerRepo = GitHubRepo>({
  repos,
  value,
  onSelect,
  invalid,
  footer,
}: {
  repos: R[]
  value: number
  onSelect: (r: R) => void
  invalid?: boolean
  footer?: React.ReactNode
}) {
  const t = useT()
  const g = useGitText()
  const [query, setQuery] = React.useState('')
  const [limit, setLimit] = React.useState(PAGE)
  const needle = useDebounced(query.trim().toLowerCase(), 150)
  React.useEffect(() => setLimit(PAGE), [needle])
  const matched = React.useMemo(
    () => (needle ? repos.filter((r) => r.full_name.toLowerCase().includes(needle)) : repos),
    [repos, needle],
  )
  const shown = matched.slice(0, limit)
  return (
    <div className={cn('overflow-hidden rounded-lg border border-input bg-surface-medium', invalid && 'border-danger')}>
      <div className="relative border-b border-border-light">
        <Search className="pointer-events-none absolute left-3.5 top-1/2 size-4 -translate-y-1/2 text-helper" />
        <Input
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          placeholder={t.github.searchRepos}
          aria-label={t.github.searchRepos}
          className="rounded-none border-0 bg-transparent pl-10 pr-3 focus-visible:shadow-[inset_0_-2px_0_var(--focus)]"
        />
      </div>
      <div role="radiogroup" aria-label={t.github.pickRepo} className="max-h-64 overflow-y-auto scrollbar-thin">
        {shown.length === 0 ? (
          <p className="px-3 py-6 text-center font-desc text-base text-description">{repos.length === 0 ? t.github.noRepos : t.github.noRepoMatch}</p>
        ) : (
          shown.map((r) => {
            const active = r.id === value
            const [owner, name] = r.full_name.split('/')
            return (
              <button
                key={r.id}
                type="button"
                role="radio"
                aria-checked={active}
                onClick={() => onSelect(r)}
                className={cn(
                  'flex w-full items-center gap-3 border-b border-border-light px-3.5 py-2.5 text-left transition-colors last:border-b-0 hover:bg-fill-weak focus-visible:bg-fill-weak focus-visible:shadow-[inset_0_0_0_2px_var(--focus)]',
                  active && 'bg-fill-weak hover:bg-fill-weak',
                )}
              >
                <span className={cn('grid size-4 shrink-0 place-items-center rounded-full border border-border', active && 'border-primary')}>
                  {active && <span className="size-2 rounded-full bg-primary" />}
                </span>
                <span className="flex min-w-0 flex-1 items-center gap-1.5 text-base">
                  <span className="min-w-0 truncate font-mono text-sm">
                    <span className="text-description">{owner}/</span>
                    <span className="font-medium text-title">{name}</span>
                  </span>
                  {r.private && (
                    <Badge tone="outline" className="h-4 px-1.5 text-[10px]">
                      <Lock />
                      {t.github.private}
                    </Badge>
                  )}
                  {r.can_admin === false && (
                    <Badge tone="warn" className="h-4 px-1.5 text-[10px]" title={g.noWebhookTitle}>
                      {g.noWebhook}
                    </Badge>
                  )}
                </span>
                <span className="hidden shrink-0 items-center gap-1 font-mono text-[11px] text-description sm:inline-flex">
                  <GitBranch className="size-3" />
                  {r.default_branch}
                </span>
              </button>
            )
          })
        )}
        {matched.length > limit && (
          <button
            type="button"
            onClick={() => setLimit((n) => n + PAGE)}
            className="flex w-full items-center justify-center gap-1.5 px-3 py-2.5 text-sm font-medium text-subtitle hover:bg-fill-weak hover:text-title"
          >
            <ChevronDown className="size-3.5" />
            {t.github.showAll(matched.length)}
          </button>
        )}
      </div>
      {footer && <div className="flex flex-wrap items-center gap-1.5 border-t border-border-light bg-fill-weak px-2.5 py-2">{footer}</div>}
    </div>
  )
}

/** Footer of the repository picker: change access on GitHub, or connect another account. */
export function RepoPickerFooter({ org, returnTo, canConnect }: { org: string; returnTo: string; canConnect: boolean }) {
  const t = useT()
  const installs = useQuery(q.githubInstallations(org))
  const manage = (installs.data?.items ?? []).filter((i) => i.manage_url)
  return (
    <>
      {manage.map((i) => (
        <Button key={i.installation_id} variant="ghost" size="sm" asChild>
          <a href={i.manage_url} target="_blank" rel="noreferrer">
            <Settings2 />
            {t.github.manage}
            {manage.length > 1 && <span className="font-mono text-description">{i.account_login}</span>}
            <ExternalLink className="text-description" />
          </a>
        </Button>
      ))}
      <ConnectGitHubButton org={org} returnTo={returnTo} variant="ghost" size="sm" label={<><Plus className="size-3.5" />{t.github.addMore}</>} disabled={!canConnect} />
    </>
  )
}

// ---------- platform settings: the GitHub App ----------

function UrlRow({ label, value, stale }: { label: string; value: string; stale?: string }) {
  return (
    <div className="min-w-0">
      <dt className="text-sm font-medium text-title">{label}</dt>
      <dd className="flex min-w-0 items-center gap-1">
        <Mono className="min-w-0 truncate text-xs">{value}</Mono>
        <CopyButton value={value} />
      </dd>
      {stale && stale !== value && <dd className="truncate font-mono text-[11px] text-description line-through">{stale}</dd>}
    </div>
  )
}

function AppDetails({ s }: { s: GitHubAppStatus }) {
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()
  const [confirmDelete, setConfirmDelete] = React.useState(false)
  const set = (v: GitHubAppStatus) => qc.setQueryData(qk.githubAppSettings, v)
  const urls = useMutation({
    mutationFn: (manual: boolean) => api.updateGitHubAppURLs(manual),
    onSuccess: (v, manual) => {
      set(v)
      toast(manual ? t.githubApp.manualConfirmed : t.githubApp.webhookUpdated)
    },
    onError: (e) => toastError(t, e),
  })
  const remove = useMutation({
    mutationFn: api.deleteGitHubApp,
    onSuccess: () => {
      setConfirmDelete(false)
      toast(t.githubApp.disconnected)
      void qc.invalidateQueries({ queryKey: qk.githubAppSettings })
      void qc.invalidateQueries({ queryKey: qk.githubApp })
    },
    onError: (e) => {
      setConfirmDelete(false)
      toastError(t, e)
    },
  })
  const reg = s.registered
  const fromFlags = s.source === 'flags'
  const rows: [string, React.ReactNode][] = [
    [t.githubApp.owner, s.owner ? <span className="inline-flex items-center gap-1.5"><span className="font-mono">{s.owner}</span>{s.owner_type && <Badge tone="outline">{s.owner_type === 'Organization' ? t.github.accountOrg : t.github.accountUser}</Badge>}</span> : '—'],
    [t.githubApp.appId, <Mono key="id">{String(s.app_id ?? '—')}</Mono>],
    [t.githubApp.visibility, fromFlags ? '—' : s.public ? t.githubApp.visibilityPublic : t.githubApp.visibilityPrivate],
    [t.githubApp.oauth, s.oauth ? t.githubApp.oauthOn : t.githubApp.oauthOff],
    [t.githubApp.created, s.created_at ? fmtDate(lang, s.created_at) : '—'],
  ]
  return (
    <div className="flex flex-col gap-4 pb-5 pt-4" data-testid="github-app-details">
      {fromFlags && <Callout>{t.githubApp.flagsBody}</Callout>}
      {s.needs_url_update && !fromFlags && (
        <Callout tone="warn" title={t.githubApp.needsUpdateTitle}>
          <p>{t.githubApp.needsUpdateBody}</p>
          <div className="mt-2 flex flex-wrap gap-2">
            <Button size="sm" variant="primary" loading={urls.isPending && urls.variables === false} onClick={() => urls.mutate(false)} data-testid="github-update-webhook">
              {t.githubApp.updateWebhook}
            </Button>
            {s.settings_url && (
              <Button size="sm" asChild>
                <a href={s.settings_url} target="_blank" rel="noreferrer">
                  {t.githubApp.settingsLink}
                  <ExternalLink />
                </a>
              </Button>
            )}
            <Button size="sm" variant="ghost" loading={urls.isPending && urls.variables === true} onClick={() => urls.mutate(true)}>
              {t.githubApp.confirmManual}
            </Button>
          </div>
        </Callout>
      )}
      {!s.public_https && (
        <Callout tone="warn" title={t.githubApp.httpWarnTitle}>
          {t.githubApp.httpWarnBody(s.urls.webhook_url)}
        </Callout>
      )}
      <dl className="grid gap-x-6 gap-y-3 sm:grid-cols-2">
        {rows.map(([k, v]) => (
          <div key={k} className="min-w-0">
            <dt className="font-desc text-xs text-description">{k}</dt>
            <dd className="mt-0.5 text-base text-title">{v}</dd>
          </div>
        ))}
      </dl>
      <div className="rounded-lg bg-fill-weak p-3.5">
        <div className="mb-2 text-sm font-medium text-title">{t.githubApp.urlsTitle}</div>
        <dl className="flex flex-col gap-2.5" data-testid="github-app-urls">
          <UrlRow label={t.githubApp.webhookUrl} value={s.urls.webhook_url} stale={reg?.webhook_url} />
          <UrlRow label={t.githubApp.setupUrl} value={s.urls.setup_url} stale={reg?.setup_url} />
          <UrlRow label={t.githubApp.callbackUrl} value={s.urls.callback_url} stale={reg?.callback_url} />
        </dl>
      </div>
      <div className="rounded-lg bg-fill-weak p-3.5">
        <div className="mb-2 text-sm font-medium text-title">{t.githubApp.permissionsTitle}</div>
        <PermissionList perms={s.permissions} />
      </div>
      <div className="flex flex-wrap items-center gap-2">
        {s.html_url && (
          <Button size="sm" asChild>
            <a href={s.html_url} target="_blank" rel="noreferrer">
              <GitHubMark className="size-3.5" />
              {t.githubApp.appLink}
              <ExternalLink />
            </a>
          </Button>
        )}
        {s.settings_url && (
          <Button size="sm" variant="ghost" asChild>
            <a href={s.settings_url} target="_blank" rel="noreferrer">
              <Settings2 />
              {t.githubApp.settingsLink}
            </a>
          </Button>
        )}
        {!fromFlags && (
          <Button size="sm" variant="danger-ghost" className="ml-auto" onClick={() => setConfirmDelete(true)} data-testid="github-app-disconnect">
            <Unplug />
            {t.githubApp.disconnect}
          </Button>
        )}
      </div>
      <ConfirmDialog
        open={confirmDelete}
        onOpenChange={setConfirmDelete}
        danger
        title={t.githubApp.disconnectTitle}
        body={t.githubApp.disconnectBody}
        confirmLabel={t.githubApp.disconnect}
        loading={remove.isPending}
        onConfirm={() => remove.mutate()}
      />
    </div>
  )
}

export type GitHubAppReturn = { github_app: 'created' } | { github_app: 'error'; reason?: string }

/** Platform settings → GitHub App. */
export function PlatformGitHubSection({ org, returned }: { org: string; returned?: GitHubAppReturn | null }) {
  const t = useT()
  const status = useQuery(q.githubAppSettings())
  const s = status.data
  const unavailable = status.error instanceof ApiError && status.error.code === 'unavailable'
  return (
    <Card data-testid="github-app-card">
      <CardHeader
        className={SEC_HEAD}
        title={
          <span className="inline-flex items-center gap-2">
            <GitHubMark className="size-4" />
            {t.githubApp.title}
            {s && (s.source === 'flags' ? <Badge tone="neutral">{t.githubApp.fromFlags}</Badge> : s.configured ? <Badge tone="ok">{t.githubApp.fromUI}</Badge> : <Badge tone="neutral">{t.githubApp.notCreated}</Badge>)}
            {s?.slug && <Mono className="text-xs text-description">{s.slug}</Mono>}
          </span>
        }
        description={t.githubApp.subtitle}
      />
      {returned && (
        <div className="pt-4">
          {returned.github_app === 'created' ? (
            <Callout tone="ok" title={t.githubApp.createdTitle}>
              {t.githubApp.createdBody}
            </Callout>
          ) : (
            <Callout tone="danger" title={t.githubApp.errorTitle}>
              {returnText(t, returned.reason, t.githubApp.errorReasons)}
            </Callout>
          )}
        </div>
      )}
      {status.isPending ? (
        <div className="px-5">
          <SettingsSkeleton embedded />
        </div>
      ) : unavailable ? (
        <div className="p-5">
          <Callout>{t.githubApp.errorReasons.unavailable}</Callout>
        </div>
      ) : status.isError ? (
        <ErrorState className="m-4" error={status.error} onRetry={() => status.refetch()} />
      ) : s!.configured || s!.source === 'flags' ? (
        s!.configured ? (
          <AppDetails s={s!} />
        ) : (
          <div className="p-5">
            <Callout tone="warn" title={<span className="inline-flex items-center gap-1.5"><TriangleAlert className="size-4" />{t.githubApp.fromFlags}</span>}>
              {t.github.flagsBroken}
            </Callout>
          </div>
        )
      ) : (
        <CreateGitHubAppForm org={org} />
      )}
    </Card>
  )
}
