import { createFileRoute } from '@tanstack/react-router'
import { BrowserCheckSettings } from '@/components/browser-check-settings'
import { pageDefaults } from '@/components/route-defaults'
import type { BrowserCheckEnv } from '@/lib/browser-check'

export const Route = createFileRoute('/o/$org/projects/$project/settings/browser-check')({
  ...pageDefaults,
  validateSearch: (s: Record<string, unknown>): { env?: 'previews' } => (s.env === 'previews' ? { env: 'previews' } : {}),
  component: BrowserCheckPage,
})

function BrowserCheckPage() {
  const { org, project } = Route.useParams()
  const env: BrowserCheckEnv = Route.useSearch().env ?? 'production'
  const navigate = Route.useNavigate()
  return <BrowserCheckSettings org={org} project={project} env={env} onEnv={(next) => void navigate({ search: next === 'previews' ? { env: next } : {}, replace: true })} />
}
