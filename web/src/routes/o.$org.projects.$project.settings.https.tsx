import { createFileRoute } from '@tanstack/react-router'
import { q } from '@/lib/queries'
import { can, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { HTTPSSettings } from '@/components/https-settings'

export const Route = createFileRoute('/o/$org/projects/$project/settings/https')({
 loader: ({context:{queryClient},params:{org,project}})=>queryClient.ensureQueryData(q.projectHTTPS(org,project)),
 ...pageDefaults, component: HTTPSPage,
})
function HTTPSPage(){
 const {org,project}=Route.useParams()
 const canWrite=can(useOrgRole(org),'owner')
 return <HTTPSSettings key={`${org}/${project}`} org={org} project={project} canWrite={canWrite}/>
}
