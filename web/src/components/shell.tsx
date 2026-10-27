import * as React from 'react'
import { createPortal } from 'react-dom'
import { Link, useNavigate, useParams, useRouter, useRouterState } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { Dialog as D } from 'radix-ui'
import {
  ArrowRight,
  ArrowUpCircle,
  Boxes,
  Check,
  ChevronsUpDown,
  CircleHelp,
  Command,
  FolderKanban,
  Languages,
  LogOut,
  Menu as MenuIcon,
  Monitor,
  Moon,
  Plus,
  ScrollText,
  Search,
  Server,
  Settings,
  Sun,
  Users,
  X,
  type LucideIcon,
} from 'lucide-react'
import { api } from '@/lib/api'
import { q } from '@/lib/queries'
import type { Me, Role } from '@/lib/types'
import { capabilityTabs, type CapabilityTab } from '@/lib/capabilities'
import { cn } from '@/lib/utils'
import { commandKeyHint, isCommandShortcut, otherOverlayOpen } from '@/lib/keys'
import { dismissVersion, dismissedVersion, fmtVersion } from '@/lib/updates'
import { setTheme, useTheme, type ThemePref } from '@/lib/theme'
import { setLang, useLang, useT, errorText } from '@/i18n'
import { Lockup, Logo } from './common'
import { Button } from './ui/button'
import { Kbd } from './ui/badge'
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

export function useMe(): Me {
  const { data } = useSuspenseQuery(q.me())
  if (!data) throw new Error('not signed in')
  return data
}

export function useOrgRole(org: string): Role {
  const me = useMe()
  return me.orgs.find((m) => m.org.id === org)?.role ?? 'viewer'
}

export function can(role: Role, level: Role) {
  const rank = { viewer: 1, member: 2, owner: 3 }
  return rank[role] >= rank[level]
}

/** The page's content column: centered, 1200 px at most. */
export const containerCls = 'mx-auto w-full max-w-[1200px] px-4 sm:px-6'

function OrgAvatar({ name, className }: { name: string; className?: string }) {
  // Stable hue per org name so the switcher is recognisable at a glance; muted to sit with the
  // warm neutrals.
  let h = 0
  for (const c of name) h = (h * 31 + c.charCodeAt(0)) % 360
  return (
    <span
      className={cn('grid size-5 shrink-0 place-items-center rounded-full text-[10px] font-semibold text-white', className)}
      style={{ background: `linear-gradient(135deg, oklch(0.66 0.1 ${h}), oklch(0.5 0.11 ${(h + 40) % 360}))` }}
      aria-hidden
    >
      {name.slice(0, 1).toUpperCase()}
    </span>
  )
}

function NewOrgDialog({ open, onOpenChange }: { open: boolean; onOpenChange: (v: boolean) => void }) {
  const t = useT()
  const qc = useQueryClient()
  const navigate = useNavigate()
  const [name, setName] = React.useState('')
  const m = useMutation({
    mutationFn: () => api.createOrg(name.trim()),
    onSuccess: async (org) => {
      // ensureQueryData in route guards returns stale data, so load the new session now.
      await qc.fetchQuery({ ...q.me(), staleTime: 0 })
      onOpenChange(false)
      setName('')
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
        </form>
      </DialogContent>
    </Dialog>
  )
}

// ---------- Header: "Berth / team ▾ / project ▾ / service ▾" ----------

function Slash() {
  return (
    <svg viewBox="0 0 16 24" className="h-6 w-4 shrink-0 text-divider" aria-hidden>
      <path d="M11 3 5 21" stroke="currentColor" strokeWidth="1.4" strokeLinecap="round" />
    </svg>
  )
}

/** One breadcrumb switcher: the name links to the scope, the chevron opens a list of siblings. */
function CrumbSwitcher({
  link,
  label,
  menuLabel,
  children,
  current,
}: {
  link: React.ReactElement
  label: string
  menuLabel: string
  children: React.ReactNode
  current?: boolean
}) {
  return (
    <span className={cn('flex min-w-0 items-center', current ? 'shrink' : 'shrink-[2]')}>
      <span className="min-w-0 truncate rounded-full px-1.5 py-1 text-base font-medium text-title transition-colors hover:bg-fill-weak [&>a]:min-w-0">
        {link}
      </span>
      <Menu>
        <MenuTrigger asChild>
          <button
            type="button"
            aria-label={`${menuLabel}: ${label}`}
            className="grid h-7 w-5 shrink-0 place-items-center rounded-full text-helper transition-colors hover:bg-fill-weak hover:text-title data-[state=open]:bg-fill-weak"
          >
            <ChevronsUpDown className="size-3.5" />
          </button>
        </MenuTrigger>
        <MenuContent className="w-64">{children}</MenuContent>
      </Menu>
    </span>
  )
}

function OrgCrumb({ org }: { org: string }) {
  const t = useT()
  const me = useMe()
  const navigate = useNavigate()
  const current = me.orgs.find((m) => m.org.id === org)
  const [creating, setCreating] = React.useState(false)
  const name = current?.org.name ?? 'Berth'
  return (
    <>
      <CrumbSwitcher
        label={name}
        menuLabel={t.nav.switchOrg}
        link={
          <Link to="/o/$org" params={{ org }} className="flex min-w-0 items-center gap-2">
            <OrgAvatar name={name} />
            <span className="truncate">{name}</span>
            {current && (
              <span className="hidden shrink-0 rounded-full border border-border-light px-1.5 text-[11px] font-medium leading-4 text-description md:inline">
                {t.roles[current.role]}
              </span>
            )}
          </Link>
        }
      >
        <MenuLabel>{t.nav.switchOrg}</MenuLabel>
        <MenuRadioGroup value={org} onValueChange={(v) => navigate({ to: '/o/$org', params: { org: v } })}>
          {me.orgs.map((m) => (
            <MenuRadioItem key={m.org.id} value={m.org.id}>
              <OrgAvatar name={m.org.name} />
              <span className="min-w-0 flex-1 truncate">{m.org.name}</span>
              <span className="text-xs text-description">{t.roles[m.role]}</span>
            </MenuRadioItem>
          ))}
        </MenuRadioGroup>
        <MenuSeparator />
        <MenuItem onSelect={() => setCreating(true)}>
          <Plus />
          {t.nav.newOrg}
        </MenuItem>
      </CrumbSwitcher>
      <NewOrgDialog open={creating} onOpenChange={setCreating} />
    </>
  )
}

function ProjectCrumb({ org, project, current }: { org: string; project: string; current: boolean }) {
  const t = useT()
  const navigate = useNavigate()
  const { data: p } = useQuery(q.project(org, project))
  const { data: list } = useQuery(q.projects(org))
  const name = p?.name ?? '…'
  return (
    <CrumbSwitcher
      current={current}
      label={name}
      menuLabel={t.nav.switchProject}
      link={
        <Link to="/o/$org/projects/$project" params={{ org, project }} className="flex min-w-0 items-center gap-2">
          <FolderKanban className="size-4 shrink-0 text-description" strokeWidth={1.8} />
          <span className="truncate">{name}</span>
        </Link>
      }
    >
      <MenuLabel>{t.nav.switchProject}</MenuLabel>
      {(list?.items ?? []).map((x) => (
        <MenuItem key={x.id} onSelect={() => navigate({ to: '/o/$org/projects/$project', params: { org, project: x.id } })}>
          <FolderKanban />
          <span className="min-w-0 flex-1 truncate">{x.name}</span>
          {x.id === project && <Check className="!text-title" />}
        </MenuItem>
      ))}
      <MenuSeparator />
      <MenuItem onSelect={() => navigate({ to: '/o/$org', params: { org } })}>
        <ArrowRight />
        {t.nav.allProjects}
      </MenuItem>
    </CrumbSwitcher>
  )
}

function ServiceCrumb({ org, project, service }: { org: string; project: string; service: string }) {
  const t = useT()
  const navigate = useNavigate()
  const { data: svc } = useQuery(q.service(org, service))
  const { data: list } = useQuery(q.services(org, project))
  const name = svc?.name ?? '…'
  return (
    <CrumbSwitcher
      current
      label={name}
      menuLabel={t.nav.switchService}
      link={
        <Link to="/o/$org/services/$service" params={{ org, service }} className="block truncate font-mono text-sm">
          {name}
        </Link>
      }
    >
      <MenuLabel>{t.nav.switchService}</MenuLabel>
      {(list?.items ?? []).map((x) => (
        <MenuItem
          key={x.id}
          className="font-mono text-sm"
          onSelect={() => navigate({ to: '/o/$org/services/$service', params: { org, service: x.id } })}
        >
          <span className="min-w-0 flex-1 truncate">{x.name}</span>
          {x.id === service && <Check className="!text-title" />}
        </MenuItem>
      ))}
      <MenuSeparator />
      <MenuItem onSelect={() => navigate({ to: '/o/$org/projects/$project', params: { org, project } })}>
        <ArrowRight />
        {t.nav.allServices}
      </MenuItem>
    </CrumbSwitcher>
  )
}

/** The scope the current URL is in: team, project, or service (whose project comes from the cache). */
function useScope(org: string) {
  const params = useParams({ strict: false }) as { project?: string; service?: string }
  const svc = useQuery({ ...q.service(org, params.service ?? ''), enabled: !!params.service })
  const project = params.project ?? svc.data?.project_id
  return { project, service: params.service }
}

const themeIcon: Record<ThemePref, LucideIcon> = { light: Sun, dark: Moon, system: Monitor }
const ctlCls =
  'grid size-8 shrink-0 place-items-center rounded-full border border-border-light bg-surface text-subtitle shadow-xs transition-colors hover:bg-fill-weak hover:text-title [&_svg]:size-4'

function ThemeToggle({ className }: { className?: string }) {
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

function LangToggle({ className }: { className?: string }) {
  const t = useT()
  const lang = useLang()
  return (
    <button
      type="button"
      aria-label={t.common.languageLabel}
      title={t.common.language}
      onClick={() => setLang(lang === 'zh' ? 'en' : 'zh')}
      className={cn(ctlCls, className)}
    >
      <Languages strokeWidth={1.8} />
    </button>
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
  const me = useMe()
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
        <MenuRadioGroup value={lang} onValueChange={(v) => setLang(v as 'zh' | 'en')}>
          <MenuRadioItem value="zh">中文</MenuRadioItem>
          <MenuRadioItem value="en">English</MenuRadioItem>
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
  const pages = useOrgTabs(org)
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
    { id: 'lang', group: t.nav.commandPrefs, label: t.common.languageLabel, hint: lang === 'zh' ? 'English' : '中文', icon: Languages, run: () => setLang(lang === 'zh' ? 'en' : 'zh') },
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
            <OrgAvatar name={m.org.name} />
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
  match?: string[]
  search?: Record<string, string>
  hash?: string
  /** Shown with an orange dot: things that need a look. */
  warn?: number
  /** A plain dot without a count (an update is available). */
  dot?: string
}

function useOrgTabs(org: string): TabItem[] {
  const t = useT()
  const me = useMe()
  const role = useOrgRole(org)
  const nodes = useQuery({ ...q.nodes(), enabled: me.platform_admin })
  const nodeWarn = (nodes.data?.items ?? []).filter((n) => n.status !== 'online' || (n.warnings?.length ?? 0) > 0).length
  const items: TabItem[] = [{ to: '/o/$org', label: t.nav.projects, icon: FolderKanban, exact: true }]
  const updates = useQuery({ ...q.updates(), enabled: me.platform_admin })
  if (me.platform_admin) items.push({ to: '/o/$org/nodes', label: t.nav.nodes, icon: Server, warn: nodeWarn })
  if (me.platform_admin)
    items.push({ to: '/o/$org/updates', label: t.nav.updates, icon: ArrowUpCircle, dot: updates.data?.available ? t.nav.updateAvailable : undefined })
  items.push({ to: '/o/$org/members', label: t.nav.members, icon: Users })
  if (role === 'owner') items.push({ to: '/o/$org/audit', label: t.nav.audit, icon: ScrollText })
  items.push({ to: '/o/$org/settings', label: t.nav.settings, icon: Settings })
  return items
}

export function scopeTabCls(active: boolean) {
  return cn(
    'relative inline-flex h-full shrink-0 items-center whitespace-nowrap px-1 text-base font-medium text-description transition-colors duration-100 hover:text-title',
    '[&>span]:rounded-full [&>span]:px-2.5 [&>span]:py-1.5 [&>span]:transition-colors hover:[&>span]:bg-fill-weak',
    active && 'text-title after:absolute after:inset-x-1 after:-bottom-px after:h-0.5 after:rounded-full after:bg-primary',
  )
}

function TabLinks({ org, items }: { org: string; items: TabItem[] }) {
  const path = useRouterState({ select: (s) => s.location.pathname })
  return (
    <>
      {items.map((it) => {
        const href = it.to.replace('$org', org)
        const active = it.exact ? path === href || path === href + '/' : path.startsWith(href)
        return (
          <Link
            key={it.to + (it.hash ?? '') + JSON.stringify(it.search ?? {})}
            to={it.to}
            params={{ org }}
            search={it.search}
            hash={it.hash}
            aria-current={active ? 'page' : undefined}
            className={scopeTabCls(active)}
          >
            <span className="inline-flex items-center gap-1.5">
              {it.label}
              {!!it.warn && (
                <span className="inline-flex items-center gap-1 text-xs tabular-nums text-description">
                  <span className="size-1.5 rounded-full bg-warning" aria-hidden />
                  {it.warn}
                </span>
              )}
              {it.dot && (
                <span className="size-1.5 rounded-full bg-info" role="img" aria-label={it.dot} title={it.dot} />
              )}
            </span>
          </Link>
        )
      })}
    </>
  )
}

export type ProjectTab = 'functions' | 'services' | 'previews' | 'config' | CapabilityTab | 'settings'

/**
 * Which project tab the URL shows: a sub-path (`/config`, `/cron`, `/kv`, `/queues`, `/settings/...`),
 * Previews (`#previews` on the project page), else Services.
 */
export function projectTabFor(loc: { pathname: string; hash: string }, href: string): ProjectTab | undefined {
  const path = loc.pathname.replace(/\/+$/, '')
  if (path === href + '/settings' || path.startsWith(href + '/settings/')) return 'settings'
  for (const sub of ['functions', 'config', 'cron', 'kv', 'queues', 'storage'] as const) if (path === `${href}/${sub}`) return sub
  if (path !== href) return undefined
  if (loc.hash.replace(/^#/, '') === 'previews') return 'previews'
  return 'services'
}

const PROJECT_TAB_PATHS = {
  functions: '/o/$org/projects/$project/functions',
  config: '/o/$org/projects/$project/config',
  cron: '/o/$org/projects/$project/cron',
  kv: '/o/$org/projects/$project/kv',
  queues: '/o/$org/projects/$project/queues',
  storage: '/o/$org/projects/$project/storage',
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
    ...capabilityTabs(caps.data).map((k) => ({ key: k, label: t.nav[k] })),
    { key: 'settings', label: t.nav.settings },
  ]
  return (
    <>
      {items.map((it) => {
        const opts =
          it.key === 'services' || it.key === 'previews'
            ? ({ to: '/o/$org/projects/$project', params: { org, project }, hash: it.hash, search: {} } as const)
            : ({ to: PROJECT_TAB_PATHS[it.key], params: { org, project }, search: {} } as const)
        // A plain anchor: the router's Link marks Services and Previews both current, since they share one path.
        return (
          <a
            key={it.key}
            href={router.buildLocation(opts).href}
            onClick={(e) => {
              if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return
              e.preventDefault()
              void navigate(opts)
            }}
            aria-current={tab === it.key ? 'page' : undefined}
            className={scopeTabCls(tab === it.key)}
          >
            <span>{it.label}</span>
          </a>
        )
      })}
    </>
  )
}

/** The service layout renders its own tabs into the bar (it knows the role and the source type). */
const TabsTarget = React.createContext<HTMLElement | null>(null)

export function ScopeTabs({ label, children }: { label: string; children: React.ReactNode }) {
  const el = React.useContext(TabsTarget)
  if (!el) return null
  return createPortal(
    <nav aria-label={label} className="flex h-full min-w-0 items-stretch">
      {children}
    </nav>,
    el,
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

export function AppShell({ org, children }: { org: string; children: React.ReactNode }) {
  const functionsPage = useRouterState({ select: (state) => /^\/o\/[^/]+\/projects\/[^/]+\/functions\/?$/.test(state.location.pathname) })
  const t = useT()
  const me = useMe()
  const { project, service } = useScope(org)
  const [cmd, setCmd] = React.useState(false)
  const [drawer, setDrawer] = React.useState(false)
  const [tabsEl, setTabsEl] = React.useState<HTMLElement | null>(null)
  const orgTabs = useOrgTabs(org)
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

  // The function editor owns its navigation and scrolling. Keeping it outside the normal
  // page column gives the code, file tree and debugger the full available viewport.
  if (functionsPage) return (
    <div className="flex h-dvh min-h-0 min-w-0 flex-col overflow-hidden bg-surface" data-worker-shell="">
      <TabsTarget.Provider value={null}>
        <main id="content" className="flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden">
          {children}
        </main>
      </TabsTarget.Provider>
      <CommandMenu org={org} open={cmd} onOpenChange={setCmd} />
    </div>
  )

  return (
    <div className="flex min-h-dvh flex-col">
      <header className="bg-bg">
        <div className="flex h-16 items-center gap-1 px-3 sm:px-5">
          <Link to="/o/$org" params={{ org }} className="mr-0.5 shrink-0 rounded-[7px]" aria-label="Berth">
            <Logo className="size-6" />
          </Link>
          <div className="flex min-w-0 flex-1 items-center">
            <Slash />
            <OrgCrumb org={org} />
            {/* Phones get the full path in the menu; on a service page between sm and md the
                service switcher wins the room and the page header links back to the project. */}
            {project && (
              <span className={cn('flex min-w-0 items-center', service ? 'max-md:hidden' : 'max-sm:hidden')}>
                <Slash />
                <ProjectCrumb org={org} project={project} current={!service} />
              </span>
            )}
            {project && service && (
              <span className="flex min-w-0 items-center max-sm:hidden">
                <Slash />
                <ServiceCrumb org={org} project={project} service={service} />
              </span>
            )}
          </div>
          <div className="flex shrink-0 items-center gap-2">
            <button
              type="button"
              onClick={() => setCmd(true)}
              aria-label={t.nav.searchLabel}
              className="hidden h-8 w-56 items-center gap-2 rounded-full border border-border-light bg-surface pl-3 pr-1.5 text-left text-sm text-helper shadow-xs transition-colors hover:border-border hover:text-description lg:flex"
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
                <D.Overlay className="fixed inset-0 z-40 bg-overlay data-[state=open]:animate-fade-in" />
                <D.Content className="fixed inset-x-0 top-0 z-50 max-h-dvh overflow-y-auto rounded-b-xl bg-surface p-3 pb-4 shadow-modal outline-none data-[state=open]:animate-pop-in">
                  <D.Title className="sr-only">{t.nav.menu}</D.Title>
                  <D.Description className="sr-only">{t.nav.menu}</D.Description>
                  <div className="flex items-center justify-between px-1 pb-2">
                    <Lockup />
                    <D.Close className="grid size-8 place-items-center rounded-full text-subtitle hover:bg-tertiary-hover" aria-label={t.common.close}>
                      <X className="size-4" />
                    </D.Close>
                  </div>
                  <div className="flex items-center gap-2.5 rounded-lg border border-border-light bg-fill-weak p-2.5">
                    <Avatar name={me.user.name} />
                    <div className="min-w-0 flex-1">
                      <div className="truncate text-base font-medium text-title">{me.user.name}</div>
                      <div className="truncate font-mono text-xs text-description">{me.user.email}</div>
                    </div>
                  </div>
                  <DrawerScope org={org} project={project} service={service} onNavigate={() => setDrawer(false)} />
                  <div className="mt-3 flex items-center gap-2 border-t border-border-light px-1 pt-3">
                    <span className="flex-1 text-base text-subtitle">{t.common.theme}</span>
                    <ThemeToggle />
                    <LangToggle />
                  </div>
                  <Button variant="secondary" className="mt-3 w-full" onClick={() => logout.mutate()}>
                    <LogOut />
                    {t.auth.logout}
                  </Button>
                </D.Content>
              </D.Portal>
            </D.Root>
          </div>
        </div>
      </header>
      <div className="sticky top-0 z-30 border-b border-border-light bg-[color-mix(in_oklab,var(--bg)_97%,transparent)]">
        <div className="flex h-11 items-stretch overflow-x-auto px-2 scrollbar-none sm:px-4">
          {service ? (
            <span ref={setTabsEl} className="contents" />
          ) : project ? (
            <nav aria-label={t.nav.services} className="flex items-stretch">
              <ProjectTabs org={org} project={project} />
            </nav>
          ) : (
            <nav aria-label={current?.org.name ?? 'Berth'} className="flex items-stretch">
              <TabLinks org={org} items={orgTabs} />
            </nav>
          )}
        </div>
      </div>
      <TabsTarget.Provider value={tabsEl}>
        <main id="content" className={cn(containerCls, 'flex min-w-0 flex-1 animate-reveal flex-col gap-6 pb-16 pt-8 max-sm:pt-6')}>
          <UpdateBanner org={org} />
          {children}
        </main>
      </TabsTarget.Provider>
      <CommandMenu org={org} open={cmd} onOpenChange={setCmd} />
    </div>
  )
}

export function FullPageSkeleton() {
  return (
    <div className="min-h-dvh">
      <div className="flex h-16 items-center gap-3 px-5">
        <Logo className="size-6 opacity-40" />
        <Skeleton className="h-3.5 w-32" />
      </div>
      <div className="flex h-11 items-center gap-6 border-b border-border-light px-6">
        {[0, 1, 2, 3].map((i) => (
          <Skeleton key={i} className="h-3 w-14" />
        ))}
      </div>
      <div className={cn(containerCls, 'pt-8')}>
        <PageSkeleton />
      </div>
    </div>
  )
}

export function PageSkeleton() {
  return (
    <div>
      <Skeleton className="h-7 w-48" />
      <Skeleton className="mt-3 h-3.5 w-80 max-w-full" />
      <div className="mt-8 grid gap-4 sm:grid-cols-2 lg:grid-cols-3">
        {[0, 1, 2].map((i) => (
          <div key={i} className="h-36 animate-skeleton rounded-lg border border-border-light bg-fill-weak" />
        ))}
      </div>
    </div>
  )
}

/**
 * Sign-in and first-run setup: one centered card on a soft warm glow, the lockup above it,
 * language and theme in the corner.
 */
export function AuthLayout({ children }: { children: React.ReactNode }) {
  const t = useT()
  return (
    <div className="relative isolate flex min-h-dvh flex-col overflow-hidden bg-bg">
      <div
        aria-hidden
        className="pointer-events-none absolute inset-x-0 top-0 -z-10 h-[520px] bg-[radial-gradient(60%_70%_at_50%_0%,var(--bg-medium),transparent_75%)]"
      />
      <div className="flex h-16 shrink-0 items-center justify-between gap-3 px-4 sm:px-6">
        <Lockup />
        <div className="flex items-center gap-2">
          <LangToggle />
          <ThemeToggle />
        </div>
      </div>
      <main className="flex flex-1 flex-col items-center px-4 pb-10 pt-6 sm:justify-center sm:pb-16 sm:pt-0">
        <div className="w-full max-w-[420px] animate-reveal rounded-2xl border border-border-light bg-surface px-5 py-7 shadow-hero sm:px-9 sm:py-9">
          {children}
        </div>
        <p className="mt-6 text-center font-desc text-xs text-description">{t.app.tagline}</p>
      </main>
    </div>
  )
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
