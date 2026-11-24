import * as React from 'react'
import { createFileRoute, Link, useNavigate } from '@tanstack/react-router'
import { useQuery, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { AlarmClock, ListOrdered, Settings2 } from 'lucide-react'
import { q, qk } from '@/lib/queries'
import type { ProjectCapabilities } from '@/lib/types'
import { useT } from '@/i18n'
import { can, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { PageHeader } from '@/components/common'
import { CapabilityViews } from '@/components/capability-views'
import { CapabilityEnvTabs as EnvTabs, capabilityEnvironments } from '@/components/capability-env-tabs'
import { CapabilityGate, useCapabilityToggle } from '@/components/capabilities'
import { AlarmUsage, AlarmsOff, AlarmsView, CloudflareUsage, QueueDetailView, QueueList, QueueUsage, type QueueCtx } from '@/components/queues'
import { Button, Spinner } from '@/components/ui/button'
import { Callout } from '@/components/ui/feedback'
import { RegionSwitcher } from '@/components/region-switcher'
import { isRegional, resolveRegion, selectedCell } from '@/lib/valkey-cells'

type View = 'queues' | 'alarms' | 'docs'
type Search = { env?: string; view?: View; queue?: string; region?: string }

export const Route = createFileRoute('/o/$org/projects/$project/queues')({
  validateSearch: (s: Record<string, unknown>): Search => ({
    ...(typeof s.env === 'string' ? { env: s.env } : {}),
    ...(s.view === 'alarms' || s.view === 'queues' || s.view === 'docs' ? { view: s.view } : {}),
    ...(typeof s.queue === 'string' ? { queue: s.queue } : {}),
    ...(typeof s.region === 'string' && s.region ? { region: s.region } : {}),
  }),
  loader: ({ context: { queryClient: qc }, params: { org, project } }) =>
    Promise.all([qc.ensureQueryData(q.project(org, project)), qc.ensureQueryData(q.environments(org, project))]),
  ...pageDefaults,
  component: QueuesPage,
})

function QueuesPage() {
  const t = useT()
  const { org, project } = Route.useParams()
  const { data } = useSuspenseQuery(q.project(org, project))
  const canWrite = can(useOrgRole(org), 'member')
  return (
    <>
      <PageHeader title={t.capPage.queues.title} description={t.queues.description} />
      <CapabilityGate org={org} project={project} projectName={data.name} tab="queues" canWrite={canWrite}>
        {(caps) => <QueuesView org={org} project={project} projectName={data.name} caps={caps} canWrite={canWrite} />}
      </CapabilityGate>
    </>
  )
}

function QueuesView({ org, project, projectName, caps, canWrite }: { org: string; project: string; projectName: string; caps: ProjectCapabilities; canWrite: boolean }) {
  const t = useT()
  const search = Route.useSearch()
  const navigate = useNavigate({ from: Route.fullPath })
  const qc = useQueryClient()
  const { data: envs } = useSuspenseQuery(q.environments(org, project))
  const shown = capabilityEnvironments(envs.items)
  const prod = shown.find((e) => e.kind === 'production')
  const env = shown.find((e) => e.id === (envs.items.some((old) => old.id === search.env && old.kind === 'preview') ? 'preview' : search.env)) ?? prod
  const queuesOn = caps.queues.enabled
  const alarmsOn = caps.alarms.enabled
  const view: View = search.queue ? 'queues' : (search.view ?? (queuesOn || !alarmsOn ? 'queues' : 'alarms'))
  // Previews have queues with the same names, so an open queue stays open across environments.
  // The region lives in the URL (back/forward and reload keep it). Alarms live in the home cell and previews use it only.
  const regional = isRegional(caps.valkey)
  const regionOn = regional && env?.kind !== 'preview' && view !== 'alarms'
  const region = regionOn ? resolveRegion(caps.valkey, search.region) : ''
  const cell = regional ? selectedCell(caps.valkey, region) : undefined
  const go = (next: Search, replace = false) =>
    navigate({
      search: () => ({
        ...(next.env && next.env !== prod?.id ? { env: next.env } : {}),
        ...(next.view ? { view: next.view } : {}),
        ...(next.queue ? { queue: next.queue } : {}),
        ...(next.region ? { region: next.region } : {}),
      }),
      replace,
    })
  const here = { env: env?.id, view: search.view, region: search.region }
  const list = useQuery({ ...q.queues(org, project, env?.id ?? '', region), enabled: !!env && queuesOn && (view === 'queues' || view === 'docs') && !search.queue })
  const detail = useQuery({ ...q.queue(org, project, env?.id ?? '', search.queue ?? '', region), enabled: !!env && queuesOn && !!search.queue })
  // A cell that has just become ready has numbers now: do not wait for the next 10 s poll.
  const cellStatus = cell?.status
  const envId = env?.id
  React.useEffect(() => {
    if (cellStatus === 'ready' && envId) void qc.invalidateQueries({ queryKey: qk.queuesCell(org, project, envId, region) })
  }, [cellStatus, envId, org, project, region, qc])
  if (!env) return null
  const ctx: QueueCtx = { org, project, env, canWrite, region }
  // The cell being looked at (alarms: the home cell).
  const st = view === 'queues' && cell ? cell.status : caps.valkey.status
  const usageQueue = search.queue ? detail.data : undefined
  return (
    <>
      <EnvTabs
        reset={{ org, project, capability: view === 'alarms' ? 'alarms' : 'queues' }}
        envs={shown}
        current={env.id}
        onSelect={(id) => go({ env: id, view: search.view, queue: search.queue, region: search.region }, true)}
        actions={regionOn ? <RegionSwitcher valkey={caps.valkey} value={region} onChange={(next) => go({ ...here, queue: search.queue, region: next || undefined })} label={t.kvCells.switcherQueues} loading={list.isPlaceholderData || detail.isPlaceholderData} /> : undefined}
      />
      <CapabilityViews<View>
          label={t.capPage.queues.title}
          value={view}
          onChange={(v) => go({ env: env.id, view: v, region: search.region })}
          options={[
            {
              value: 'queues',
              label: (
                <>
                  <ListOrdered />
                  {t.queues.views.queues}
                </>
              ),
            },
            {
              value: 'alarms',
              label: (
                <>
                  <AlarmClock />
                  {t.queues.views.alarms}
                </>
              ),
            },
            { value: 'docs', label: t.capabilityViews.documentation },
          ]}
        >
      {!canWrite && <Callout>{t.queues.viewerHint}</Callout>}
      {st === 'provisioning' || st === 'none' ? (
        <Callout title={t.caps.valkeyStatus.provisioning} action={<Spinner />}>
          {regionOn && cell ? t.kvCells.cellNotReady(cell.region) : t.queues.provisioning}
        </Callout>
      ) : st === 'deleting' ? (
        <Callout tone="warn">{t.queues.deleting}</Callout>
      ) : st === 'failed' ? (
        <Callout tone="danger" title={t.queues.failedTitle}>
          {(cell?.error ?? caps.valkey.error) && <span className="block break-words font-mono text-sm">{cell?.error ?? caps.valkey.error}</span>}
          <span className="mt-1 block">{t.caps.failedHint}</span>
        </Callout>
      ) : null}
      {view === 'docs' ? (<>
        <QueueUsage queue={list.data?.items[0]?.name ?? 'emails'} />
        <CloudflareUsage org={org} project={project} queue={list.data?.items[0]?.name ?? 'emails'} />
        <AlarmUsage />
      </>) : view === 'alarms' ? (
        alarmsOn ? (
          <AlarmsView key={env.id} ctx={ctx} />
        ) : (
          <AlarmsOff org={org} project={project} />
        )
      ) : !queuesOn ? (
        <QueuesOff org={org} project={project} projectName={projectName} canWrite={canWrite} />
      ) : (
        <>
          {search.queue ? (
            <QueueDetailView key={`${env.id}/${search.queue}`} ctx={ctx} name={search.queue} onBack={() => go(here)} />
          ) : (
            <QueueList key={env.id} ctx={ctx} onOpen={(n) => go({ ...here, queue: n })} />
          )}
          {search.queue && <><QueueUsage queue={search.queue ?? list.data?.items[0]?.name ?? 'emails'} mode={usageQueue?.mode} path={usageQueue?.path ?? list.data?.items.find((x) => x.mode === 'push')?.path} />
          <CloudflareUsage org={org} project={project} queue={search.queue ?? list.data?.items[0]?.name ?? 'emails'} /></>}
        </>
      )}
      </CapabilityViews>
    </>
  )
}

/** Alarms on, queues off. */
function QueuesOff({ org, project, projectName, canWrite }: { org: string; project: string; projectName: string; canWrite: boolean }) {
  const t = useT()
  const { toggle, pending } = useCapabilityToggle(org, project, projectName)
  return (
    <Callout
      action={
        canWrite ? (
          <Button size="sm" variant="primary" loading={pending === 'queues'} onClick={() => toggle('queues', true)}>
            {t.queues.enable}
          </Button>
        ) : (
          <Button size="sm" variant="outline" asChild>
            <Link to="/o/$org/projects/$project/settings/capabilities" params={{ org, project }}>
              <Settings2 />
              {t.queues.openSettings}
            </Link>
          </Button>
        )
      }
    >
      <span data-testid="queues-off">{t.queues.queuesOff}</span>
    </Callout>
  )
}
