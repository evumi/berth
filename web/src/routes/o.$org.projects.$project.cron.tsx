import { createFileRoute } from '@tanstack/react-router'
import { useSuspenseQuery } from '@tanstack/react-query'
import { q } from '@/lib/queries'
import { useT } from '@/i18n'
import { can, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { PageHeader } from '@/components/common'
import { CapabilityGate, ComingSoon } from '@/components/capabilities'

export const Route = createFileRoute('/o/$org/projects/$project/cron')({
  loader: ({ context: { queryClient: qc }, params: { org, project } }) => qc.ensureQueryData(q.project(org, project)),
  ...pageDefaults,
  component: CronPage,
})

function CronPage() {
  const t = useT()
  const { org, project } = Route.useParams()
  const { data } = useSuspenseQuery(q.project(org, project))
  const canWrite = can(useOrgRole(org), 'member')
  return (
    <>
      <PageHeader title={t.capPage.cron.title} description={t.caps.desc.cron} />
      <CapabilityGate org={org} project={project} projectName={data.name} tab="cron" canWrite={canWrite}>
        {() => <ComingSoon org={org} project={project} tab="cron" text={t.capPage.cron.soon} />}
      </CapabilityGate>
    </>
  )
}
