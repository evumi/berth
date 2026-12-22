import { createFileRoute, redirect } from '@tanstack/react-router'
import { FullPageSkeleton } from '@/components/page-skeleton'
import { NoOrgScreen } from '@/components/shell'
import { q } from '@/lib/queries'

export const Route = createFileRoute('/console')({
  beforeLoad: async ({ context }) => {
    const me = await context.queryClient.ensureQueryData(q.me())
    if (!me) throw redirect({ to: '/login' })
    const first = me.orgs[0]
    if (first) throw redirect({ to: '/o/$org', params: { org: first.org.id } })
  },
  pendingComponent: FullPageSkeleton,
  component: NoOrgScreen,
})
