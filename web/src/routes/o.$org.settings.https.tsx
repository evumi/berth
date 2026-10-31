import { createFileRoute } from '@tanstack/react-router'
import { q } from '@/lib/queries'
import { can, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { HTTPSSettings } from '@/components/https-settings'

export const Route = createFileRoute('/o/$org/settings/https')({
  loader: ({ context: { queryClient }, params: { org } }) => queryClient.ensureQueryData(q.orgHTTPS(org)),
  ...pageDefaults,
  component: OrgHTTPSPage,
})
function OrgHTTPSPage() {
  const { org } = Route.useParams()
  const canWrite = can(useOrgRole(org), 'owner')
  return <HTTPSSettings key={org} scope="org" org={org} canWrite={canWrite} />
}
