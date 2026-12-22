import * as React from 'react'
import { Link, Outlet, useRouterState } from '@tanstack/react-router'
import { keepPreviousData, useQuery } from '@tanstack/react-query'
import { Dialog as D } from 'radix-ui'
import { FileWarning, Menu as MenuIcon, X } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { EmptyState, Skeleton } from '@/components/ui/feedback'
import { ErrorState, Lockup } from '@/components/common'
import { LangToggle, ThemeToggle } from '@/components/prefs-toggles'
import { useLang } from '@/i18n'
import { useDocsText } from '@/i18n/docs'
import { DocsDataError, docsQueries, isSearchShortcut } from '@/lib/docs'
import { DocsDataProvider } from './docs-context'
import { DocsNav } from './docs-nav'

/**
 * The frame of every /docs page: header, left nav and the slot for the page. The pages are
 * public, so nothing here asks for a session. The command table and the guides load once here;
 * a page itself adds the one command file it shows.
 */
export function DocsShell() {
  const t = useDocsText()
  const lang = useLang()
  const commands = useQuery(docsQueries.commands())
  const guides = useQuery({ ...docsQueries.guides(lang), placeholderData: keepPreviousData })
  const pathname = useRouterState({ select: (s) => s.location.pathname })
  const [query, setQuery] = React.useState('')
  const [menu, setMenu] = React.useState(false)
  const sidebarInput = React.useRef<HTMLInputElement>(null)
  const drawerInput = React.useRef<HTMLInputElement>(null)

  // "/" focuses the search field: the sidebar's when it is on screen, else the menu's.
  React.useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (!isSearchShortcut(e)) return
      const side = sidebarInput.current
      if (side && side.offsetParent !== null) {
        e.preventDefault()
        side.focus()
      } else {
        e.preventDefault()
        setMenu(true)
      }
    }
    document.addEventListener('keydown', onKey)
    return () => document.removeEventListener('keydown', onKey)
  }, [])

  const data = commands.data && guides.data ? { commands: commands.data, guides: guides.data } : null
  const failed = commands.error ?? guides.error
  const nav = data && (
    <DocsNav commands={data.commands} guides={data.guides} query={query} onQuery={setQuery} pathname={pathname} inputRef={sidebarInput} />
  )

  return (
    <div className="min-h-dvh bg-bg text-body">
      <header className="border-b border-border-light">
        <div className="mx-auto flex min-h-14 w-full max-w-[1320px] items-center justify-between gap-3 px-4 py-2 sm:px-8">
          <div className="flex min-w-0 items-center gap-3">
            <Link to="/" aria-label={t.home} className="-mx-1 flex min-h-11 items-center gap-2 rounded-sm px-1 text-title hover:text-subtitle focus-visible:outline-none focus-visible:shadow-[0_0_0_2px_var(--bg),0_0_0_4px_var(--focus)]">
              <Lockup />
              <span className="whitespace-nowrap text-lg text-description max-sm:hidden">{t.docs}</span>
            </Link>
          </div>
          <div className="flex shrink-0 items-center gap-2 sm:gap-3">
            <Link to="/templates" className="hidden min-h-11 items-center rounded-sm px-1 text-sm text-subtitle hover:text-title sm:inline-flex">
              {t.templates}
            </Link>
            <Link to="/benchmark" className="hidden min-h-11 items-center rounded-sm px-1 text-sm text-subtitle hover:text-title sm:inline-flex">
              {t.benchmark}
            </Link>
            <a href="/llms.txt" className="hidden min-h-11 items-center rounded-sm px-1 font-mono text-sm text-subtitle hover:text-title sm:inline-flex">
              llms.txt
            </a>
            <LangToggle className="max-sm:size-11" />
            <ThemeToggle className="max-sm:size-11" />
            <Button asChild variant="primary" size="md" className="max-sm:h-11">
              <Link to="/console">{t.console}</Link>
            </Button>
            <D.Root open={menu} onOpenChange={setMenu}>
              <D.Trigger asChild>
                <button
                  type="button"
                  aria-label={t.openMenu}
                  className="grid size-11 shrink-0 place-items-center rounded-full border border-border-light bg-surface text-subtitle shadow-xs transition-colors hover:bg-fill-weak hover:text-title lg:hidden"
                >
                  <MenuIcon className="size-4" strokeWidth={1.8} />
                </button>
              </D.Trigger>
              <D.Portal>
                <D.Overlay className="fixed inset-0 z-40 bg-overlay data-[state=open]:animate-fade-in data-[state=closed]:animate-fade-out motion-reduce:data-[state=open]:animate-none motion-reduce:data-[state=closed]:animate-none" />
                <D.Content
                  onOpenAutoFocus={(e) => {
                    // Opened with "/": the search field gets the focus, not the close button.
                    if (drawerInput.current) {
                      e.preventDefault()
                      drawerInput.current.focus()
                    }
                  }}
                  className="fixed inset-x-0 top-0 z-50 max-h-dvh overflow-y-auto rounded-b-xl bg-surface p-3 pb-4 shadow-modal outline-none data-[state=open]:animate-sheet-down data-[state=closed]:animate-sheet-up motion-reduce:data-[state=open]:animate-none motion-reduce:data-[state=closed]:animate-none"
                >
                  <D.Title className="sr-only">{t.menu}</D.Title>
                  <D.Description className="sr-only">{t.navLabel}</D.Description>
                  <div className="flex items-center justify-between px-1 pb-3">
                    <Lockup />
                    <D.Close className="grid size-11 place-items-center rounded-full text-subtitle hover:bg-tertiary-hover" aria-label={t.closeMenu}>
                      <X className="size-4" />
                    </D.Close>
                  </div>
                  {data && (
                    <DocsNav commands={data.commands} guides={data.guides} query={query} onQuery={setQuery} pathname={pathname} inputRef={drawerInput} onNavigate={() => setMenu(false)} />
                  )}
                </D.Content>
              </D.Portal>
            </D.Root>
          </div>
        </div>
      </header>

      {failed ? (
        <div className="mx-auto w-full max-w-[1320px] px-4 py-16 sm:px-8">
          {failed instanceof DocsDataError ? (
            <EmptyState
              icon={FileWarning}
              title={t.missingTitle}
              body={t.missingBody}
              action={
                <Button variant="secondary" onClick={() => void Promise.all([commands.refetch(), guides.refetch()])}>
                  {t.retry}
                </Button>
              }
            />
          ) : (
            <ErrorState error={failed} onRetry={() => void Promise.all([commands.refetch(), guides.refetch()])} />
          )}
        </div>
      ) : (
        <div className="mx-auto grid w-full max-w-[1320px] grid-cols-1 items-start gap-x-14 gap-y-8 px-4 pb-16 pt-8 sm:px-8 lg:grid-cols-[220px_minmax(0,1fr)] xl:grid-cols-[240px_minmax(0,1fr)_200px]">
          <div className="hidden min-w-0 lg:sticky lg:top-6 lg:col-start-1 lg:row-span-2 lg:row-start-1 lg:block lg:max-h-[calc(100dvh-3rem)] lg:overflow-y-auto xl:row-span-1">{nav ?? <NavSkeleton />}</div>
          {data ? (
            <DocsDataProvider value={data}>
              <Outlet />
            </DocsDataProvider>
          ) : (
            <PageSkeleton />
          )}
        </div>
      )}

      <footer className="border-t border-border-light">
        <div className="mx-auto flex w-full max-w-[1320px] flex-wrap items-center justify-between gap-x-6 gap-y-1 px-4 py-4 sm:px-8">
          <Lockup size="sm" className="text-subtitle" />
          <span className="inline-flex flex-wrap items-center gap-x-6 gap-y-1 text-sm">
            <Link to="/benchmark" className="inline-flex min-h-11 items-center rounded-xs text-subtitle hover:text-title">
              {t.benchmark}
            </Link>
            <a href="https://github.com/evumi/berth" target="_blank" rel="noreferrer" className="inline-flex min-h-11 items-center rounded-xs text-subtitle hover:text-title">
              {t.github}
            </a>
            <a href="https://github.com/evumi/berth/issues" target="_blank" rel="noreferrer" className="inline-flex min-h-11 items-center rounded-xs text-subtitle hover:text-title">
              {t.issues}
            </a>
          </span>
        </div>
      </footer>
    </div>
  )
}

function NavSkeleton() {
  return (
    <div className="flex flex-col gap-3" aria-hidden>
      <Skeleton className="h-10 w-full rounded-sm" />
      {[0, 1, 2, 3, 4, 5].map((i) => (
        <Skeleton key={i} className="h-5 w-3/4" />
      ))}
    </div>
  )
}

function PageSkeleton() {
  return (
    <div className="flex min-w-0 flex-col gap-4 lg:col-start-2 lg:row-start-1" aria-hidden>
      <Skeleton className="h-9 w-1/2" />
      <Skeleton className="h-5 w-3/4" />
      <Skeleton className="h-40 w-full rounded-lg" />
    </div>
  )
}
