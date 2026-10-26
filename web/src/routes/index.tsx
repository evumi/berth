import { createFileRoute, redirect } from '@tanstack/react-router'
import { q } from '@/lib/queries'
import { FullPageSkeleton, NoOrgScreen } from '@/components/shell'

export const Route = createFileRoute('/')({
  beforeLoad: async ({ context }) => {
    const me = await context.queryClient.ensureQueryData(q.me())
    if (!me) {
      const s = await context.queryClient.ensureQueryData(q.setup())
      throw redirect({ to: s.needs_setup ? '/setup' : '/login' })
    }
    const first = me.orgs[0]
    if (first) throw redirect({ to: '/o/$org', params: { org: first.org.id } })
  },
  pendingComponent: FullPageSkeleton,
  // Signed in but not a member of any team yet.
  component: NoOrgScreen,
})
