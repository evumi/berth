import { createFileRoute } from '@tanstack/react-router'
import { can, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { ConfigTokenSettings } from '@/components/config-tokens'

export const Route = createFileRoute('/o/$org/projects/$project/settings/config')({
  ...pageDefaults,
  component: ConfigSettings,
})

function ConfigSettings() {
  const { org, project } = Route.useParams()
  return <ConfigTokenSettings org={org} project={project} canWrite={can(useOrgRole(org), 'member')} />
}
