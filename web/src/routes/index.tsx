import * as React from 'react'
import { createFileRoute, redirect } from '@tanstack/react-router'
import { q } from '@/lib/queries'
import { HomePending, RoutePending, markHome } from '@/components/landing/skeleton'

// Keep the landing page out of the console bundle.
const Landing = React.lazy(() => import('@/components/landing/landing'))

export const Route = createFileRoute('/')({
  beforeLoad: async ({ context }) => {
    markHome()
    const setup = await context.queryClient.ensureQueryData(q.setup())
    if (setup.needs_setup) throw redirect({ to: '/setup' })
  },
  pendingComponent: RoutePending,
  component: Home,
})

function Home() {
  return (
    <React.Suspense fallback={<HomePending />}>
      <Landing />
    </React.Suspense>
  )
}
