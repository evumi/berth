import * as React from 'react'
import { useGeoText } from '@/i18n/geo'
import { serviceOtelActive } from '@/lib/otel'
import { useOrgVariablesText } from '@/i18n/org-variables'
import { useEdgeOverviewText } from '@/i18n/edge-overview'
import { useCloudComputeText } from '@/i18n/cloud-compute'
import { RouteSkeleton } from './page-skeleton'
import { Link, useNavigate, useParams, useRouter, useRouterState } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { Dialog as D } from 'radix-ui'
import {
  Activity,
  Puzzle,
  Archive,
  Cable,
  ChartColumn,
  ChartNoAxesCombined,
  BookOpen,
  Globe,
  House,
  LayoutDashboard,
  Rocket,
  Terminal,
  UserRound,
  Braces,
  Clock,
  Cloud,
  Database,
  GitBranch,
  GitPullRequest,
  ArrowUpRight,
  HardDrive,
  ListOrdered,
  PanelLeftClose,
  PanelLeftOpen,
  SlidersHorizontal,
  ArrowRight,
  ArrowUpCircle,
  Box,
  Boxes,
  Check,
  ChevronDown,
  ChevronsUpDown,
  RefreshCw,
  CircleHelp,
  Command,
  FolderKanban,
  Files,
  Flag,
  Languages,
  LogOut,
  Menu as MenuIcon,
  Monitor,
  Moon,
  Plus,
  ScrollText,
  BellRing,
  HeartPulse,
  Search,
  Server,
  Settings,
  ShieldCheck,
  Sparkles,
  Sun,
  Users,
  X,
  type LucideIcon,
  Radar,
  Waypoints,
  KeyRound,
} from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { normalizeRole, ownVolumes, type Me, type OrgMembership, type ProjectRole, type Role } from '@/lib/types'
import {
  can,
  canAccessSandboxes,
  canAdminProject,
  canCancelDeployment,
  canDeployEnv,
  canDeployProduction,
  canEditArchitecture,
  canManageAnyMonitorsOrSilences,
  canManageMonitorsOrSilences,
  canOperateSandboxes,
  canQueryDatabase,
  canTriageErrors,
  canWriteEnv,
  effectiveProjectRoleFor,
  shouldQueryReleasePolicy,
} from '@/lib/rbac'
import { capabilityTabs, type CapabilityTab } from '@/lib/capabilities'
import { cn } from '@/lib/utils'
import { commandKeyHint, isCommandShortcut, otherOverlayOpen } from '@/lib/keys'
import { dismissVersion, dismissedVersion, fmtVersion } from '@/lib/updates'
import { setTheme, useTheme, type ThemePref } from '@/lib/theme'
import { SIDEBAR_COLLAPSED_KEY, setSidebarRootAttr } from '@/lib/sidebar'
import { LANG_META, SUPPORTED_LANGS, setLang, useLang, useT, errorText, type Lang } from '@/i18n'
import { Lockup, Logo, PageTitleSlotProvider } from './common'
import { Button } from './ui/button'
import { Kbd, StatusPill } from './ui/badge'
import { Dialog, DialogContent } from './ui/dialog'
import { Field, Input } from './ui/input'
import {
  Menu,
  MenuContent,
  MenuItem,
  MenuLabel,
  MenuRadioGroup,
  MenuRadioItem,
  MenuSeparator,
  MenuTrigger,
} from './ui/menu'
import { Skeleton, toast } from './ui/feedback'
import { useWorkerText } from './worker/text'
import { useDocsText } from '@/i18n/docs'
import { useCliAuthText } from '@/i18n/cli-auth'
import { useReleaseText } from '@/i18n/release'
import { useCIText } from '@/i18n/ci'
import { formatDemoHours, useDemoText } from '@/i18n/demo'
import { ScopeSwitcher, TeamMark } from './scope-switcher'

export function useMe(): Me {
  const { data } = useSuspenseQuery(q.me())
  if (!data) throw new Error('not signed in')
  return data
}

export function useOrgMembership(org: string): OrgMembership | undefined {
  const me = useMe()
  return me.orgs.find((m) => m.org.id === org)
}

export function useOrgFeatureFlags(org: string): readonly string[] {
  return useOrgMembership(org)?.feature_flags ?? []
}

export function useHasOrgFeatureFlag(org: string, key: string): boolean {
  return useOrgFeatureFlags(org).includes(key)
}

export function useOrgRole(org: string): Role {
  return normalizeRole(useOrgMembership(org)?.role)
}

export function useEffectiveProjectRole(org: string, project: string): Role | ProjectRole {
  return effectiveProjectRoleFor(useOrgMembership(org), project)
}

export {
  can,
  canAccessSandboxes,
  canAdminProject,
  canCancelDeployment,
  canDeployEnv,
  canDeployProduction,
  canEditArchitecture,
  canManageAnyMonitorsOrSilences,
  canManageMonitorsOrSilences,
  canOperateSandboxes,
  canQueryDatabase,
  canTriageErrors,
  canWriteEnv,
  effectiveProjectRoleFor,
  shouldQueryReleasePolicy,
}

/** Pages use the available width up to 1600 px; reading sections may constrain further. */
export const containerCls = 'mx-auto w-full max-w-[1600px] min-w-0 px-4 sm:px-6'

function NewOrgDialog({ open, onOpenChange }: { open: boolean; onOpenChange: (v: boolean) => void }) {
  const t = useT()
  const qc = useQueryClient()
  const navigate = useNavigate()
  const [name, setName] = React.useState('')
  const [slug, setSlug] = React.useState('')
  const m = useMutation({
    mutationFn: () => api.createOrg(name.trim(), slug.trim()),
    onSuccess: async (org) => {
      // ensureQueryData in route guards returns stale data, so load the new session now.
      await qc.fetchQuery({ ...q.me(), staleTime: 0 })
      onOpenChange(false)
      setName('')
      setSlug('')
      navigate({ to: '/o/$org', params: { org: org.id } })
    },
  })
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        title={t.nav.newOrg}
        footer={
          <>
            <Button onClick={() => onOpenChange(false)}>{t.common.cancel}</Button>
            <Button variant="primary" form="new-org" type="submit" loading={m.isPending} disabled={!name.trim()}>
              {t.common.create}
            </Button>
          </>
        }
      >
        <form
          id="new-org"
          onSubmit={(e) => {
            e.preventDefault()
            if (name.trim()) m.mutate()
          }}
        >
          <Field label={t.nav.newOrgName} htmlFor="org-name" error={m.error ? errorText(t, m.error) : undefined}>
            <Input id="org-name" autoFocus value={name} onChange={(e) => setName(e.target.value)} />
          </Field>
          <Field label={t.nav.newOrgSlug} htmlFor="org-slug" hint={t.nav.newOrgSlugHint} className="mt-4">
            <Input id="org-slug" value={slug} minLength={5} maxLength={8} pattern="[a-z0-9]{5,8}" autoCapitalize="none" spellCheck={false} onChange={(e) => setSlug(e.target.value.toLowerCase())} />
          </Field>
        </form>
      </DialogContent>
    </Dialog>
  )
}

// ---------- Sidebar scope switchers ----------

function SidebarScopeSwitcher({ org, project, service, compact }: { org: string; project?: string; service?: string; compact: boolean }) {
  const me = useMe()
  const [creating, setCreating] = React.useState(false)
  return <>
    <ScopeSwitcher org={org} project={project} service={service} compact={compact} orgs={me.orgs} onCreateOrg={me.demo_user ? undefined : () => setCreating(true)} />
    {!me.demo_user && <NewOrgDialog open={creating} onOpenChange={setCreating} />}
  </>
}

function DemoBanner({ org }: { org: string }) {
  const me = useMe()
  const lang = useLang()
  const d = useDemoText()
  if (!me.demo_mode || !me.demo_org_id || me.demo_org_id !== org) return null
  const hours = formatDemoHours(lang, me.demo_ttl_seconds ?? 14400)
  return (
    <div
      role="status"
      data-testid="demo-banner"
      className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-info-border bg-info-bg px-3.5 py-2 font-desc text-sm text-info-fg"
    >
      <div className="flex min-w-0 items-center gap-2">
        <Sparkles aria-hidden className="size-4 shrink-0" />
        <span className="font-medium">{d.bannerTitle}</span>
        <span className="text-info-fg/90">{d.bannerBody(hours)}</span>
      </div>
      {me.platform_admin && (
        <Link
          to="/o/$org/settings/platform"
          params={{ org }}
          search={{ section: 'demo' }}
          className="shrink-0 font-medium underline underline-offset-2 hover:opacity-80"
        >
          {d.bannerManage}
        </Link>
      )}
    </div>
  )
}

/** The scope the current URL is in: team, project, or service (whose project comes from the cache). */
function useScope(org: string) {
  const params = useParams({ strict: false }) as { project?: string; service?: string }
  const pathname = useRouterState({ select: (s) => s.location.pathname })
  const pathProject = /^\/o\/[^/]+\/projects\/([^/]+)/.exec(pathname)?.[1]
  const pathService = /^\/o\/[^/]+\/services\/([^/]+)/.exec(pathname)?.[1]
  const service = params.service ?? pathService
  const svc = useQuery({ ...q.service(org, service ?? ''), enabled: !!service })
  const project = params.project ?? pathProject ?? svc.data?.project_id
  return { project, service }
}

const themeIcon: Record<ThemePref, LucideIcon> = { light: Sun, dark: Moon, system: Monitor }
const ctlCls =
  'grid size-8 shrink-0 place-items-center rounded-full border border-border-light bg-surface text-subtitle shadow-xs transition-colors hover:bg-fill-weak hover:text-title [&_svg]:size-4'

export function ThemeToggle({ className }: { className?: string }) {
  const t = useT()
  const theme = useTheme()
  const ThemeIcon = themeIcon[theme]
  return (
    <button
      type="button"
      aria-label={t.common.theme}
      title={`${t.common.theme}: ${theme === 'light' ? t.common.themeLight : theme === 'dark' ? t.common.themeDark : t.common.themeSystem}`}
      onClick={() => setTheme(theme === 'dark' ? 'light' : theme === 'light' ? 'system' : 'dark')}
      className={cn(ctlCls, className)}
    >
      <ThemeIcon strokeWidth={1.8} />
    </button>
  )
}

export function LangToggle({ className }: { className?: string }) {
  const t = useT()
  const lang = useLang()
  return (
    <Menu>
      <MenuTrigger asChild>
        <button
          type="button"
          aria-label={t.common.languageLabel}
          title={`${t.common.languageLabel}: ${LANG_META[lang].label}`}
          className={cn(ctlCls, className)}
        >
          <Languages strokeWidth={1.8} />
        </button>
      </MenuTrigger>
      <MenuContent align="end" className="min-w-40">
        <MenuRadioGroup value={lang} onValueChange={(v) => setLang(v as Lang)}>
          {SUPPORTED_LANGS.map((l) => (
            <MenuRadioItem key={l} value={l}>
              {LANG_META[l].label}
            </MenuRadioItem>
          ))}
        </MenuRadioGroup>
      </MenuContent>
    </Menu>
  )
}

function Avatar({ name, className }: { name: string; className?: string }) {
  return (
    <span
      className={cn(
        'grid size-8 shrink-0 place-items-center rounded-full bg-[linear-gradient(135deg,var(--fill-weak),var(--fill-strong))] text-sm font-medium text-title shadow-[0_0_0_1px_var(--border-light)]',
        className,
      )}
      aria-hidden
    >
      {name.slice(0, 1).toUpperCase()}
    </span>
  )
}

function useLogout() {
  const qc = useQueryClient()
  const navigate = useNavigate()
  return useMutation({
    mutationFn: api.logout,
    onSettled: () => {
      qc.clear()
      navigate({ to: '/login' })
    },
  })
}

function ThemeRadios() {
  const t = useT()
  const theme = useTheme()
  return (
    <MenuRadioGroup value={theme} onValueChange={(v) => setTheme(v as ThemePref)}>
      <MenuRadioItem value="light">
        <Sun />
        {t.common.themeLight}
      </MenuRadioItem>
      <MenuRadioItem value="dark">
        <Moon />
        {t.common.themeDark}
      </MenuRadioItem>
      <MenuRadioItem value="system">
        <Monitor />
        {t.common.themeSystem}
      </MenuRadioItem>
    </MenuRadioGroup>
  )
}

function UserMenu() {
  const t = useT()
  const c = useCliAuthText()
  const docsText = useDocsText()
  const me = useMe()
  const { org } = useParams({ strict: false }) as { org?: string }
  const logout = useLogout()
  return (
    <Menu>
      <MenuTrigger asChild>
        <button
          className="shrink-0 rounded-full transition-opacity hover:opacity-85"
          aria-label={`${t.nav.account}: ${me.user.email}`}
        >
          <Avatar name={me.user.name} />
        </button>
      </MenuTrigger>
      <MenuContent align="end" className="w-64">
        <div className="flex items-center gap-2.5 px-2 pb-2 pt-1.5">
          <Avatar name={me.user.name} className="size-9" />
          <div className="min-w-0">
            <div className="truncate text-base font-medium text-title">{me.user.name}</div>
            <div className="truncate font-mono text-xs text-description">{me.user.email}</div>
          </div>
        </div>
        <MenuSeparator />
        {org && !me.demo_user && (
          <MenuItem asChild>
            <Link to="/o/$org/account" params={{ org }}>
              <UserRound />
              {c.accountSettings}
            </Link>
          </MenuItem>
        )}
        <MenuItem asChild>
          <Link to="/docs"><BookOpen />{docsText.docs}</Link>
        </MenuItem>
        <MenuItem asChild>
          <Link to="/"><House />{docsText.home}</Link>
        </MenuItem>
        <MenuSeparator />
        <MenuLabel>{t.common.theme}</MenuLabel>
        <ThemeRadios />
        <MenuSeparator />
        <MenuItem onSelect={() => logout.mutate()}>
          <LogOut />
          {t.auth.logout}
        </MenuItem>
      </MenuContent>
    </Menu>
  )
}

/** "⌘K" on Apple devices, "Ctrl K" elsewhere. */
export function useCommandKeyHint() {
  return React.useMemo(() => commandKeyHint(), [])
}

function HelpMenu({ onCommand }: { onCommand: () => void }) {
  const t = useT()
  const lang = useLang()
  const keyHint = useCommandKeyHint()
  return (
    <Menu>
      <MenuTrigger asChild>
        <button type="button" className={ctlCls} aria-label={t.nav.help} title={t.nav.help}>
          <CircleHelp strokeWidth={1.8} />
        </button>
      </MenuTrigger>
      <MenuContent align="end" className="w-60">
        <MenuItem onSelect={onCommand}>
          <Command />
          <span className="flex-1">{t.nav.commandMenu}</span>
          <Kbd>{keyHint}</Kbd>
        </MenuItem>
        <MenuSeparator />
        <MenuLabel>{t.nav.language}</MenuLabel>
        <MenuRadioGroup value={lang} onValueChange={(v) => setLang(v as Lang)}>
          {SUPPORTED_LANGS.map((l) => (
            <MenuRadioItem key={l} value={l}>
              {LANG_META[l].label}
            </MenuRadioItem>
          ))}
        </MenuRadioGroup>
      </MenuContent>
    </Menu>
  )
}

// ---------- Command menu (⌘K): jump to a page or project, switch theme and language ----------

interface Cmd {
  id: string
  group: string
  label: string
  hint?: string
  icon: LucideIcon
  run: () => void
}

function CommandMenu({ org, open, onOpenChange }: { org: string; open: boolean; onOpenChange: (v: boolean) => void }) {
  const t = useT()
  const lang = useLang()
  const navigate = useNavigate()
  const { data: projects } = useQuery({ ...q.projects(org), enabled: open })
  const [query, setQuery] = React.useState('')
  const [active, setActive] = React.useState(0)
  // Settings children live in the sidebar disclosure; list only their parent page here.
  const pages = useOrgTabs(org).filter((page) => !page.nested)
  const go = (to: string, params: Record<string, string>) => () => navigate({ to, params })
  const all: Cmd[] = [
    ...pages.map((p) => ({ id: 'p' + p.to, group: t.nav.commandPages, label: p.label, icon: p.icon, run: go(p.to, { org }) })),
    ...(projects?.items ?? []).map((p) => ({
      id: 'r' + p.id,
      group: t.nav.commandProjects,
      label: p.name,
      icon: FolderKanban,
      run: go('/o/$org/projects/$project', { org, project: p.id }),
    })),
    { id: 'th-l', group: t.nav.commandPrefs, label: `${t.common.theme}: ${t.common.themeLight}`, icon: Sun, run: () => setTheme('light') },
    { id: 'th-d', group: t.nav.commandPrefs, label: `${t.common.theme}: ${t.common.themeDark}`, icon: Moon, run: () => setTheme('dark') },
    { id: 'th-s', group: t.nav.commandPrefs, label: `${t.common.theme}: ${t.common.themeSystem}`, icon: Monitor, run: () => setTheme('system') },
    ...SUPPORTED_LANGS.map((l) => ({
      id: `lang-${l}`,
      group: t.nav.commandPrefs,
      label: `${t.nav.language}: ${LANG_META[l].label}`,
      hint: l === lang ? '✓' : undefined,
      icon: Languages,
      run: () => setLang(l),
    })),
  ]
  const needle = query.trim().toLowerCase()
  const shown = needle ? all.filter((c) => c.label.toLowerCase().includes(needle) || c.group.toLowerCase().includes(needle)) : all
  React.useEffect(() => setActive(0), [query, open])
  const optionId = (c: Cmd) => `cmd-${c.id.replace(/[^A-Za-z0-9_-]/g, '-')}`
  const activeId = shown[active] ? optionId(shown[active]!) : undefined
  // Keyboard selection keeps the active option in view (the list scrolls on its own).
  React.useEffect(() => {
    if (activeId) document.getElementById(activeId)?.scrollIntoView({ block: 'nearest' })
  }, [activeId])
  const pick = (c: Cmd | undefined) => {
    if (!c) return
    onOpenChange(false)
    setQuery('')
    c.run()
  }
  let lastGroup = ''
  return (
    <D.Root open={open} onOpenChange={onOpenChange}>
      <D.Portal>
        <D.Overlay className="fixed inset-0 z-50 bg-overlay data-[state=open]:animate-fade-in" />
        <D.Content
          onPointerDownOutside={(event) => event.preventDefault()}
          onInteractOutside={(event) => event.preventDefault()}
          className="fixed left-1/2 top-[12vh] z-50 flex max-h-[70vh] w-[calc(100vw-2rem)] max-w-[560px] -translate-x-1/2 flex-col overflow-hidden rounded-lg bg-surface shadow-modal outline-none ring-[0.5px] ring-border data-[state=open]:animate-pop-in"
          aria-describedby={undefined}
          data-command-menu=""
        >
          <D.Title className="sr-only">{t.nav.commandMenu}</D.Title>
          <div className="flex items-center gap-2.5 border-b border-border-light px-4">
            <Search className="size-4 shrink-0 text-helper" />
            <input
              autoFocus
              value={query}
              onChange={(e) => setQuery(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === 'ArrowDown') {
                  e.preventDefault()
                  setActive((a) => Math.min(a + 1, shown.length - 1))
                } else if (e.key === 'ArrowUp') {
                  e.preventDefault()
                  setActive((a) => Math.max(a - 1, 0))
                } else if (e.key === 'Enter') {
                  e.preventDefault()
                  pick(shown[active])
                }
              }}
              placeholder={t.nav.search}
              aria-label={t.nav.searchLabel}
              role="combobox"
              aria-expanded
              aria-controls="cmd-list"
              aria-activedescendant={activeId}
              className="h-12 min-w-0 flex-1 bg-transparent text-md text-title outline-none placeholder:text-helper focus-visible:shadow-none"
            />
            <Kbd>Esc</Kbd>
            <D.Close aria-label={t.common.close} className="grid size-8 shrink-0 place-items-center rounded-full text-subtitle hover:bg-tertiary-hover hover:text-title">
              <X className="size-4" />
            </D.Close>
          </div>
          <div id="cmd-list" role="listbox" className="min-h-0 flex-1 overflow-y-auto p-1.5 scrollbar-thin">
            {shown.length === 0 && <p className="px-3 py-8 text-center font-desc text-base text-description">{t.nav.commandEmpty}</p>}
            {shown.map((c, i) => {
              const head = c.group !== lastGroup
              lastGroup = c.group
              const Icon = c.icon
              return (
                <React.Fragment key={c.id}>
                  {head && <div className="px-2.5 pb-1 pt-2.5 text-xs font-medium text-description">{c.group}</div>}
                  <div
                    id={optionId(c)}
                    role="option"
                    aria-selected={i === active}
                    onMouseMove={() => setActive(i)}
                    onClick={() => pick(c)}
                    className={cn(
                      'flex h-10 cursor-pointer items-center gap-2.5 rounded-md px-2.5 text-base text-body',
                      i === active && 'bg-fill-weak text-title',
                    )}
                  >
                    <Icon className="size-4 shrink-0 text-subtitle" strokeWidth={1.8} />
                    <span className="min-w-0 flex-1 truncate">{c.label}</span>
                    {c.hint && <span className="text-xs text-description">{c.hint}</span>}
                  </div>
                </React.Fragment>
              )
            })}
          </div>
        </D.Content>
      </D.Portal>
    </D.Root>
  )
}

// ---------- Mobile menu: the whole scope path, each level with its siblings ----------

const drawerRowCls = 'flex h-10 min-w-0 items-center gap-2.5 rounded-md px-2 text-base text-body hover:bg-fill-weak'

function DrawerLevel({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <section aria-label={label} className="mt-3">
      <h2 className="px-1 text-xs font-medium text-description">{label}</h2>
      <div className="mt-1 flex max-h-56 flex-col overflow-y-auto scrollbar-thin">{children}</div>
    </section>
  )
}

function DrawerScope({
  org,
  project,
  service,
  onNavigate,
}: {
  org: string
  project?: string
  service?: string
  onNavigate: () => void
}) {
  const t = useT()
  const me = useMe()
  const projects = useQuery({ ...q.projects(org), enabled: !!project })
  const services = useQuery({ ...q.services(org, project ?? ''), enabled: !!project && !!service })
  return (
    <nav aria-label={t.nav.scope}>
      <DrawerLevel label={t.nav.switchOrg}>
        {me.orgs.map((m) => (
          <Link
            key={m.org.id}
            to="/o/$org"
            params={{ org: m.org.id }}
            onClick={onNavigate}
            aria-current={m.org.id === org ? 'page' : undefined}
            className={drawerRowCls}
          >
            <TeamMark name={m.org.name} className="size-5 rounded-[5px] text-[10px]" />
            <span className="min-w-0 flex-1 truncate">{m.org.name}</span>
            {m.org.id === org && <Check className="size-4 text-title" />}
          </Link>
        ))}
      </DrawerLevel>
      {project && (
        <DrawerLevel label={t.nav.switchProject}>
          {(projects.data?.items ?? []).map((p) => (
            <Link
              key={p.id}
              to="/o/$org/projects/$project"
              params={{ org, project: p.id }}
              onClick={onNavigate}
              aria-current={p.id === project ? 'page' : undefined}
              className={drawerRowCls}
            >
              <FolderKanban className="size-4 shrink-0 text-description" strokeWidth={1.8} />
              <span className="min-w-0 flex-1 truncate">{p.name}</span>
              {p.id === project && <Check className="size-4 text-title" />}
            </Link>
          ))}
        </DrawerLevel>
      )}
      {project && service && (
        <DrawerLevel label={t.nav.switchService}>
          {(services.data?.items ?? []).map((s) => (
            <Link
              key={s.id}
              to="/o/$org/services/$service"
              params={{ org, service: s.id }}
              onClick={onNavigate}
              aria-current={s.id === service ? 'page' : undefined}
              className={cn(drawerRowCls, 'font-mono text-sm')}
            >
              <span className="min-w-0 flex-1 truncate">{s.name}</span>
              {s.id === service && <Check className="size-4 text-title" />}
            </Link>
          ))}
        </DrawerLevel>
      )}
    </nav>
  )
}

// ---------- Scope tabs (sticky under the header) ----------

interface TabItem {
  to: string
  label: string
  icon: LucideIcon
  exact?: boolean
  nested?: boolean
  heading?: boolean
  match?: string[]
  search?: Record<string, string>
  hash?: string
  /** Shown with an orange dot: things that need a look. */
  warn?: number
  /** A plain dot without a count (an update is available). */
  dot?: string
}

function useOrgTabs(org: string): TabItem[] {
  const t = useT(), geo = useGeoText(), edge = useEdgeOverviewText(), orgVars = useOrgVariablesText(), rel = useReleaseText(), ci = useCIText(), cloud = useCloudComputeText()
  const me = useMe()
  const membership = useOrgMembership(org)
  const role = normalizeRole(membership?.role)
  // Deployments waiting for approval: an orange count on Release controls, like firing alerts.
  const waiting = useQuery({ ...q.pendingApprovals(org), enabled: role !== 'viewer', retry: false, refetchInterval: 60_000 })
  const nodes = useQuery({ ...q.nodes(), enabled: me.platform_admin })
  const nodeWarn = (nodes.data?.items ?? []).filter((n) => n.status !== 'online' || (n.warnings?.length ?? 0) > 0).length
  const items: TabItem[] = [{ to: '/o/$org', label: t.nav.projects, icon: FolderKanban, exact: true }]
  if (canAccessSandboxes(membership)) items.push({ to: '/o/$org/sandboxes', label: t.nav.sandboxes, icon: Box })
  const updates = useQuery({ ...q.updates(), enabled: me.platform_admin })
  // Firing alerts get the same orange count as nodes that need a look.
  const firing = useQuery({
    queryKey: [...qk.alertIncidents(org, 'firing'), 'nav'],
    queryFn: () => api.alertIncidents(org, { state: 'firing', limit: 200 }),
    refetchInterval: 60_000,
    retry: false,
  })
  if (me.platform_admin) items.push({ to: '/o/$org/nodes', label: t.nav.nodes, icon: Server, warn: nodeWarn })
  if (me.platform_admin)
    items.push({ to: '/o/$org/updates', label: t.nav.updates, icon: ArrowUpCircle, dot: updates.data?.available ? t.nav.updateAvailable : undefined })
  items.push({ to: '/o/$org/members', label: t.nav.members, icon: Users })
  items.push({ to: '/o/$org/alerts', label: t.nav.alerts, icon: BellRing, warn: firing.data?.items.length || undefined })
  items.push({ to: '/o/$org/uptime', label: t.nav.uptime, icon: HeartPulse })
  if (role === 'owner') items.push({ to: '/o/$org/audit', label: t.nav.audit, icon: ScrollText })
  if (me.platform_admin) items.push({ to: '/o/$org/plugins', label: geo.plugins, icon: Puzzle })
  if (me.platform_admin) items.push({ to: '/o/$org/edge', label: edge.title, icon: Radar })
  items.push({ to: '/o/$org/settings', label: t.nav.settings, icon: Settings, heading: true })
  items.push(
      { to: '/o/$org/settings', label: t.orgSettings.tabs.general, icon: SlidersHorizontal, exact: true, nested: true },

      { to: '/o/$org/settings/git', label: t.github.settingsTitle, icon: GitPullRequest, nested: true },
      { to: '/o/$org/settings/variables', label: orgVars.nav, icon: KeyRound, nested: true },
      { to: '/o/$org/settings/notifications', label: t.orgSettings.tabs.notifications, icon: Monitor, nested: true },
      { to: '/o/$org/settings/backups', label: t.orgSettings.tabs.backups, icon: Archive, nested: true },
      { to: '/o/$org/settings/analytics', label: t.orgSettings.tabs.analytics, icon: ChartColumn, nested: true },
    )
  // GET /orgs/{org}/https needs member, not viewer (docs/API.md "Organization HTTPS certificates").
  if (role !== 'viewer') items.push({ to: '/o/$org/settings/https', label: t.orgSettings.tabs.https, icon: ShieldCheck, nested: true })
  // GET /orgs/{org}/log-drains needs member; only owners change drains.
  if (role !== 'viewer') items.push({ to: '/o/$org/settings/log-drains', label: t.logDrains.title, icon: Waypoints, nested: true })
  if (role !== 'viewer') items.push({ to: '/o/$org/settings/release', label: rel.nav, icon: ShieldCheck, nested: true, warn: waiting.data?.items.length || undefined })
  if (role === 'owner') items.push({ to: '/o/$org/settings/machine-tokens', label: ci.tokens.nav, icon: KeyRound, nested: true })
  if (role === 'owner') items.push({ to: '/o/$org/settings/registry-credentials', label: t.remoteBuild.registries, icon: SlidersHorizontal, nested: true })
  if (me.platform_admin) items.push(
    { to: '/o/$org/settings/platform', label: t.orgSettings.tabs.platform, icon: Globe, nested: true },
    { to: '/o/$org/settings/cloud', label: cloud.nav, icon: Cloud, nested: true },
    { to: '/o/$org/settings/system', label: t.orgSettings.tabs.system, icon: Settings, nested: true },
  )
  return items
}

function OrgTabs({ org }: { org: string }) {
  const items = useOrgTabs(org)
  return <TabLinks org={org} items={items} />
}

export function scopeTabCls(active: boolean) {
  return cn(
    'scope-link flex min-h-10 min-w-0 items-center gap-3 rounded-lg px-3 py-2 text-base text-description transition-colors hover:bg-fill-weak hover:text-title',
    active && 'bg-fill font-medium text-title',
  )
}

function TabLinks({ org, items }: { org: string; items: TabItem[] }) {
  const path = useRouterState({ select: (s) => s.location.pathname })
  const inSettings = path === `/o/${org}/settings` || path.startsWith(`/o/${org}/settings/`)
  const renderLink = (it: TabItem) => {
        const href = it.to.replace('$org', org)
        const active = !it.heading && (it.exact ? path === href || path === href + '/' : path.startsWith(href))
        return (
          <Link
            key={it.to + it.label + (it.hash ?? '') + JSON.stringify(it.search ?? {})}
            to={it.to}
            params={{ org }}
            search={it.search}
            hash={it.hash}
            activeOptions={{ exact: it.exact, includeSearch: false }}
            activeProps={{ className: '', 'aria-current': active ? 'page' : false }}
            aria-current={active ? 'page' : false}
            className={scopeTabCls(active)}
            title={it.label}
            aria-label={it.label}
          >
            <it.icon className="size-4 shrink-0" strokeWidth={1.7} />
            <span className="scope-label inline-flex min-w-0 items-center gap-1.5">
              <span className="min-w-0 truncate">{it.label}</span>
              {!!it.warn && (
                <span className="inline-flex shrink-0 items-center gap-1 text-xs tabular-nums text-description">
                  <span className="size-1.5 rounded-full bg-warning" aria-hidden />
                  {it.warn}
                </span>
              )}
              {it.dot && (
                <span className="size-1.5 shrink-0 rounded-full bg-info" role="img" aria-label={it.dot} title={it.dot} />
              )}
            </span>
          </Link>
        )
  }
  return <>{items.filter((it) => !it.nested).map((it) => it.heading ? (
    <SettingsNavGroup key={org + it.to} label={it.label} active={inSettings}>
      {items.filter((child) => child.nested).map(renderLink)}
    </SettingsNavGroup>
  ) : renderLink(it))}</>
}

function SettingsNavGroup({ label, active, children }: { label: string; active: boolean; children: React.ReactNode }) {
  const [expanded, setExpanded] = React.useState(active)
  const submenuID = React.useId()
  React.useEffect(() => { if (active) setExpanded(true) }, [active])
  return <div className="min-w-0">
    <button type="button" className={cn(scopeTabCls(false), 'w-full text-left')} title={label} aria-label={label} aria-expanded={expanded} aria-controls={submenuID} onClick={() => setExpanded((value) => !value)}>
      <Settings className="size-4 shrink-0" strokeWidth={1.7} />
      <span className="scope-label min-w-0 flex-1 truncate">{label}</span>
      <ChevronDown className={cn('scope-label settings-chevron size-3.5 shrink-0', expanded && 'rotate-180')} />
    </button>
    <div id={submenuID} className="settings-submenu" data-expanded={expanded} inert={!expanded}>
      <div className="min-h-0 overflow-hidden"><div className="settings-submenu-links">{children}</div></div>
    </div>
  </div>
}

const PROJECT_SETTINGS_SECTIONS = [
  { path: '', key: 'general', icon: SlidersHorizontal },
  { path: '/members', key: 'members', icon: Users },
  { path: '/https', key: 'https', icon: Globe },
  { path: '/previews', key: 'previews', icon: GitPullRequest },
  { path: '/config', key: 'config', icon: Braces },
  { path: '/capabilities', key: 'capabilities', icon: Boxes },
  { path: '/api-tokens', key: 'apiTokens', icon: Cable },
  { path: '/extensions', key: 'extensions', icon: Braces },
  { path: '/release', key: 'release', icon: ShieldCheck },
  { path: '/advanced', key: 'advanced', icon: Settings },
] as const

export type ProjectTab = 'services' | 'previews' | 'config' | 'flags' | CapabilityTab | 'settings'

/**
 * Which project tab the URL shows: a sub-path (`/config`, `/flags`, `/cron`, `/kv`, `/queues`, `/settings/...`),
 * Previews (`#previews` on the project page), else Services.
 */
export function projectTabFor(loc: { pathname: string; hash: string }, href: string): ProjectTab | undefined {
  const path = loc.pathname.replace(/\/+$/, '')
  if (path === href + '/settings' || path.startsWith(href + '/settings/')) return 'settings'
  for (const sub of ['config', 'flags', 'cron', 'kv', 'queues', 'storage', 'd2', 'analytics', 'otel'] as const) if (path === `${href}/${sub}`) return sub
  if (path !== href) return undefined
  if (loc.hash.replace(/^#/, '') === 'previews') return 'previews'
  return 'services'
}

const PROJECT_TAB_PATHS = {
  config: '/o/$org/projects/$project/config',
  flags: '/o/$org/projects/$project/flags',
  cron: '/o/$org/projects/$project/cron',
  kv: '/o/$org/projects/$project/kv',
  queues: '/o/$org/projects/$project/queues',
  storage: '/o/$org/projects/$project/storage',
  d2: '/o/$org/projects/$project/d2',
  analytics: '/o/$org/projects/$project/analytics',
  otel: '/o/$org/projects/$project/otel',
  settings: '/o/$org/projects/$project/settings',
} as const

function ProjectTabs({ org, project }: { org: string; project: string }) {
  const t = useT()
  const loc = useRouterState({ select: (s) => ({ pathname: s.location.pathname, hash: s.location.hash }) })
  const tab = projectTabFor(loc, `/o/${org}/projects/${project}`)
  const router = useRouter()
  const navigate = useNavigate()
  // A panel without the capabilities endpoint (or a failed fetch) just shows no capability tabs.
  const caps = useQuery(q.capabilities(org, project))
  const items: { key: ProjectTab; label: string; hash?: string }[] = [
    { key: 'services', label: t.nav.services },
    { key: 'previews', label: t.nav.previews, hash: 'previews' },
    { key: 'config', label: t.nav.config },
    { key: 'flags', label: t.nav.flags },
    ...capabilityTabs(caps.data).map((k) => ({ key: k, label: t.nav[k] })),
    { key: 'settings', label: t.nav.settings },
  ]
  return (
    <>
      {items.map((it) => {
        if (it.key === 'settings') return <SettingsNavGroup key={`${org}/${project}/settings`} label={it.label} active={tab === 'settings'}>
          {PROJECT_SETTINGS_SECTIONS.map((section) => {
            const href = `/o/${org}/projects/${project}/settings${section.path}`
            const currentPath = loc.pathname.replace(/\/+$/, '')
            const active = currentPath === href || (!!section.path && currentPath.startsWith(href + '/'))
            return <Link key={section.key} to={`/o/$org/projects/$project/settings${section.path}` as const} params={{ org, project }} activeOptions={{ exact: !section.path }} activeProps={{ className: '' }} aria-current={active ? 'page' : undefined} className={scopeTabCls(active)} title={t.projectSettings.nav[section.key]}>
              <section.icon className="size-4 shrink-0" strokeWidth={1.7} /><span className="scope-label min-w-0 truncate">{t.projectSettings.nav[section.key]}</span>
            </Link>
          })}
        </SettingsNavGroup>
        const Icon = { services: Boxes, previews: GitPullRequest, config: SlidersHorizontal, flags: Flag, cron: Clock, kv: Database, queues: ListOrdered, storage: HardDrive, d2: Database, analytics: ChartColumn, otel: Activity, settings: Settings }[it.key]
        const opts =
          it.key === 'services' || it.key === 'previews'
            ? ({ to: '/o/$org/projects/$project', params: { org, project }, hash: it.hash, search: {} } as const)
            : ({ to: PROJECT_TAB_PATHS[it.key], params: { org, project }, search: {} } as const)
        // A plain anchor: the router's Link marks Services and Previews both current, since they share one path.
        const preload = () => { void router.preloadRoute(opts) }
        return (
          <a
            key={it.key}
            href={router.buildLocation(opts).href}
            onMouseEnter={preload}
            onFocus={preload}
            onClick={(e) => {
              if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return
              e.preventDefault()
              void navigate(opts)
            }}
            aria-current={tab === it.key ? 'page' : undefined}
            className={scopeTabCls(tab === it.key)}
            title={it.label}
            aria-label={it.label}
          >
            <Icon className="size-4 shrink-0" strokeWidth={1.7} />
            <span className="scope-label truncate">{it.label}</span>
          </a>
        )
      })}
    </>
  )
}

const TAB_ICONS = { overview: LayoutDashboard, deployments: Rocket, files: Files, logs: ScrollText, functions: Braces, terminal: Terminal, connection: Cable, data: Database, variables: SlidersHorizontal, domains: Globe, backups: Archive, metrics: ChartNoAxesCombined, analytics: ChartColumn, otel: Activity, settings: Settings }

const ALL_TABS = [
  { to: '/o/$org/services/$service', key: 'overview', exact: true },
  { to: '/o/$org/services/$service/deployments', key: 'deployments' },
  { to: '/o/$org/services/$service/files', key: 'files' },
  { to: '/o/$org/services/$service/analytics', key: 'analytics', app: true },
  { to: '/o/$org/services/$service/otel', key: 'otel', app: true },
  { to: '/o/$org/services/$service/logs', key: 'logs' },
  { to: '/o/$org/projects/$project/functions', key: 'functions', worker: true },
  // Viewers never get a terminal; members see the tab and why it may be off for them.
  { to: '/o/$org/services/$service/terminal', key: 'terminal', member: true },
  { to: '/o/$org/services/$service/connection', key: 'connection', db: true },
  { to: '/o/$org/services/$service/data', key: 'data', db: true, member: true },
  { to: '/o/$org/services/$service/variables', key: 'variables' },
  { to: '/o/$org/services/$service/domains', key: 'domains', app: true },
  { to: '/o/$org/services/$service/backups', key: 'backups', backupable: true },
  { to: '/o/$org/services/$service/metrics', key: 'metrics' },
  { to: '/o/$org/services/$service/settings', key: 'settings' },
] as const

// Navigation belongs to the shell: a portal owned by a suspended route is hidden too.
function ServiceTabs({ org, service }: { org: string; service: string }) {
  const t = useT()
  const w = useWorkerText()
  const me = useMe()
  const serviceQuery = useQuery(q.service(org, service))
  const svc = serviceQuery.data
  const effRole = useEffectiveProjectRole(org, svc?.project_id ?? '')
  const path = useRouterState({ select: (s) => s.location.pathname })
  const env = useRouterState({ select: (s) => (s.location.search as { env?: string }).env })
  const envSearch = env ? { env } : {}
  const isDb = svc?.source.type === 'database'
  const isStatic = svc?.kind === 'static'
  const edgeAvailable = !isDb && Boolean(svc?.public) && svc?.kind !== 'grpc' && svc?.kind !== 'background'
  const caps = useQuery({ ...q.capabilities(org, svc?.project_id ?? ''), enabled: !!svc && !isDb && !!me.otel_plugin_enabled })
  const tracked = useQuery({
    queryKey: qk.analyticsTracked(org, serviceQuery.data?.project_id ?? ''),
    queryFn: () => api.analyticsTracked(org, serviceQuery.data?.project_id ?? '').then((l) => l.items),
    enabled: !!svc && !isDb && !edgeAvailable,
  })
  const analyticsTracked = !!tracked.data?.some((s) => s.service_id === service)
  const analyticsVisible = isStatic || edgeAvailable || analyticsTracked
  const router = useRouter()
  const isWorker = svc?.source.type === 'worker'
  const otelActive = svc ? serviceOtelActive(svc, me.otel_plugin_enabled, caps.data?.otel?.enabled) : false
  const hasVolumes = !!svc && ownVolumes(svc).length > 0 && !svc.owner_service_id
  const isBackupable = !!isDb || hasVolumes
  const tabAllowed = React.useCallback((tab: (typeof ALL_TABS)[number]) => {
    if (isStatic) {
      const git = svc.source.type === 'git' && !!svc.source.repo_url
      if (tab.key === 'variables' && !git) return false
      if (!['overview', 'deployments', 'files', 'logs', 'domains', 'analytics', 'variables', 'settings'].includes(tab.key)) return false
    } else if (tab.key === 'files') return false
    if (!('member' in tab)) return true
    if (tab.key === 'data') return canQueryDatabase(effRole, 'production', false)
    if (tab.key === 'terminal') return canEditArchitecture(effRole) || normalizeRole(effRole) === 'qa'
    return canEditArchitecture(effRole)
  }, [effRole, isStatic, svc?.source.repo_url, svc?.source.type])
  // Warm sibling service tab JS chunks during idle time so switching tabs on high-RTT links
  // never stalls waiting for uncached route modules (child tabs have no blocking loaders).
  React.useEffect(() => {
    if (!svc) return
    const visible = ALL_TABS.filter((tab) =>
      tab.key !== 'functions' &&
      (isDb ? !('app' in tab) : !('db' in tab)) &&
      (!('backupable' in tab) || isBackupable) &&
      (!('worker' in tab) || isWorker) &&
      tabAllowed(tab) &&
      (tab.key !== 'analytics' || analyticsVisible) &&
      (tab.key !== 'otel' || otelActive),
    )
    const run = () => {
      for (const tab of visible) {
        if (tab.key === 'otel') continue
        void router.preloadRoute({ to: tab.to, params: { org, service }, search: envSearch }).catch(() => {})
      }
    }
    const ric = (window as unknown as { requestIdleCallback?: (cb: () => void, opts?: { timeout: number }) => number }).requestIdleCallback
    const cic = (window as unknown as { cancelIdleCallback?: (id: number) => void }).cancelIdleCallback
    if (ric) {
      const id = ric(run, { timeout: 1500 })
      return () => cic?.(id)
    }
    const id = window.setTimeout(run, 600)
    return () => window.clearTimeout(id)
  }, [svc?.id, org, service, isDb, isBackupable, isWorker, tabAllowed, analyticsVisible, otelActive, router])
  if (serviceQuery.isError) return <div role="alert" className="flex min-w-0 flex-col gap-2 px-2 py-3"><p className="scope-label break-words text-xs text-description">{errorText(t, serviceQuery.error)}</p><Button size="sm" variant="ghost" onClick={() => serviceQuery.refetch()} aria-label={t.common.retry}><RefreshCw className="size-4 shrink-0" /><span className="scope-label">{t.common.retry}</span></Button></div>
  if (!svc) return <div aria-busy="true" className="space-y-3 px-3 py-2">{[0, 1, 2].map((item) => <Skeleton key={item} className="h-5 w-full" />)}</div>
  return (
    <nav aria-label={svc.name} className="flex min-w-0 flex-col gap-1">
      {ALL_TABS.filter((tab) => (isDb ? !('app' in tab) : !('db' in tab)) && (!('backupable' in tab) || isBackupable) && (!('worker' in tab) || isWorker) && tabAllowed(tab) && (tab.key !== 'analytics' || analyticsVisible) && (tab.key !== 'otel' || otelActive)).map((tab) => {
        const Icon = TAB_ICONS[tab.key]
        if (tab.key === 'functions') {
          const active = path.replace(/\/+$/, '') === `/o/${org}/projects/${svc.project_id}/functions`
          return (
            <Link key={tab.key} to={tab.to} params={{ org, project: svc.project_id }} activeProps={{ className: '' }} aria-current={active ? 'page' : undefined} className={scopeTabCls(active)} title={w.title} aria-label={w.title}>
              <Icon className="size-4 shrink-0" /><span className="scope-label truncate">{w.title}</span>
            </Link>
          )
        }
        const href = tab.to.replace('$org', org).replace('$service', service)
        const active = 'exact' in tab ? path === href || path === href + '/' : path.startsWith(href)
        return (
          <Link
            key={tab.key}
            to={tab.to}
            params={{ org, service }}
            search={envSearch}
            activeOptions={{ exact: 'exact' in tab, includeSearch: false }}
            activeProps={{ className: '' }}
            aria-current={active ? 'page' : undefined}
            className={scopeTabCls(active)}
            title={t.service.tabs[tab.key]}
            aria-label={t.service.tabs[tab.key]}
          >
            <Icon className="size-4 shrink-0" strokeWidth={1.7} /><span className="scope-label truncate">{t.service.tabs[tab.key]}</span>
          </Link>
        )
      })}
    </nav>
  )
}

/** One breadcrumb switcher: the name links to the scope, the chevron opens a list of siblings. */
function CrumbSwitcher({ link, label, menuLabel, children, current }: {
  link: React.ReactElement; label: string; menuLabel: string; children: React.ReactNode; current?: boolean
}) {
  return (
    <span className={cn('flex min-w-0 items-center', current ? 'shrink' : 'shrink-[2]')}>
      <span className="min-w-0 truncate rounded-full px-1.5 py-1 text-base font-medium text-title transition-colors hover:bg-fill-weak [&>a]:min-w-0">{link}</span>
      <Menu>
        <MenuTrigger asChild>
          <button type="button" aria-label={`${menuLabel}: ${label}`} className="grid h-7 w-5 shrink-0 place-items-center rounded-full text-helper transition-colors hover:bg-fill-weak hover:text-title data-[state=open]:bg-fill-weak">
            <ChevronsUpDown className="size-3.5" />
          </button>
        </MenuTrigger>
        <MenuContent className="max-h-[60vh] w-64 overflow-y-auto">{children}</MenuContent>
      </Menu>
    </span>
  )
}

function ProjectCrumb({ org, project }: { org: string; project: string }) {
  const t = useT()
  const navigate = useNavigate()
  const { data: p } = useQuery(q.project(org, project))
  const { data: list } = useQuery(q.projects(org))
  const name = p?.name ?? '…'
  return (
    <CrumbSwitcher label={name} menuLabel={t.nav.switchProject} link={
      <Link to="/o/$org/projects/$project" params={{ org, project }} className="flex min-w-0 items-center gap-2">
        <FolderKanban className="size-4 shrink-0 text-description" strokeWidth={1.8} />
        <span className="truncate">{name}</span>
      </Link>
    }>
      <MenuLabel>{t.nav.switchProject}</MenuLabel>
      {(list?.items ?? []).map((x) => (
        <MenuItem key={x.id} onSelect={() => navigate({ to: '/o/$org/projects/$project', params: { org, project: x.id } })}>
          <FolderKanban />
          <span className="min-w-0 flex-1 truncate">{x.name}</span>
          {x.id === project && <Check className="!text-title" />}
        </MenuItem>
      ))}
      <MenuSeparator />
      <MenuItem onSelect={() => navigate({ to: '/o/$org', params: { org } })}><ArrowRight />{t.nav.allProjects}</MenuItem>
    </CrumbSwitcher>
  )
}

function ServiceCrumb({ org, project, service }: { org: string; project: string; service: string }) {
  const t = useT()
  const navigate = useNavigate()
  const { data: svc } = useQuery(q.service(org, service))
  const { data: list } = useQuery(q.services(org, project))
  // Switching services keeps the environment being looked at.
  const env = useRouterState({ select: (s) => (s.location.search as { env?: string }).env })
  const name = svc?.name ?? '…'
  return (
    <CrumbSwitcher current label={name} menuLabel={t.nav.switchService} link={
      <Link to="/o/$org/services/$service" params={{ org, service }} search={env ? { env } : {}} className="block truncate">{name}</Link>
    }>
      <MenuLabel>{t.nav.switchService}</MenuLabel>
      {(list?.items ?? []).map((x) => (
        <MenuItem key={x.id} onSelect={() => navigate({ to: '/o/$org/services/$service', params: { org, service: x.id }, search: env ? { env } : {} })}>
          <span className="min-w-0 flex-1 truncate">{x.name}</span>
          {x.id === service && <Check className="!text-title" />}
        </MenuItem>
      ))}
      <MenuSeparator />
      <MenuItem onSelect={() => navigate({ to: '/o/$org/projects/$project', params: { org, project } })}><ArrowRight />{t.nav.allServices}</MenuItem>
    </CrumbSwitcher>
  )
}

/**
 * "Berth vX is available · View update", for platform admins only, until dismissed for that
 * version (the dismissal lives in localStorage; without storage it simply shows again).
 */
function UpdateBanner({ org }: { org: string }) {
  const t = useT()
  const me = useMe()
  const path = useRouterState({ select: (s) => s.location.pathname })
  const { data } = useQuery({ ...q.updates(), enabled: me.platform_admin })
  const [dismissed, setDismissed] = React.useState(() => dismissedVersion())
  if (!me.platform_admin || !data?.available || data.dev || !data.latest) return null
  if (dismissed === data.latest || path.startsWith(`/o/${org}/updates`)) return null
  const v = fmtVersion(data.latest)
  return (
    <div
      className="-mb-2 flex items-center gap-2 rounded-lg border border-info-border bg-info-bg py-1.5 pl-3 pr-1.5 text-base text-info-fg animate-fade-in"
      role="status"
      data-testid="update-banner"
    >
      <ArrowUpCircle className="size-4 shrink-0" />
      <span className="min-w-0 flex-1 truncate">
        <span className="font-medium">{t.updates.banner(v)}</span>
        <span aria-hidden> · </span>
        <Link to="/o/$org/updates" params={{ org }} className="underline decoration-info-border underline-offset-4 hover:decoration-current">
          {t.updates.bannerLink}
        </Link>
      </span>
      <button
        type="button"
        aria-label={t.updates.bannerDismiss}
        title={t.updates.bannerDismiss}
        onClick={() => {
          dismissVersion(data.latest)
          setDismissed(data.latest)
        }}
        className="grid size-7 shrink-0 place-items-center rounded-full hover:bg-[color-mix(in_oklab,currentColor_12%,transparent)]"
      >
        <X className="size-4" />
      </button>
    </div>
  )
}

function readSidebarCollapsed() {
  try { return localStorage.getItem(SIDEBAR_COLLAPSED_KEY) === 'true' } catch { return false }
}

export function AppShell({ org, children }: { org: string; children: React.ReactNode }) {
  const functionsPage = useRouterState({ select: (state) => /^\/o\/[^/]+\/projects\/[^/]+\/functions\/?$/.test(state.location.pathname) })
  const t = useT()
  const me = useMe()
  const { project, service } = useScope(org)
  // The functions page has no service in its URL; its sidebar is the worker service's nav.
  const studioPage = useRouterState({ select: state => /^\/o\/[^/]+\/services\/[^/]+\/files\/?$/.test(state.location.pathname) })
  const workbench = functionsPage || studioPage
  const workerService = useQuery({
    ...q.services(org, project ?? ''),
    enabled: functionsPage && !!project,
    select: (list) => list.items.find((s) => s.source.type === 'worker')?.id,
  })
  const navService = service ?? (functionsPage ? workerService.data : undefined)
  const [cmd, setCmd] = React.useState(false)
  const [drawer, setDrawer] = React.useState(false)
  const accountText = useCliAuthText()
  const docsText = useDocsText()
  const locationKey = useRouterState({ select: (s) => s.location.href })
  React.useEffect(() => setDrawer(false), [locationKey])
  const [collapsed, setCollapsed] = React.useState(false)
  const [workerExpanded, setWorkerExpanded] = React.useState(false)
  const rail = workbench ? !workerExpanded : collapsed
  // Restore before the first paint, and only turn on the width transition once that restored width
  // has painted, so a persisted rail never animates in on load.
  const [sidebarMotion, setSidebarMotion] = React.useState(false)
  React.useLayoutEffect(() => {
    const restored = readSidebarCollapsed()
    setCollapsed(restored)
    setSidebarRootAttr(restored)
    let frame = requestAnimationFrame(() => { frame = requestAnimationFrame(() => setSidebarMotion(true)) })
    return () => cancelAnimationFrame(frame)
  }, [])
  React.useEffect(() => { if (!workbench) setWorkerExpanded(false) }, [workbench])
  const toggleSidebar = () => {
    if (workbench) { setWorkerExpanded((v) => !v); return }
    setCollapsed((v) => {
      try { localStorage.setItem(SIDEBAR_COLLAPSED_KEY, String(!v)) } catch {}
      setSidebarRootAttr(!v)
      return !v
    })
  }
  const logout = useLogout()
  const current = me.orgs.find((m) => m.org.id === org)
  const keyHint = useCommandKeyHint()

  React.useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (!isCommandShortcut(e, otherOverlayOpen(document))) return
      e.preventDefault()
      setCmd((v) => !v)
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [])

  return (
    <div className={cn('app-shell', rail && 'sidebar-rail', workbench && 'app-shell-worker')} data-worker-shell={functionsPage ? '' : undefined} data-sidebar-motion={sidebarMotion ? '' : undefined}>
      <aside className="app-sidebar">
        <Link to="/o/$org" params={{ org }} className="sidebar-brand" aria-label="Berth">
          <Logo className="size-7 shrink-0" /><span className="scope-label text-lg font-semibold text-title">Berth</span>
        </Link>
        <div className="sidebar-context mb-4"><SidebarScopeSwitcher org={org} project={project} service={service} compact={rail} /></div>
        <div className="sidebar-navigation">
          {navService ? <ServiceTabs org={org} service={navService} /> : <nav aria-label={project ? t.nav.services : current?.org.name ?? 'Berth'} className="flex min-w-0 flex-col gap-1">{project ? <ProjectTabs org={org} project={project} /> : <OrgTabs org={org} />}</nav>}
        </div>
        <div className="sidebar-footer">
          <button type="button" onClick={toggleSidebar} aria-label={rail ? t.nav.expandSidebar : t.nav.collapseSidebar} title={rail ? t.nav.expandSidebar : t.nav.collapseSidebar} className="scope-link flex w-full items-center gap-3 rounded-lg px-3 py-2 text-description hover:bg-fill-weak">
            {rail ? <PanelLeftOpen className="size-4 shrink-0" /> : <PanelLeftClose className="size-4 shrink-0" />}<span className="scope-label min-w-0 truncate text-sm">{t.nav.collapseSidebar}</span>
          </button>
          <div className="sidebar-user flex min-w-0 items-center gap-3 pt-4"><UserMenu /><div className="scope-label min-w-0"><div className="truncate text-sm font-medium text-title">{me.user.name}</div><div className="truncate text-xs text-description">{me.user.email}</div></div></div>
        </div>
      </aside>
      <div className="app-sheet">
      <header className="app-header">

        <div className="flex h-16 min-w-0 items-center gap-1 px-3 sm:px-6">
          <Link to="/o/$org" params={{ org }} className="mr-0.5 shrink-0 rounded-[7px] sm:hidden" aria-label="Berth">
            <Logo className="size-6" />
          </Link>
          {/* Service pages: project and sibling services one click away (below md the page's back link does it). */}
          {project && service ? (
            <nav aria-label={t.nav.breadcrumb} className="hidden min-w-0 flex-1 items-center gap-0.5 md:flex">
              <ProjectCrumb org={org} project={project} />
              <span aria-hidden className="shrink-0 px-1 text-helper">/</span>
              <ServiceCrumb org={org} project={project} service={service} />
            </nav>
          ) : <div className="flex-1" />}
          <div className="flex shrink-0 items-center gap-2">
            <button
              type="button"
              onClick={() => setCmd(true)}
              aria-label={t.nav.searchLabel}
              className="hidden h-8 w-52 items-center gap-2 rounded-full bg-fill-weak pl-3 pr-1.5 text-left text-sm text-helper transition-colors hover:text-description lg:flex"
            >
              <Search className="size-4 shrink-0" />
              <span className="flex-1 truncate">{t.nav.search}</span>
              <Kbd>{keyHint}</Kbd>
            </button>
            <button type="button" onClick={() => setCmd(true)} aria-label={t.nav.searchLabel} className={cn(ctlCls, 'lg:hidden')}>
              <Search strokeWidth={1.8} />
            </button>
            <span className="hidden items-center gap-2 sm:flex">
              <HelpMenu onCommand={() => setCmd(true)} />
              <LangToggle />
              <ThemeToggle />
              <UserMenu />
            </span>
            <D.Root open={drawer} onOpenChange={setDrawer}>
              <D.Trigger asChild>
                <button type="button" className={cn(ctlCls, 'sm:hidden')} aria-label={t.nav.menu}>
                  <MenuIcon strokeWidth={1.8} />
                </button>
              </D.Trigger>
              <D.Portal>
                <D.Overlay className="fixed inset-0 z-40 bg-overlay data-[state=open]:animate-fade-in data-[state=closed]:animate-fade-out motion-reduce:data-[state=open]:animate-none motion-reduce:data-[state=closed]:animate-none" />
                <D.Content onPointerDownOutside={(event) => event.preventDefault()} onInteractOutside={(event) => event.preventDefault()} className="fixed inset-x-0 top-0 z-50 max-h-dvh overflow-y-auto rounded-b-xl bg-surface p-3 pb-4 shadow-modal outline-none data-[state=open]:animate-sheet-down data-[state=closed]:animate-sheet-up motion-reduce:data-[state=open]:animate-none motion-reduce:data-[state=closed]:animate-none">
                  <D.Title className="sr-only">{t.nav.menu}</D.Title>
                  <D.Description className="sr-only">{t.nav.menu}</D.Description>
                  <div className="flex items-center justify-between px-1 pb-2">
                    <Lockup />
                    <D.Close className="grid size-8 place-items-center rounded-full text-subtitle hover:bg-tertiary-hover" aria-label={t.common.close}>
                      <X className="size-4" />
                    </D.Close>
                  </div>
                  {/* Navigation comes first; the account and its sign-out close the menu, as they
                      close the sidebar on wider screens. */}
                  <div className="flex flex-col gap-1 pb-3 pt-1">{navService ? <ServiceTabs org={org} service={navService} /> : project ? <ProjectTabs org={org} project={project} /> : <OrgTabs org={org} />}</div>
                  <DrawerScope org={org} project={project} service={service} onNavigate={() => setDrawer(false)} />
                  <div className="mt-3 flex flex-col gap-3 border-t border-border-light px-1 pt-3">
                    <div className="flex items-center gap-2">
                      <span className="flex-1 text-base text-subtitle">{t.common.theme}</span>
                      <ThemeToggle />
                      <LangToggle />
                    </div>
                    <div className="flex gap-2">
                      <Button asChild variant="ghost"><Link to="/docs"><BookOpen />{docsText.docs}</Link></Button>
                      <Button asChild variant="ghost"><Link to="/"><House />{docsText.home}</Link></Button>
                    </div>
                    <div className="flex min-w-0 items-center gap-2.5">
                      {/* The avatar menu is hidden on phones, so this row is the way to the account page. */}
                      {me.demo_user ? (
                        <div className="-m-1 flex min-w-0 flex-1 items-center gap-2.5 p-1">
                          <Avatar name={me.user.name} />
                          <div className="min-w-0 flex-1">
                            <div className="truncate text-base font-medium text-title">{me.user.name}</div>
                            <div className="truncate font-mono text-xs text-description">{me.user.email}</div>
                          </div>
                        </div>
                      ) : (
                        <Link to="/o/$org/account" params={{ org }} onClick={() => setDrawer(false)} aria-label={`${accountText.accountSettings}: ${me.user.email}`} className="-m-1 flex min-w-0 flex-1 items-center gap-2.5 rounded-md p-1 hover:bg-tertiary-hover">
                          <Avatar name={me.user.name} />
                          <div className="min-w-0 flex-1">
                            <div className="truncate text-base font-medium text-title">{me.user.name}</div>
                            <div className="truncate font-mono text-xs text-description">{me.user.email}</div>
                          </div>
                        </Link>
                      )}
                      <Button variant="ghost" className="shrink-0" onClick={() => logout.mutate()}>
                        <LogOut />
                        {t.auth.logout}
                      </Button>
                    </div>
                  </div>
                </D.Content>
              </D.Portal>
            </D.Root>
          </div>
        </div>
      </header>
        <main id="content" className={workbench ? 'flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden' : cn(containerCls, 'app-content flex flex-1 flex-col gap-6 pb-12 pt-6')}>
          {!workbench && <DemoBanner org={org} />}
          {!workbench && <UpdateBanner org={org} />}
          {/* Leaf routes without pendingComponent must never suspend the shell. */}
          <PageTitleSlotProvider><React.Suspense fallback={<PageSkeleton />}>{children}</React.Suspense></PageTitleSlotProvider>
        </main>
      </div>
      {cmd && <CommandMenu org={org} open={cmd} onOpenChange={setCmd} />}
    </div>
  )
}

export function FullPageSkeleton() {
  // The prerendered skeleton follows the persisted rail through sidebarBootScript's root attribute.
  return <div className="app-shell shell-skeleton" aria-busy="true">
    <aside className="app-sidebar" aria-hidden>
      <div className="sidebar-brand"><Logo className="size-7 opacity-40" /><Skeleton className="scope-label h-4 w-20" /></div>
      {/* Same boxes as the real switcher (48px, mb-4) and nav rows (40px, 4px apart). */}
      <div className="sidebar-context mb-4"><Skeleton className="h-12 w-full rounded-xl" /></div>
      <div className="sidebar-navigation flex flex-col gap-1">{[0, 1, 2, 3, 4].map((i) => (
        <div key={i} className="flex h-10 items-center gap-3 px-3"><Skeleton className="size-4 shrink-0 rounded" /><Skeleton className="scope-label h-3.5 w-24" /></div>
      ))}</div>
    </aside>
    <div className="app-sheet">
      <div className="app-header flex h-16 items-center justify-between gap-3 px-5"><Skeleton className="h-4 w-32" /><Skeleton className="size-8 rounded-full" /></div>
      <div className={cn(containerCls, 'app-content pt-8')}><PageSkeleton immediate /></div>
    </div>
  </div>
}

/** Sign-in and first-run setup while the route loads: the same split shell, the form sketched. */
export function AuthSkeleton() {
  return <AuthShell busy>
    <Skeleton className="h-8 w-48" />
    <Skeleton className="mt-3 h-4 w-60 max-w-full" />
    <Skeleton className="mt-8 h-10 w-full" />
    <Skeleton className="mt-4 h-10 w-full" />
    <Skeleton className="mt-6 h-11 w-full" />
  </AuthShell>
}

export function PageSkeleton({ immediate }: { immediate?: boolean } = {}) {
  return <RouteSkeleton immediate={immediate} />
}

const artTimes = ['0:01', '0:38', '0:06', '0:01']

/** The showcase beside the form: one deployment going live and a preview on the side. Wide screens only. */
function AuthArt() {
  const t = useT()
  return (
    <aside aria-hidden className="auth-art m-3 ml-0 hidden flex-col lg:flex">
      <div className="relative flex flex-1 items-center justify-center px-10 pt-16 xl:px-16">
        <div className="relative w-full max-w-[440px]">
          <div className="auth-card rounded-2xl p-5">
            <div className="flex items-center justify-between gap-3">
              <span className="text-sm font-medium text-subtitle">{t.auth.artDeploy}</span>
              <StatusPill tone="live">{t.status.live}</StatusPill>
            </div>
            <div className="mt-3 flex min-w-0 items-center gap-2 font-mono text-[13px] text-title">
              <GitBranch className="size-3.5 shrink-0 text-description" />
              <span>main</span>
              <span className="text-description">·</span>
              <span className="text-description">a3f9c21</span>
              <span className="truncate font-sans text-subtitle">feat: new checkout</span>
            </div>
            <ol className="mt-4 flex flex-col gap-2.5 border-t border-border-light pt-4">
              {t.auth.artSteps.map((step, i) => (
                <li key={step} className="flex items-center gap-2.5 text-sm text-title">
                  <span className="grid size-4 shrink-0 place-items-center rounded-full bg-success text-white">
                    <Check className="size-2.5" strokeWidth={3} />
                  </span>
                  <span className="flex-1 truncate">{step}</span>
                  <span className="font-mono text-xs text-description">{artTimes[i]}</span>
                </li>
              ))}
            </ol>
            <div className="mt-4 flex items-center gap-2 rounded-lg bg-fill-weak px-3 py-2 font-mono text-[13px] text-title">
              <Globe className="size-3.5 shrink-0 text-description" />
              <span className="flex-1 truncate">app.example.com</span>
              <ArrowUpRight className="size-3.5 shrink-0 text-description" />
            </div>
          </div>
          <div className="auth-card absolute -right-6 -top-14 w-[248px] rotate-[2deg] rounded-xl px-4 py-3 xl:-right-12">
            <div className="flex items-center justify-between gap-2">
              <span className="flex items-center gap-1.5 text-xs font-medium text-subtitle">
                <GitPullRequest className="size-3.5" />
                {t.auth.artPreview} · #128
              </span>
              <StatusPill tone="building">{t.status.building}</StatusPill>
            </div>
            <div className="mt-1.5 truncate font-mono text-xs text-description">pr-128.preview.example.com</div>
          </div>
        </div>
      </div>
      <div className="px-10 pb-12 pt-10 xl:px-16">
        <p className="max-w-[520px] text-balance text-[32px]/[40px] font-medium tracking-[-0.02em] text-title">{t.auth.artHeadline}</p>
        <p className="mt-3 max-w-[480px] text-pretty font-desc text-base text-subtitle">{t.auth.artLede}</p>
      </div>
    </aside>
  )
}

function AuthShell({ children, wide, busy }: { children: React.ReactNode; wide?: boolean; busy?: boolean }) {
  const t = useT()
  return (
    <div className="grid min-h-dvh bg-bg lg:grid-cols-[minmax(0,1fr)_clamp(480px,54%,960px)]" aria-busy={busy || undefined}>
      <div className="flex min-h-dvh min-w-0 flex-col">
        <div className="flex h-16 shrink-0 items-center justify-between gap-3 px-5 sm:px-8 lg:h-[76px] lg:px-12">
          {/* Signed out, "/" is the public landing page. */}
          <Link to="/" className="-mx-1 flex min-h-11 items-center rounded-sm px-1 hover:opacity-80">
            <Lockup />
          </Link>
          <div className="flex items-center gap-2">
            <LangToggle />
            <ThemeToggle />
          </div>
        </div>
        <main className="flex flex-1 flex-col px-5 pb-10 pt-4 sm:items-center sm:justify-center sm:px-8 lg:px-12">
          <div className={cn('w-full', !busy && 'animate-reveal', wide ? 'max-w-[520px]' : 'max-w-[380px]')}>{children}</div>
        </main>
        <p className="px-5 pb-6 font-desc text-xs text-description sm:px-8 lg:px-12">{t.app.tagline}</p>
      </div>
      <AuthArt />
    </div>
  )
}

/**
 * Sign-in, registration and first-run setup: the form flat on the left with no card around it,
 * a deployment showcase on the right (wide screens). `wide` for forms with lists (the CLI consent page).
 */
export function AuthLayout({ children, wide }: { children: React.ReactNode; wide?: boolean }) {
  return <AuthShell wide={wide}>{children}</AuthShell>
}

/** "What happens next" steps (setup) and the divider label above them. */
export function Steps({ title, steps }: { title: string; steps: { title: string; body: string }[] }) {
  return (
    <>
      <div className="mb-4 mt-7 flex items-center gap-3 font-desc text-xs text-description before:h-px before:flex-1 before:bg-border after:h-px after:flex-1 after:bg-border">
        {title}
      </div>
      <ol className="flex flex-col gap-3">
        {steps.map((s, i) => (
          <li key={i} className="grid grid-cols-[24px_minmax(0,1fr)] gap-2.5 font-desc text-base text-description">
            <span className="grid size-6 place-items-center rounded-full bg-fill font-sans text-xs font-medium text-subtitle">
              {i + 1}
            </span>
            <div>
              <b className="block font-sans font-medium text-title">{s.title}</b>
              {s.body}
            </div>
          </li>
        ))}
      </ol>
    </>
  )
}

/** A centered card: 404, errors, the no-team screen. */
export function HeroLayout({ children, below }: { children: React.ReactNode; below?: React.ReactNode }) {
  return (
    <div className="relative isolate flex min-h-dvh flex-col overflow-hidden bg-bg">
      <div
        aria-hidden
        className="pointer-events-none absolute inset-x-0 top-0 -z-10 h-[520px] bg-[radial-gradient(60%_70%_at_50%_0%,var(--bg-medium),transparent_75%)]"
      />
      <header className="flex h-16 shrink-0 items-center justify-between gap-3 px-4 sm:px-6">
        <Link to="/" className="rounded-xs" aria-label="Berth">
          <Lockup />
        </Link>
        <div className="flex items-center gap-2">
          <LangToggle />
          <ThemeToggle />
        </div>
      </header>
      <main className="flex flex-1 flex-col items-center px-4 pb-8 pt-6 sm:justify-center sm:pb-16 sm:pt-0">
        <section className="flex w-full max-w-[440px] animate-reveal flex-col items-center rounded-2xl border border-border-light bg-surface px-5 py-7 text-center shadow-hero sm:p-9">
          {children}
        </section>
        {below && <div className="mt-5 max-w-[520px] text-center font-desc text-xs text-description">{below}</div>}
      </main>
    </div>
  )
}

export function NoOrgScreen() {
  const t = useT()
  const [open, setOpen] = React.useState(true)
  return (
    <HeroLayout>
      <span className="grid size-14 place-items-center rounded-lg border border-border-light bg-surface text-title shadow-xs">
        <Boxes className="size-6" strokeWidth={1.8} />
      </span>
      <h1 className="mt-5 text-3xl font-medium text-title">{t.nav.newOrg}</h1>
      <p className="mt-2 text-pretty font-desc text-base text-description">{t.projects.emptyBody}</p>
      <Button variant="primary" size="xl" className="mt-6 w-full" onClick={() => setOpen(true)}>
        <Plus />
        {t.nav.newOrg}
      </Button>
      <NewOrgDialog open={open} onOpenChange={setOpen} />
    </HeroLayout>
  )
}

export function toastError(t: ReturnType<typeof useT>, e: unknown) {
  toast(errorText(t, e), 'danger')
}
