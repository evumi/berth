import { Outlet, createFileRoute, redirect } from '@tanstack/react-router'
import { q } from '@/lib/queries'
import { AppShell } from '@/components/shell'
import { RoutePending } from '@/components/landing/skeleton'

export const Route = createFileRoute('/o/$org')({
  beforeLoad: async ({ context, params, location }) => {
    const me = await context.queryClient.ensureQueryData(q.me())
    if (!me) throw redirect({ to: '/login', search: { next: location.href } })
    if (!me.orgs.some((m) => m.org.id === params.org)) {
      const first = me.orgs[0]
      if (first) throw redirect({ to: '/o/$org', params: { org: first.org.id } })
      throw redirect({ to: '/console' })
    }
  },
  pendingComponent: RoutePending,
  component: OrgLayout,
})

function OrgLayout() {
  const { org } = Route.useParams()
  return (
    <AppShell org={org}>
      <Outlet />
    </AppShell>
  )
}
