import { createFileRoute, redirect } from '@tanstack/react-router'
import { q } from '@/lib/queries'
import { cliAuthorizeSearch } from '@/lib/cli-auth'
import { AuthSkeleton } from '@/components/auth-skeleton'
import { CliAuthorizePage } from '@/components/cli-authorize'

// The Berth CLI's sign-in page: device codes (`berth auth login` prints this URL) and browser
// sign-ins (the panel redirects here with ?request=).
export const Route = createFileRoute('/cli/authorize')({
  validateSearch: cliAuthorizeSearch,
  beforeLoad: async ({ context, location }) => {
    const me = await context.queryClient.ensureQueryData(q.me())
    // Back to this exact URL (with ?request= or ?code=) after signing in.
    if (!me) throw redirect({ to: '/login', search: { next: location.href } })
  },
  pendingComponent: AuthSkeleton,
  component: CliAuthorize,
})

function CliAuthorize() {
  const { request, code } = Route.useSearch()
  return <CliAuthorizePage request={request} code={code} />
}
