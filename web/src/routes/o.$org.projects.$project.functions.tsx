import { createFileRoute } from '@tanstack/react-router'
import { WorkerWorkspace } from '@/components/worker/workspace'
import { pageDefaults } from '@/components/route-defaults'
import { q } from '@/lib/queries'

export const Route = createFileRoute('/o/$org/projects/$project/functions')({
  loader: ({ context: { queryClient }, params: { org, project } }) => queryClient.ensureQueryData(q.project(org, project)),
  ...pageDefaults,
  component: FunctionsPage,
})
function FunctionsPage() {
  const { org, project } = Route.useParams()
  return <WorkerWorkspace org={org} project={project} />
}
