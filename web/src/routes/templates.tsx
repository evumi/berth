import * as React from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { HomePending, RoutePending, markHome } from '@/components/landing/skeleton'

// Public: template catalog never asks for a session and stays out of the console bundle.
const PublicTemplatesPage = React.lazy(() => import('@/components/templates/public-templates'))

export const Route = createFileRoute('/templates')({
  validateSearch: (search: Record<string, unknown>): { t?: string } => ({
    t: typeof search.t === 'string' && search.t.trim() ? search.t.trim() : undefined,
  }),
  beforeLoad: () => {
    markHome()
  },
  head: () => ({ meta: [{ title: 'Berth Templates' }] }),
  pendingComponent: RoutePending,
  component: Templates,
})

function Templates() {
  const { t } = Route.useSearch()
  const navigate = Route.useNavigate()
  const onSelectSlug = React.useCallback(
    (slug: string | null) => {
      void navigate({
        to: '/templates',
        search: slug ? { t: slug } : {},
        replace: true,
      })
    },
    [navigate],
  )
  return (
    <React.Suspense fallback={<HomePending />}>
      <PublicTemplatesPage selectedSlug={t ?? null} onSelectSlug={onSelectSlug} />
    </React.Suspense>
  )
}
