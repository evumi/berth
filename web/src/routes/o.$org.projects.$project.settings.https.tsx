import { createFileRoute } from '@tanstack/react-router'
import { q } from '@/lib/queries'
import { can, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { HTTPSSettings } from '@/components/https-settings'

// DNS providers moved to organization settings (DNS-PROVIDERS-AND-DB-TLS.md §3); this page only
// requests certificates for this project and lists them, filtered from the org-level state.
export const Route = createFileRoute('/o/$org/projects/$project/settings/https')({
 loader: ({context:{queryClient},params:{org}})=>queryClient.ensureQueryData(q.orgHTTPS(org)),
 ...pageDefaults, component: HTTPSPage,
})
function HTTPSPage(){
 const {org,project}=Route.useParams()
 const canWrite=can(useOrgRole(org),'owner')
 return <HTTPSSettings key={`${org}/${project}`} scope="org" org={org} canWrite={canWrite} section="certificates" projectId={project}/>
}
