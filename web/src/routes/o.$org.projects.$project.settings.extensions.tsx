import { createFileRoute } from '@tanstack/react-router'
import { ProjectMoeSettings } from '@/components/moe-settings'
import { pageDefaults } from '@/components/route-defaults'

export const Route = createFileRoute('/o/$org/projects/$project/settings/extensions')({
 ...pageDefaults,
 component: ExtensionsPage,
})
function ExtensionsPage() {
 const { org, project } = Route.useParams()
 return <ProjectMoeSettings org={org} project={project} />
}
