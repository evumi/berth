import { Link, Outlet, createFileRoute, useRouterState } from '@tanstack/react-router'
import { cn } from '@/lib/utils'
import { q } from '@/lib/queries'
import { useT } from '@/i18n'
import { PageHeader } from '@/components/common'
import { pageDefaults } from '@/components/route-defaults'

export const Route = createFileRoute('/o/$org/projects/$project/settings')({
  loader: ({ context: { queryClient: qc }, params: { org, project } }) =>
    Promise.all([qc.ensureQueryData(q.project(org, project)), qc.ensureQueryData(q.environments(org, project))]),
  ...pageDefaults,
  component: ProjectSettingsLayout,
})

const SECTIONS = [
  { to: '/o/$org/projects/$project/settings', key: 'general', exact: true },
  { to: '/o/$org/projects/$project/settings/https', key: 'https' },
  { to: '/o/$org/projects/$project/settings/previews', key: 'previews' },
  { to: '/o/$org/projects/$project/settings/config', key: 'config' },
  { to: '/o/$org/projects/$project/settings/capabilities', key: 'capabilities' },
  { to: '/o/$org/projects/$project/settings/api-tokens', key: 'apiTokens' },
  { to: '/o/$org/projects/$project/settings/advanced', key: 'advanced' },
] as const

// Like the org settings: a sub-nav on the left (a scrolling row of pills on phones), the
// section on the right.
function ProjectSettingsLayout() {
  const t = useT()
  const { org, project } = Route.useParams()
  const path = useRouterState({ select: (s) => s.location.pathname.replace(/\/+$/, '') })
  return (
    <>
      <PageHeader title={t.projectSettings.title} />
      <div className="flex min-w-0 flex-col gap-6 lg:flex-row lg:gap-10">
        <nav
          aria-label={t.projectSettings.sections}
          className="-mx-4 flex shrink-0 gap-1.5 overflow-x-auto px-4 scrollbar-none sm:mx-0 sm:px-0 lg:sticky lg:top-[68px] lg:w-52 lg:flex-col lg:gap-0.5 lg:self-start"
        >
          {SECTIONS.map((s) => {
            const href = s.to.replace('$org', org).replace('$project', project)
            const active = 'exact' in s ? path === href : path === href || path.startsWith(href + '/')
            return (
              <Link
                key={s.key}
                to={s.to}
                params={{ org, project }}
                activeOptions={{ exact: 'exact' in s }}
                aria-current={active ? 'page' : undefined}
                className={cn(
                  'flex h-9 shrink-0 items-center whitespace-nowrap rounded-full px-3 text-base font-medium text-subtitle transition-colors hover:bg-fill-weak hover:text-title max-lg:border max-lg:border-border-light',
                  active && 'bg-fill text-title hover:bg-fill max-lg:border-transparent',
                )}
              >
                {t.projectSettings.nav[s.key]}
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
