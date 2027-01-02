import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { ChevronRight } from 'lucide-react'
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@/components/ui/menu'
import { IconInput } from '@/components/ui/input'
import { Kbd } from '@/components/ui/badge'
import { Search } from 'lucide-react'
import { cn } from '@/lib/utils'
import { filterGroups, shortName, type CommandsFile, type GuidesFile } from '@/lib/docs'
import { useDocsText } from '@/i18n/docs'

const linkCls =
  'flex min-h-9 min-w-0 items-center justify-between gap-3 rounded-lg px-3 py-2 text-base text-description transition-colors duration-100 hover:bg-fill-weak hover:text-title focus-visible:outline-none focus-visible:shadow-[0_0_0_2px_var(--bg),0_0_0_4px_var(--focus)] aria-[current=page]:bg-fill aria-[current=page]:font-medium aria-[current=page]:text-title max-lg:min-h-11'
// Sub pages of the plugins guide, indented under it.
const PLUGIN_GUIDES = new Set(['platform/waf', 'platform/extensions', 'platform/geo-routing', 'platform/otel'])
// Sub pages of the firewall guide, listed only while the reader is in it.
const WAF_GUIDE = 'platform/waf'
const headingCls = 'px-3 pb-1.5 pt-5 font-desc text-sm text-description first:pt-0'

export function DocsNav({
  commands,
  guides,
  query,
  onQuery,
  inputRef,
  pathname,
  onNavigate,
}: {
  commands: CommandsFile
  guides: GuidesFile
  query: string
  onQuery: (q: string) => void
  inputRef?: React.Ref<HTMLInputElement>
  pathname: string
  onNavigate?: () => void
}) {
  const t = useDocsText()
  const groups = React.useMemo(() => filterGroups(commands.groups, query), [commands, query])
  const searching = query.trim() !== ''
  const currentSlug = pathname.startsWith('/docs/commands/') ? pathname.slice('/docs/commands/'.length) : ''
  const currentGroup = commands.groups.find((g) => g.commands.some((c) => c.slug === currentSlug))?.name
  // Groups the reader opened or closed by hand; the others follow the page they are on.
  const [toggled, setToggled] = React.useState<Record<string, boolean>>({})
  const guideLink = (path: string, label: string) => (
    <Link key={path} to="/docs/$" params={{ _splat: path }} aria-current={pathname === `/docs/${path}` ? 'page' : undefined} className={cn(linkCls, PLUGIN_GUIDES.has(path) && 'pl-6', path.startsWith(`${WAF_GUIDE}-`) && 'pl-9')} onClick={onNavigate}>
      {label}
    </Link>
  )
  const sections = [
    { key: 'start', title: t.start },
    { key: 'mcp', title: t.mcp },
    { key: 'apps', title: t.apps },
    { key: 'platform', title: t.platform },
  ] as const
  return (
    <nav aria-label={t.navLabel} className="flex min-w-0 flex-col">
      <div className="relative mb-5">
        <IconInput
          ref={inputRef}
          type="search"
          inputSize="lg"
          icon={<Search />}
          value={query}
          onChange={(e) => onQuery(e.target.value)}
          placeholder={t.search}
          aria-label={t.search}
          spellCheck={false}
          autoComplete="off"
          className="pr-10 [&::-webkit-search-cancel-button]:hidden"
        />
        <span aria-hidden className="pointer-events-none absolute right-2 top-1/2 -translate-y-1/2 max-lg:hidden">
          <Kbd>/</Kbd>
        </span>
      </div>

      {!searching && (
        <>
          {sections.map((s) => {
            const items = guides.guides.filter((g) => g.section === s.key)
            return (
              <React.Fragment key={s.key}>
                <div className={headingCls}>{s.title}</div>
                {items.filter((g) => !g.path.startsWith(`${WAF_GUIDE}-`) || pathname.startsWith(`/docs/${WAF_GUIDE}`)).map((g) => guideLink(g.path, g.nav))}
              </React.Fragment>
            )
          })}
          <div className={headingCls}>{t.llms}</div>
          {['/llms.txt', '/llms-full.txt'].map((href) => (
            <a key={href} href={href} className={cn(linkCls, 'font-mono text-sm')}>
              {href}
            </a>
          ))}
        </>
      )}

      <div className={headingCls}>
        <Link to="/docs/$" params={{ _splat: 'commands' }} aria-current={pathname === '/docs/commands' ? 'page' : undefined} className="rounded-xs hover:text-title aria-[current=page]:font-medium aria-[current=page]:text-title" onClick={onNavigate}>
          {t.reference}
        </Link>
      </div>
      {groups.map((g) => {
        if (g.single) {
          const c = g.commands[0]!
          return (
            <Link key={g.name} to="/docs/$" params={{ _splat: `commands/${c.slug}` }} aria-current={c.slug === currentSlug ? 'page' : undefined} className={cn(linkCls, 'font-mono text-sm')} onClick={onNavigate}>
              {g.name}
            </Link>
          )
        }
        const open = searching || (toggled[g.name] ?? currentGroup === g.name)
        return (
          <Collapsible key={g.name} open={open} onOpenChange={(o) => setToggled((s) => ({ ...s, [g.name]: o }))}>
            <CollapsibleTrigger className={cn(linkCls, 'w-full text-left font-mono text-sm')} disabled={searching}>
              <span className="flex min-w-0 items-center gap-1.5">
                <ChevronRight className={cn('size-3.5 shrink-0 transition-transform duration-100', open && 'rotate-90')} aria-hidden />
                <span className="truncate">{g.name}</span>
              </span>
              <span className="text-xs text-description">{g.commands.length}</span>
            </CollapsibleTrigger>
            <CollapsibleContent>
              {g.commands.map((c) => (
                <Link key={c.slug} to="/docs/$" params={{ _splat: `commands/${c.slug}` }} aria-current={c.slug === currentSlug ? 'page' : undefined} className={cn(linkCls, 'pl-9 font-mono text-sm')} onClick={onNavigate}>
                  <span className="truncate">{shortName(c, g.name)}</span>
                </Link>
              ))}
            </CollapsibleContent>
          </Collapsible>
        )
      })}
      {searching && groups.length === 0 && <p className="px-3 py-2 font-desc text-base text-description">{t.noMatch}</p>}
    </nav>
  )
}
