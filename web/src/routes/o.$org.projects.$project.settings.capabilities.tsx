import { createFileRoute } from '@tanstack/react-router'
import { useSuspenseQuery } from '@tanstack/react-query'
import { q } from '@/lib/queries'
import { can, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { CapabilitiesSettings } from '@/components/capabilities'

export const Route = createFileRoute('/o/$org/projects/$project/settings/capabilities')({
  ...pageDefaults,
  component: CapabilitiesPage,
})

function CapabilitiesPage() {
  const { org, project } = Route.useParams()
  const role = useOrgRole(org)
  const canWrite = can(role, 'member')
  const { data } = useSuspenseQuery(q.project(org, project))
  return <CapabilitiesSettings org={org} project={project} projectName={data.name} canWrite={canWrite} isOwner={can(role, 'owner')} />
}
