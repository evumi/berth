import * as React from 'react'
import { useInfiniteQuery, useQuery } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { errorText, fmtDateTime, useLang, useT } from '@/i18n'
import type { Deployment } from '@/lib/types'
import { previousWorkerDeployment, workerApi, workerKeys, workerPublishedDeployments, workerSourceChanges } from '@/lib/worker'
import { CodeDiff } from '../code-diff'
import { Button } from '../ui/button'
import { Dialog, DialogContent } from '../ui/dialog'
import { NativeSelect } from '../ui/input'
import { cn } from '@/lib/utils'
import { useWorkerText } from './text'

export function WorkerComparison({ org, project, service, environment, environmentName, deployment, onClose }: {
  org: string; project: string; service: string; environment: string; environmentName: string; deployment: Deployment; onClose: () => void
}) {
  const w = useWorkerText()
  return <Dialog open onOpenChange={(open) => { if (!open) onClose() }}><DialogContent className="sm:max-w-[1200px]" title={w.compareSources} description={`${environmentName} · ${w.compareScope}`} footer={<Button size="sm" onClick={onClose}>{w.close}</Button>}><PublishedComparison org={org} project={project} service={service} environment={environment} initial={deployment} /></DialogContent></Dialog>
}

function PublishedComparison({ org, project, service, environment, initial }: { org: string; project: string; service: string; environment: string; initial: Deployment }) {
  const w = useWorkerText()
  const t = useT()
  const lang = useLang()
  const [targetID, setTargetID] = React.useState(initial.id)
  const [baselineID, setBaselineID] = React.useState('auto')
  const [selected, setSelected] = React.useState('')
  const [layout, setLayout] = React.useState<'split' | 'stacked'>('split')
  const history = useInfiniteQuery({
    queryKey: workerKeys.published(org, project, service, environment),
    initialPageParam: '',
    queryFn: ({ pageParam }) => api.deploymentPage(org, service, { environment, status: ['live', 'superseded'], limit: 100, before: pageParam || undefined }),
    getNextPageParam: (page) => page.next || undefined,
    retry: false,
  })
  const deployments = workerPublishedDeployments(history.data?.pages.flatMap((page) => page.items) ?? [], service, environment)
  const targetIndex = deployments.findIndex((deployment) => deployment.id === targetID)
  const target = deployments[targetIndex]
  const previous = previousWorkerDeployment(deployments, targetID)
  const earlier = targetIndex < 0 ? [] : deployments.slice(targetIndex + 1)
  const baseline = baselineID === 'auto' ? previous : earlier.find((deployment) => deployment.id === baselineID)
  const empty = baselineID === 'empty'

  // The selected deployment may sit beyond the first page, including on exact page boundaries.
  React.useEffect(() => {
    if (!history.isFetchNextPageError && history.hasNextPage && !history.isFetchingNextPage && (targetIndex < 0 || (baselineID === 'auto' && !previous))) void history.fetchNextPage()
  }, [history.hasNextPage, history.isFetchingNextPage, history.isFetchNextPageError, targetIndex, previous?.id, baselineID])

  const targetRevision = /^[a-f\d]{64}$/.test(target?.commit_sha ?? '') ? target!.commit_sha! : ''
  const baselineRevision = /^[a-f\d]{64}$/.test(baseline?.commit_sha ?? '') ? baseline!.commit_sha! : ''
  const version = (revision: string) => ({ queryKey: [...workerKeys.versions(org, project), revision], queryFn: async () => {
    const snapshot = await workerApi.version(org, project, revision)
    if (snapshot.revision !== revision) throw new Error(w.snapshotMismatch)
    return snapshot
  }, staleTime: Infinity, retry: false })
  const after = useQuery({ ...version(targetRevision), enabled: !!targetRevision })
  const before = useQuery({ ...version(baselineRevision), enabled: !empty && !!baselineRevision })
  const available = !!after.data && (empty || !!before.data) && (empty || !!baseline)
  const changes = available ? workerSourceChanges(empty ? null : before.data!, after.data!) : []
  const current = changes.find((change) => change.key === selected) ?? changes[0]
  const describe = (deployment: Deployment) => `${deployment.commit_sha?.slice(0, 10) || '—'} · ${fmtDateTime(lang, deployment.created_at)} · ${deployment.id.slice(-8)}`
  const historyIncomplete = history.isPending || history.isFetchingNextPage || history.isError
  const snapshotError = after.error || (!empty && before.error)
  const missingRevision = !!target && (!targetRevision || (!empty && !!baseline && !baselineRevision))
  const noBaseline = !!target && !empty && !baseline && !historyIncomplete && !history.hasNextPage

  return <div className="flex min-w-0 flex-col gap-4 text-xs" data-testid="worker-source-comparison">
    <div className="grid min-w-0 gap-3 sm:grid-cols-2">
      <label className="flex min-w-0 flex-col gap-1 text-description">{w.publishedTarget}<NativeSelect aria-label={w.publishedTarget} inputSize="sm" value={targetID} onChange={(event) => { setTargetID(event.target.value); setBaselineID('auto'); setSelected('') }}>
        {!deployments.some((deployment) => deployment.id === targetID) && <option value={targetID}>{describe(initial)}</option>}
        {deployments.map((deployment) => <option key={deployment.id} value={deployment.id}>{describe(deployment)}</option>)}
      </NativeSelect></label>
      <label className="flex min-w-0 flex-col gap-1 text-description">{w.publishedBaseline}<NativeSelect aria-label={w.publishedBaseline} inputSize="sm" value={baselineID} onChange={(event) => { setBaselineID(event.target.value); setSelected('') }}>
        <option value="auto">{w.previousPublished}{previous ? ` · ${previous.commit_sha?.slice(0, 10) || '—'}` : ''}</option>
        {earlier.map((deployment) => <option key={deployment.id} value={deployment.id}>{describe(deployment)}</option>)}
        <option value="empty">{w.emptyBaseline}</option>
      </NativeSelect></label>
    </div>
    <p className="text-helper">{w.compareImmutable}</p>
    {history.isPending && <p className="text-helper">{w.loadingPublished}</p>}
    {history.isError && !history.isFetchNextPageError && <div role="alert" className="text-danger-fg">{w.publishedHistoryUnavailable} {errorText(t, history.error)} <Button size="sm" variant="ghost" onClick={() => history.refetch()}>{w.retry}</Button></div>}
    {(history.isFetchingNextPage || history.isFetchNextPageError) && <div className={history.isFetchNextPageError ? 'text-danger-fg' : 'text-helper'} role={history.isFetchNextPageError ? 'alert' : undefined}>{history.isFetchNextPageError ? w.publishedHistoryUnavailable : w.loadingPublished}{history.isFetchNextPageError && <Button size="sm" variant="ghost" onClick={() => history.fetchNextPage()}>{w.retry}</Button>}</div>}
    {!history.isPending && !history.isError && !historyIncomplete && targetIndex < 0 && !history.hasNextPage && <p role="alert" className="text-danger-fg">{w.publishedTargetUnavailable}</p>}
    {history.hasNextPage && !history.isFetchingNextPage && <Button size="sm" variant="ghost" className="self-start" onClick={() => history.fetchNextPage()}>{w.loadEarlierPublished}</Button>}
    {target && <div className="flex flex-wrap items-center gap-x-4 gap-y-1 rounded border border-border-light bg-fill-weak px-3 py-2 font-mono text-[11px] text-subtitle" data-testid="worker-comparison-revisions"><span>{w.publishedBaseline}: {empty ? w.emptyBaseline : baseline?.commit_sha?.slice(0, 12) || '—'}</span><span>→</span><span>{w.publishedTarget}: {target.commit_sha?.slice(0, 12) || '—'}</span></div>}
    {noBaseline && <div className="rounded border border-border-light p-3 text-description"><p>{w.noEarlierPublished}</p><Button className="mt-2" size="sm" variant="ghost" onClick={() => setBaselineID('empty')}>{w.viewFromEmpty}</Button></div>}
    {missingRevision && <p role="alert" className="text-danger-fg">{w.publishedRevisionMissing}</p>}
    {snapshotError && <div role="alert" className="rounded border border-border-light p-3 text-danger-fg"><p>{w.snapshotUnavailable}</p><p className="mt-1 text-helper">{errorText(t, snapshotError)}</p><Button className="mt-2" size="sm" variant="ghost" onClick={() => { void after.refetch(); if (!empty && baselineRevision) void before.refetch() }}>{w.retry}</Button></div>}
    {target && (empty || baseline) && !missingRevision && !snapshotError && !available && <p className="text-helper">{w.loadingSnapshots}</p>}
    {available && !changes.length && <p className="rounded border border-border-light p-4 text-description" data-testid="worker-no-source-changes">{w.noSourceChanges}</p>}
    {available && !!changes.length && <div className="flex min-w-0 flex-col gap-3">
      <div className="flex flex-wrap items-center gap-3 text-helper"><span>{w.changedFiles}: {changes.length}</span><label className="ml-auto flex items-center gap-2">{w.diffLayout}<NativeSelect aria-label={w.diffLayout} inputSize="sm" value={layout} onChange={(event) => setLayout(event.target.value as typeof layout)}><option value="split">{w.diffSplit}</option><option value="stacked">{w.diffUnified}</option></NativeSelect></label></div>
      <div className="grid min-w-0 gap-3 sm:grid-cols-[220px_minmax(0,1fr)]">
        <div className="flex max-h-48 min-w-0 flex-col overflow-auto rounded border border-border-light sm:max-h-[50vh]" aria-label={w.changedFiles}>{changes.map((change) => <button key={change.key} type="button" aria-current={change.key === current?.key ? 'true' : undefined} onClick={() => setSelected(change.key)} className={cn('flex min-w-0 items-center gap-2 px-3 py-2 text-left hover:bg-fill-weak', change.key === current?.key && 'bg-fill-weak')}><span className={cn('shrink-0 font-mono', change.kind === 'added' ? 'text-success-fg' : change.kind === 'deleted' ? 'text-danger-fg' : 'text-info-fg')}>{change.kind === 'added' ? '+' : change.kind === 'deleted' ? '−' : '~'}</span><span className="min-w-0 truncate font-mono text-subtitle">{change.category === 'configuration' ? w.workerConfiguration : change.path}</span><span className="sr-only">{w[change.kind]}</span></button>)}</div>
        {current && <div className="min-w-0"><div className="mb-2 flex items-center gap-2 text-description"><span className="min-w-0 break-all font-mono">{current.category === 'configuration' ? w.workerConfiguration : current.path}</span><span className="shrink-0 text-helper">{w[current.kind]}</span></div>{current.category === 'configuration' && <p className="mb-2 text-helper">{w.configurationScope}</p>}{!current.before && !current.after ? <p className="text-helper">{w.emptyFile}</p> : <CodeDiff before={current.before} after={current.after} language={current.language} layout={layout} beforeLabel={empty ? w.emptyBaseline : baseline?.commit_sha?.slice(0, 10)} afterLabel={target?.commit_sha?.slice(0, 10)} testId="worker-published-diff" />}</div>}
      </div>
    </div>}
  </div>
}
