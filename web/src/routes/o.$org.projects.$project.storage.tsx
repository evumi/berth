import { createFileRoute, useNavigate } from '@tanstack/react-router'
import { useSuspenseQuery } from '@tanstack/react-query'
import { q } from '@/lib/queries'
import { useT } from '@/i18n'
import { can, useOrgRole } from '@/components/shell'
import { PageHeader } from '@/components/common'
import { CapabilityEnvTabs as EnvTabs, capabilityEnvironments } from '@/components/capability-env-tabs'
import { pageDefaults } from '@/components/route-defaults'
import { StorageManager } from '@/components/storage'

export const Route = createFileRoute('/o/$org/projects/$project/storage')({
  validateSearch: (s: Record<string, unknown>): { env?: string } => typeof s.env === 'string' ? { env: s.env } : {},
  loader: ({ context: { queryClient: qc }, params: { org, project } }) => Promise.all([
    qc.ensureQueryData(q.project(org, project)), qc.ensureQueryData(q.environments(org, project)),
  ]),
  ...pageDefaults,
  component: StoragePage,
})

function StoragePage() {
  const t = useT()
  const { org, project } = Route.useParams()
  const search = Route.useSearch()
  const navigate = useNavigate({ from: Route.fullPath })
  const { data } = useSuspenseQuery(q.environments(org, project))
  const environments = capabilityEnvironments(data.items)
  const production = environments.find((e) => e.kind === 'production')
  const env = environments.find((e) => e.id === (data.items.some((old) => old.id === search.env && old.kind === 'preview') ? 'preview' : search.env)) ?? production
  const role = useOrgRole(org)
  const canWrite = can(role, 'member')
  return <>
    <PageHeader title={t.storage.title} description={t.storage.description} />
    <EnvTabs reset={{ org, project, capability: 'storage' }} envs={environments} current={env?.id} onSelect={(id) => navigate({ search: id === production?.id ? {} : { env: id }, replace: true })} />
    {env && <StorageManager key={env.id} ctx={{ org, project, environment: env.id }} canWrite={canWrite} isOwner={can(role, 'owner')} />}
  </>
}
