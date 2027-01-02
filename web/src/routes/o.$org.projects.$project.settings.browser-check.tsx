import { createFileRoute } from '@tanstack/react-router'
import { BrowserCheckSettings, type BrowserCheckTab } from '@/components/browser-check-settings'
import { pageDefaults } from '@/components/route-defaults'
import type { BrowserCheckEnv } from '@/lib/browser-check'

export const Route = createFileRoute('/o/$org/projects/$project/settings/browser-check')({
  ...pageDefaults,
  validateSearch: (s: Record<string, unknown>): { env?: 'previews'; tab?: 'records' } => ({ ...(s.env === 'previews' && { env: 'previews' as const }), ...(s.tab === 'records' && { tab: 'records' as const }) }),
  component: BrowserCheckPage,
})

function BrowserCheckPage() {
  const { org, project } = Route.useParams()
  const search = Route.useSearch()
  const env: BrowserCheckEnv = search.env ?? 'production'
  const tab: BrowserCheckTab = search.tab ?? 'settings'
  const navigate = Route.useNavigate()
  const to = (nextEnv: BrowserCheckEnv, nextTab: BrowserCheckTab) => ({
    ...(nextEnv === 'previews' && { env: nextEnv }),
    ...(nextTab === 'records' && { tab: nextTab }),
  })
  return <BrowserCheckSettings org={org} project={project} env={env} tab={tab}
    onEnv={(next) => void navigate({ search: to(next, tab), replace: true })}
    onTab={(next) => void navigate({ search: to(env, next) })} />
}
