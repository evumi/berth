import { Outlet, createFileRoute } from '@tanstack/react-router'
import { q } from '@/lib/queries'
import { useT } from '@/i18n'
import { PageHeader } from '@/components/common'
import { pageDefaults } from '@/components/route-defaults'

export const Route = createFileRoute('/o/$org/projects/$project/settings')({
  loader: ({ context: { queryClient: qc }, params: { org, project } }) =>
    Promise.all([qc.ensureQueryData(q.project(org, project)), qc.ensureQueryData(q.environments(org, project))]),
  ...pageDefaults,
  component: ProjectSettingsLayout,
})

function ProjectSettingsLayout() {
  const t = useT()
  return <>
    <PageHeader title={t.projectSettings.title} />
    <div className="flex min-w-0 flex-col gap-6"><Outlet /></div>
  </>
}
