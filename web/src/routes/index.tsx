import * as React from 'react'
import { createFileRoute, redirect } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { q } from '@/lib/queries'
import { NoOrgScreen } from '@/components/shell'
import { HomePending, RoutePending, markHome } from '@/components/landing/skeleton'

// The landing page is a separate chunk: signed-in users never download it.
const Landing = React.lazy(() => import('@/components/landing/landing'))

export const Route = createFileRoute('/')({
  beforeLoad: async ({ context }) => {
    markHome()
    const me = await context.queryClient.ensureQueryData(q.me())
    if (!me) {
      const s = await context.queryClient.ensureQueryData(q.setup())
      if (s.needs_setup) throw redirect({ to: '/setup' })
      return
    }
    const first = me.orgs[0]
    if (first) throw redirect({ to: '/o/$org', params: { org: first.org.id } })
  },
  pendingComponent: RoutePending,
  component: Home,
})

function Home() {
  const me = useQuery(q.me())
  // Signed in but not a member of any team yet.
  if (me.data) return <NoOrgScreen />
  // Signed out: the public landing page.
  return (
    <React.Suspense fallback={<HomePending />}>
      <Landing />
    </React.Suspense>
  )
}
