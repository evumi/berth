import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ArrowRightLeft, ArrowUpRight, ChevronDown, ChevronUp, History, RefreshCw, Terminal } from 'lucide-react'
import { streamLogs } from '@/lib/api'
import { SeenLines } from '@/lib/logs'
import type { Deployment, LogLine } from '@/lib/types'
import { statusKey } from '@/lib/release'
import { workerApi, workerKeys, type WorkerVersion } from '@/lib/worker'
import { cn } from '@/lib/utils'
import { errorText, fmtDateTime, pickLang, useLang, useT } from '@/i18n'
import { DeployStatusBadge } from '../common'
import { Button } from '../ui/button'
import { useWorkerText } from './text'
import { WorkerComparison } from './comparison'

export function WorkerActivity({ git = false, org, project, service, environment, environmentName, deployments, onRestore, canWrite, height, collapsed, onCollapsedChange: setCollapsed }: {
  git?: boolean; height: number; collapsed: boolean; onCollapsedChange: (collapsed: boolean) => void
  org: string; project: string; service: string; environment: string; environmentName?: string; deployments: Deployment[]; onRestore: (version: WorkerVersion) => void; canWrite: boolean
}) {
  const w = useWorkerText()
  const t = useT()
  const lang = useLang()
  const [tab, setTab] = React.useState<'logs' | 'deployments' | 'versions'>('logs')
  const [comparison, setComparison] = React.useState<Deployment>()
  React.useEffect(() => { setComparison(undefined) }, [org, project, service, environment])
  const contentId = React.useId()
  const qc = useQueryClient()
  const loadVersion = useMutation({ mutationFn: (revision: string) => qc.fetchQuery({ queryKey: [...workerKeys.versions(org, project), revision], queryFn: () => workerApi.version(org, project, revision), staleTime: Infinity }), onSuccess: onRestore })
  const versions = useQuery({ queryKey: workerKeys.versions(org, project), queryFn: () => workerApi.versions(org, project), enabled: !git && tab === 'versions' })
  return <><section className="relative flex min-h-0 min-w-0 shrink-0 flex-col overflow-hidden bg-surface" style={{ height: collapsed ? 40 : height }} aria-label={w.deployments} data-testid="worker-console">
    <div className="flex h-10 shrink-0 items-center gap-2 border-b border-border-light px-3">
      <div className="flex h-full min-w-0 flex-1 items-center gap-4 overflow-x-auto" role="tablist" aria-label={w.deployments}>
        {(git ? ['logs', 'deployments'] as const : ['logs', 'deployments', 'versions'] as const).map((key) => <button key={key} type="button" role="tab" aria-selected={tab === key} onClick={() => { setTab(key); setCollapsed(false) }} className={cn('inline-flex h-full shrink-0 items-center gap-1.5 whitespace-nowrap border-b-2 border-transparent text-[11px] text-description', tab === key && 'border-primary text-title')}>{key === 'logs' ? <Terminal className="hidden size-3.5 sm:block" /> : <History className="hidden size-3.5 sm:block" />}{w[key]}</button>)}
      </div>
      <Button variant="ghost" size="icon-sm" className="rounded-[6px]" aria-label={collapsed ? w.expandConsole : w.collapseConsole} aria-expanded={!collapsed} aria-controls={contentId} onClick={() => setCollapsed(!collapsed)}>{collapsed ? <ChevronUp /> : <ChevronDown />}</Button>
    </div>
    <div id={contentId} className={cn('min-h-0 flex-1 flex-col', collapsed ? 'hidden' : 'flex')}>
    {tab === 'logs' && <RuntimeLogs org={org} service={service} environment={environment} hasLive={deployments.some((d) => d.status === 'live')} />}
    {tab === 'deployments' && <div className="min-h-0 flex-1 overflow-auto">
      {!deployments.length && <p className="p-4 text-xs text-helper">{w.noDeployments}</p>}
      {deployments.map((deployment) => <div key={deployment.id} className="flex min-w-0 items-center gap-3 border-b border-border-light px-3 py-2 text-xs">
        <DeployStatusBadge status={statusKey(deployment)} /><span className="min-w-0 flex-1 truncate font-mono text-subtitle">{deployment.commit_sha?.slice(0, 10) || deployment.id.slice(-10)}</span><span className="hidden shrink-0 font-mono text-helper sm:inline">{fmtDateTime(lang, deployment.created_at)}</span>
        {!git && ['live', 'superseded'].includes(deployment.status) && <Button className="h-7 shrink-0 rounded-[6px] px-2 text-[11px]" size="sm" variant="ghost" aria-label={`${w.compareSource} ${deployment.id}`} onClick={() => setComparison(deployment)}><ArrowRightLeft />{w.compareSource}</Button>}
        <Button className="rounded-[6px]" variant="ghost" size="icon-sm" asChild><Link to="/o/$org/services/$service/deployments/$deployment" params={{ org, service, deployment: deployment.id }} aria-label={w.openDeployment}><ArrowUpRight /></Link></Button>
      </div>)}
    </div>}
    {tab === 'versions' && <div className="min-h-0 flex-1 overflow-auto">
      <p className="px-3 py-2 text-xs text-helper">{pickLang(lang, {
        zh: '保留最近 5 次源码历史；运行中和构建中的版本会保留至不再使用。',
        en: 'Keeps the latest 5 source versions. Versions in use by running deployments or builds remain until released.',
        ja: '直近 5 件のソース履歴を保持します。実行中のデプロイやビルドで使用されているバージョンは解放されるまで保持されます。',
        es: 'Conserva las últimas 5 versiones del código fuente. Las versiones en uso por despliegues en ejecución o compilaciones se conservan hasta liberarse.',
      })}</p>
      {loadVersion.error && <p role="alert" className="px-3 py-2 text-xs text-danger-fg">{errorText(t, loadVersion.error)}</p>}
      {versions.isPending ? <p className="p-4 text-xs text-helper">{w.versions}…</p> : versions.isError ? <div role="alert" className="p-3 text-xs text-danger-fg">{errorText(t, versions.error)} <Button className="rounded-[6px] text-xs" variant="ghost" size="sm" onClick={() => versions.refetch()}>{w.retry}</Button></div> : !versions.data?.items?.length ? <p className="p-4 text-xs text-helper">{w.noVersions}</p> : versions.data.items.map((version) => <div key={version.revision} data-worker-revision={version.revision} className="flex items-center gap-3 border-b border-border-light px-3 py-2 text-xs"><span className="font-mono text-subtitle">{version.revision.slice(0, 10)}</span><span className="min-w-0 flex-1 truncate font-mono text-helper">{fmtDateTime(lang, version.created_at)}</span><Button className="rounded-[6px] text-xs" size="sm" variant="ghost" disabled={!canWrite || loadVersion.isPending} loading={loadVersion.isPending && loadVersion.variables === version.revision} onClick={() => loadVersion.mutate(version.revision)}>{w.restore}</Button></div>)}
    </div>}
    </div>
  </section>{comparison && comparison.environment_id === environment && <WorkerComparison key={`${org}/${project}/${service}/${environment}/${comparison.id}`} org={org} project={project} service={service} environment={environment} environmentName={environmentName ?? environment} deployment={comparison} onClose={() => setComparison(undefined)} />}</>
}

function RuntimeLogs({ org, service, environment, hasLive }: { org: string; service: string; environment: string; hasLive: boolean }) {
  const w = useWorkerText()
  const t = useT()
  const [lines, setLines] = React.useState<LogLine[]>([])
  const [state, setState] = React.useState<'connecting' | 'open' | 'lost'>('connecting')
  const [error, setError] = React.useState<unknown>(null)
  const [attempt, setAttempt] = React.useState(0)
  React.useEffect(() => {
    setLines([]); setError(null); setState('connecting')
    if (!environment || !hasLive) return
    const seen = new SeenLines()
    let buffer: LogLine[] = [], frame = 0
    const stream = streamLogs(org, service, { environment, tail: 100, since: () => seen.last }, {
      onOpen: () => setState('open'), onError: () => setState('lost'), onFail: setError,
      onLine: (line) => {
        if (!seen.add(line)) return
        buffer.push(line)
        if (buffer.length > 500) buffer = buffer.slice(-500)
        if (!frame) frame = requestAnimationFrame(() => { const next = buffer; buffer = []; frame = 0; setLines((all) => [...all, ...next].slice(-500)) })
      },
    })
    return () => { stream.close(); if (frame) cancelAnimationFrame(frame) }
  }, [org, service, environment, hasLive, attempt])
  return <div className="flex min-h-0 flex-1 flex-col">
    <div className="flex h-7 shrink-0 items-center gap-2 px-3 text-[11px] text-helper">
      <span className={cn('size-1.5 rounded-full', state === 'open' ? 'bg-success' : 'bg-border')} />
      <span className="min-w-0 truncate">{!hasLive ? w.noLogs : state === 'connecting' ? w.logsConnecting : state === 'lost' ? w.logsDisconnected : w.logs}</span>
      <Button className="ml-auto rounded-[6px]" variant="ghost" size="xs" onClick={() => setLines([])}>{w.clear}</Button>
      {(error || state === 'lost') && <Button className="rounded-[6px]" variant="ghost" size="icon-sm" aria-label={w.retry} onClick={() => setAttempt((v) => v + 1)}><RefreshCw /></Button>}
    </div>
    <div className="min-h-0 flex-1 overflow-auto px-3 pb-2 font-mono text-[11px] leading-5">
      {error ? <p role="alert" className="text-danger-fg">{errorText(t, error)}</p> : lines.map((line, index) => <div key={index} className={cn('flex gap-3', line.stderr ? 'text-danger-fg' : 'text-subtitle')}><time className="shrink-0 text-helper">{new Date(line.at).toLocaleTimeString('en-GB', { hour12: false })}</time><span className="whitespace-pre-wrap break-words">{line.line}</span></div>)}
    </div>
  </div>
}
