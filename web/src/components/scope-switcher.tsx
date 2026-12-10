import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { Popover } from 'radix-ui'
import { ArrowRight, Check, ChevronsUpDown, Plus, Search } from 'lucide-react'
import { q } from '@/lib/queries'
import { cn } from '@/lib/utils'
import type { Me } from '@/lib/types'
import { useT } from '@/i18n'
import { Button } from './ui/button'
import { Skeleton } from './ui/feedback'

/** A flat initial mark: recognisable by letter and position, not by color. */
export function TeamMark({ name, className }: { name: string; className?: string }) {
  return (
    <span aria-hidden className={cn('grid size-6 shrink-0 place-items-center rounded-md border border-border-light bg-fill-weak text-xs font-medium text-subtitle', className)}>
      {name.slice(0, 1).toUpperCase()}
    </span>
  )
}

const rowCls = 'flex h-9 w-full min-w-0 items-center gap-2 rounded-md px-2 text-left text-base text-title outline-none transition-colors duration-100 hover:bg-fill-weak focus-visible:bg-fill-weak focus-visible:shadow-none'
const labelCls = 'flex h-7 shrink-0 items-center px-2 text-xs font-medium text-description'
const footerCls = 'flex h-9 w-full min-w-0 items-center gap-2 rounded-md px-2 text-left text-base text-subtitle outline-none transition-colors duration-100 hover:bg-fill-weak hover:text-title focus-visible:bg-fill-weak focus-visible:shadow-none'

function PaneSearch({ label, value, onChange, autoFocus }: { label: string; value: string; onChange: (value: string) => void; autoFocus?: boolean }) {
  return (
    <label className="flex h-11 shrink-0 items-center gap-2 border-b border-border-light px-3.5 text-helper focus-within:text-subtitle">
      <Search aria-hidden className="size-4 shrink-0" />
      <input type="search" aria-label={label} placeholder={label} value={value} autoFocus={autoFocus} onChange={(event) => onChange(event.target.value)}
        className="h-full min-w-0 flex-1 bg-transparent text-base text-title outline-none placeholder:text-helper focus-visible:shadow-none [&::-webkit-search-cancel-button]:hidden" />
    </label>
  )
}

/**
 * Team → project switcher, after Vercel's: teams on the left, the hovered (or focused) team's
 * projects on the right, each column with its own filter. Nothing navigates until a row is picked.
 */
export function ScopeSwitcher({ org, project, compact, orgs, onCreateOrg }: {
  org: string; project?: string; service?: string; compact: boolean
  orgs: Me['orgs']; onCreateOrg?: () => void
}) {
  const t = useT()
  const [open, setOpen] = React.useState(false)
  const [selectedOrg, setSelectedOrg] = React.useState(org)
  const [teamFilter, setTeamFilter] = React.useState('')
  const [filter, setFilter] = React.useState('')
  const hover = React.useRef<number | undefined>(undefined)
  const currentProjects = useQuery(q.projects(org))
  const projects = useQuery({ ...q.projects(selectedOrg), enabled: open })
  const team = orgs.find((item) => item.org.id === org)?.org.name ?? 'Berth'
  const selectedTeam = orgs.find((item) => item.org.id === selectedOrg)?.org.name ?? team
  const projectName = currentProjects.data?.items.find((item) => item.id === project)?.name
  const teamNeedle = teamFilter.trim().toLocaleLowerCase()
  const teams = orgs.filter((item) => item.org.name.toLocaleLowerCase().includes(teamNeedle))
  const needle = filter.trim().toLocaleLowerCase()
  const shown = projects.data?.items.filter((item) => item.name.toLocaleLowerCase().includes(needle)) ?? []
  const here = selectedOrg === org
  const close = () => setOpen(false)
  const preview = (id: string) => {
    window.clearTimeout(hover.current)
    if (id !== selectedOrg) { setSelectedOrg(id); setFilter('') }
  }
  // A short delay keeps a diagonal mouse path to the projects column from flicking through teams.
  const previewSoon = (id: string) => {
    window.clearTimeout(hover.current)
    hover.current = window.setTimeout(() => preview(id), 120)
  }
  React.useEffect(() => () => window.clearTimeout(hover.current), [])

  return <Popover.Root open={open} onOpenChange={(value) => {
    setOpen(value)
    if (value) { setSelectedOrg(org); setTeamFilter(''); setFilter('') }
  }}>
    <Popover.Trigger asChild>
      <button type="button" aria-label={t.nav.scope} title={`${team} · ${projectName ?? t.nav.allProjects}`}
        className={cn('group flex min-h-12 w-full min-w-0 items-center gap-2.5 rounded-lg px-2 py-1.5 text-left transition-colors duration-100 hover:bg-fill-weak data-[state=open]:bg-fill-weak overflow-hidden')}>
        {/* The text stays mounted in the rail so the sidebar can fade and clip it (.scope-label). */}
        <TeamMark name={team} />
        <span className="scope-label min-w-0 flex-1" aria-hidden={compact || undefined}>
          <span className="block truncate text-xs leading-4 text-description">{team}</span>
          <span className="block truncate text-base font-medium leading-5 text-title">{projectName ?? t.nav.allProjects}</span>
        </span>
        <ChevronsUpDown aria-hidden className="scope-label size-4 shrink-0 text-helper group-hover:text-subtitle" />
      </button>
    </Popover.Trigger>
    <Popover.Portal>
      <Popover.Content aria-label={t.nav.scope} side="right" align="start" sideOffset={12} alignOffset={-4} collisionPadding={12}
        onOpenAutoFocus={(event) => event.preventDefault()}
        className="z-[60] flex h-[min(400px,var(--radix-popover-content-available-height))] w-[34rem] max-w-[calc(100vw-24px)] overflow-hidden rounded-xl border border-border-light bg-surface-medium text-body shadow-popover outline-none data-[state=open]:animate-pop-in focus-visible:shadow-popover motion-reduce:animate-none">
        {/* Teams */}
        <div className="flex w-[44%] shrink-0 flex-col border-r border-border-light" onPointerLeave={() => window.clearTimeout(hover.current)}>
          <PaneSearch label={t.nav.findTeam} value={teamFilter} onChange={setTeamFilter} />
          <div className="min-h-0 flex-1 overflow-y-auto p-1.5">
            <p className={labelCls}>{t.nav.teams}</p>
            <ul aria-label={t.nav.switchOrg} className="flex flex-col gap-0.5">
              {teams.length === 0 && <li className="px-2 py-2 font-desc text-sm text-description">{t.nav.noTeamMatch}</li>}
              {teams.map((item) => {
                const active = item.org.id === selectedOrg
                return <li key={item.org.id}>
                  <button type="button" aria-label={item.org.name} aria-current={active ? 'true' : undefined}
                    onPointerEnter={() => previewSoon(item.org.id)} onFocus={() => preview(item.org.id)} onClick={() => preview(item.org.id)}
                    className={cn(rowCls, active && 'bg-fill-weak')}>
                    <TeamMark name={item.org.name} className="size-5 rounded-[5px] text-[10px]" />
                    <span className="min-w-0 flex-1 truncate">{item.org.name}</span>
                    {item.org.id === org && <Check aria-hidden className="size-4 shrink-0 text-title" strokeWidth={1.8} />}
                  </button>
                </li>
              })}
            </ul>
          </div>
          {onCreateOrg && (
            <div className="shrink-0 border-t border-border-light p-1.5">
              <button type="button" onClick={() => { close(); onCreateOrg() }} className={footerCls}>
                <Plus aria-hidden className="size-4 shrink-0" />{t.nav.newOrg}
              </button>
            </div>
          )}
        </div>

        {/* Projects of the previewed team */}
        <div className="flex min-w-0 flex-1 flex-col">
          <PaneSearch label={t.projects.search} value={filter} onChange={setFilter} />
          <div aria-label={`${selectedTeam} ${t.nav.projects}`} className="flex min-h-0 flex-1 flex-col gap-0.5 overflow-y-auto p-1.5">
            <p className={labelCls}>{t.nav.projects}</p>
            {projects.isPending ? <div role="status" aria-label={t.common.loading} className="flex flex-col gap-1">{[0, 1, 2].map(i => <div key={i} className="flex h-9 items-center gap-2 px-2"><Skeleton className="size-4 shrink-0" /><Skeleton className="h-3.5 w-32" /></div>)}</div>
              : projects.isError ? <Button size="sm" variant="ghost" className="self-start" onClick={() => void projects.refetch()}>{t.common.retry}</Button>
              : shown.length === 0 ? <p className="px-2 py-2 font-desc text-sm text-description">{filter ? t.projects.noMatch : t.projects.emptyTitle}</p>
              : shown.map((entry) => {
                const current = here && entry.id === project
                return <Link key={entry.id} to="/o/$org/projects/$project" params={{ org: selectedOrg, project: entry.id }} onClick={close}
                  aria-current={current ? 'page' : undefined} className={cn(rowCls, 'shrink-0', current && 'bg-fill-weak')}>
                  <TeamMark name={entry.name} className="size-5 rounded-full text-[10px]" />
                  <span className="min-w-0 flex-1 truncate">{entry.name}</span>
                  {current && <Check aria-hidden className="size-4 shrink-0 text-title" strokeWidth={1.8} />}
                </Link>
              })}
          </div>
          <div className="shrink-0 border-t border-border-light p-1.5">
            <Link to="/o/$org" params={{ org: selectedOrg }} onClick={close} className={footerCls}>
              <span className="min-w-0 flex-1 truncate">{t.nav.allProjects}</span>
              <ArrowRight aria-hidden className="size-4 shrink-0" />
            </Link>
          </div>
        </div>
      </Popover.Content>
    </Popover.Portal>
  </Popover.Root>
}
