import { createFileRoute, redirect } from '@tanstack/react-router'
import { WorkerWorkspace } from '@/components/worker/workspace'
import { pageDefaults } from '@/components/route-defaults'
import { q } from '@/lib/queries'

export const Route = createFileRoute('/o/$org/projects/$project/functions')({
  loader: async ({ context: { queryClient }, params: { org, project } }) => {
    const [, services] = await Promise.all([
      queryClient.ensureQueryData(q.project(org, project)),
      queryClient.ensureQueryData(q.services(org, project)),
    ])
    if (!services.items.some((service) => service.source.type === 'worker')) {
      throw redirect({ to: '/o/$org/projects/$project', params: { org, project }, replace: true })
    }
  },
  ...pageDefaults,
  component: FunctionsPage,
})
function FunctionsPage() {
  const { org, project } = Route.useParams()
  return <WorkerWorkspace org={org} project={project} />
}
