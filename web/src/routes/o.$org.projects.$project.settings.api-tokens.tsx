import { createFileRoute } from '@tanstack/react-router'
import { can, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { ApiTokenSettings } from '@/components/api-tokens'

export const Route = createFileRoute('/o/$org/projects/$project/settings/api-tokens')({
  ...pageDefaults,
  component: ApiTokensPage,
})

function ApiTokensPage() {
  const { org, project } = Route.useParams()
  const canWrite = can(useOrgRole(org), 'member')
  return <ApiTokenSettings org={org} project={project} canWrite={canWrite} />
}
