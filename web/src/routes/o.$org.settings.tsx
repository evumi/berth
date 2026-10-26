import { Link, Outlet, createFileRoute, useRouterState } from '@tanstack/react-router'
import { cn } from '@/lib/utils'
import { useT } from '@/i18n'
import { PageHeader } from '@/components/common'

export const Route = createFileRoute('/o/$org/settings')({
  component: SettingsLayout,
})

const TABS = [
  { to: '/o/$org/settings', key: 'general', exact: true },
  { to: '/o/$org/settings/notifications', key: 'notifications' },
  { to: '/o/$org/settings/backups', key: 'backups' },
] as const

// Settings: a sub-nav on the left (a scrolling row of pills on phones), the sections on the right.
function SettingsLayout() {
  const t = useT()
  const { org } = Route.useParams()
  const path = useRouterState({ select: (s) => s.location.pathname })
  const isActive = (tab: (typeof TABS)[number]) => {
    const href = tab.to.replace('$org', org)
    return 'exact' in tab ? path === href || path === href + '/' : path.startsWith(href)
  }
  return (
    <>
      <PageHeader title={t.orgSettings.title} />
      <div className="flex min-w-0 flex-col gap-6 lg:flex-row lg:gap-10">
        <nav
          aria-label={t.orgSettings.title}
          className="-mx-4 flex shrink-0 gap-1.5 overflow-x-auto px-4 scrollbar-none sm:mx-0 sm:px-0 lg:sticky lg:top-[68px] lg:w-52 lg:flex-col lg:gap-0.5 lg:self-start"
        >
          {TABS.map((tab) => {
            const active = isActive(tab)
            return (
              <Link
                key={tab.key}
                to={tab.to}
                params={{ org }}
                aria-current={active ? 'page' : undefined}
                className={cn(
                  'flex h-9 shrink-0 items-center whitespace-nowrap rounded-full px-3 text-base font-medium text-subtitle transition-colors hover:bg-fill-weak hover:text-title max-lg:border max-lg:border-border-light',
                  active && 'bg-fill text-title hover:bg-fill max-lg:border-transparent',
                )}
              >
                {t.orgSettings.tabs[tab.key]}
              </Link>
            )
          })}
        </nav>
        <div className="flex min-w-0 flex-1 flex-col gap-6">
          <Outlet />
        </div>
      </div>
    </>
  )
}
