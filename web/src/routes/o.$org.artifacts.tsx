import { createFileRoute } from '@tanstack/react-router'
import { q } from '@/lib/queries'
import { Explore } from '@/components/static-site/explore'
import { pageDefaults } from '@/components/route-defaults'

export const Route = createFileRoute('/o/$org/artifacts')({
  loader: ({ context: { queryClient }, params: { org } }) =>
    Promise.all([queryClient.ensureQueryData(q.artifacts(org)), queryClient.ensureQueryData(q.projects(org))]),
  ...pageDefaults,
  component: () => <Explore {...Route.useParams()} />,
})
