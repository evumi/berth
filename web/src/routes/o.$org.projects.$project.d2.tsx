import * as React from 'react'
import { createFileRoute, useNavigate } from '@tanstack/react-router'
import { useQuery, useSuspenseQuery } from '@tanstack/react-query'
import { Code2, LayoutDashboard } from 'lucide-react'
import { api } from '@/lib/api'
import { q } from '@/lib/queries'
import type { Environment } from '@/lib/types'
import { useT } from '@/i18n'
import { can, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { PageHeader } from '@/components/common'
import { CapabilityViews } from '@/components/capability-views'
import { CapabilityEnvTabs as EnvTabs, capabilityEnvironments } from '@/components/capability-env-tabs'
import { CapabilityGate, useCapabilityToggle } from '@/components/capabilities'
import { ConfirmDialog } from '@/components/confirm'
import { D2Actions, D2Console, type D2Tab } from '@/components/d2'
import { d2Key } from '@/lib/d2-key'

type Search = { env?: string; view?: D2Tab }

export const Route = createFileRoute('/o/$org/projects/$project/d2')({
  validateSearch: (s: Record<string, unknown>): Search => ({
    ...(typeof s.env === 'string' ? { env: s.env } : {}),
    ...(s.view === 'query' || s.view === 'docs' ? { view: s.view } : {}),
  }),
  loader: ({ context: { queryClient: qc }, params: { org, project } }) =>
    Promise.all([qc.ensureQueryData(q.project(org, project)), qc.ensureQueryData(q.environments(org, project))]),
  ...pageDefaults,
  component: D2Page,
})

function D2Page() {
  const t = useT()
  const { org, project } = Route.useParams()
  const { data } = useSuspenseQuery(q.project(org, project))
  const role = useOrgRole(org)
  const canWrite = can(role, 'member')
  return (
    <>
      <PageHeader title={t.d2.title} description={t.d2.description} />
      <CapabilityGate org={org} project={project} projectName={data.name} tab="d2" canWrite={canWrite}>
        {() => <D2Environments org={org} project={project} projectName={data.name} canWrite={canWrite} owner={can(role, 'owner')} />}
      </CapabilityGate>
    </>
  )
}

function D2Environments({ org, project, projectName, canWrite, owner }: { org: string; project: string; projectName: string; canWrite: boolean; owner: boolean }) {
  const t = useT()
  const search = Route.useSearch()
  const navigate = useNavigate({ from: Route.fullPath })
  const { data: envs } = useSuspenseQuery(q.environments(org, project))
  const { toggle, pending } = useCapabilityToggle(org, project, projectName)
  const [disabling, setDisabling] = React.useState(false)
  const shown = capabilityEnvironments(envs.items)
  const prod = shown.find((e) => e.kind === 'production')
  const env: Environment | undefined = shown.find((e) => e.id === (envs.items.some((old) => old.id === search.env && old.kind === 'preview') ? 'preview' : search.env)) ?? prod
  const tab: D2Tab = search.view ?? 'overview'
  // Shares D2Console's cache entry; a D2 created with a service is deleted only with it.
  const view = useQuery({ queryKey: d2Key(org, project, env?.id), queryFn: () => api.d2(org, project, env?.id ?? ''), enabled: !!env })
  const go = (next: Search, replace = false) => navigate({
    search: () => ({ ...(next.env && next.env !== prod?.id ? { env: next.env } : {}), ...(next.view && next.view !== 'overview' ? { view: next.view } : {}) }),
    replace,
  })
  if (!env) return null
  return (
    <>
      <EnvTabs reset={{ org, project, capability: 'd2' }} envs={shown} current={env.id} onSelect={(id) => go({ env: id, view: tab }, true)} />
      <CapabilityViews<D2Tab>
        label={t.d2.title}
        value={tab}
        onChange={(v) => go({ env: env.id, view: v })}
        actions={canWrite && view.data && !view.data.owner_service_id && <D2Actions onDisable={() => setDisabling(true)} />}
        options={[
          { value: 'overview', label: <><LayoutDashboard />{t.d2.views.overview}</> },
          { value: 'query', label: <><Code2 />{t.d2.views.query}</> },
          { value: 'docs', label: t.capabilityViews.documentation },
        ]}
      >
        <D2Console key={`${env.id}/${tab}`} org={org} project={project} env={env} tab={tab} canWrite={canWrite} owner={owner} />
      </CapabilityViews>
      <ConfirmDialog
        open={disabling}
        onOpenChange={setDisabling}
        title={t.d2.disableTitle}
        body={t.d2.disableBody}
        confirmLabel={t.d2.disable}
        danger
        loading={pending === 'd2'}
        onConfirm={() => { toggle('d2', false); setDisabling(false) }}
      />
    </>
  )
}
