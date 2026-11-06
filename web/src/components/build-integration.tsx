import { useQuery } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { qk } from '@/lib/queries'
import { useT } from '@/i18n'
import { CodeBlock } from './code-block'
import { ErrorState } from './common'
import { Button } from './ui/button'
import { Badge } from './ui/badge'
import { Callout, Skeleton } from './ui/feedback'

/** Mounted only for owners; these endpoints return workflow text and secret names, never values. */
export function BuildIntegrationChecklist({ org, service }: { org: string; service: string }) {
  const t = useT(); const b = t.remoteBuild
  const integration = useQuery({ queryKey: qk.buildIntegration(org, service), queryFn: () => api.buildIntegration(org, service) })
  const workflow = useQuery({ queryKey: qk.buildWorkflow(org, service), queryFn: () => api.buildWorkflow(org, service) })
  const data = integration.data
  const checks: [string, boolean | null][] = data ? [
    [b.actionsPermission, data.actions_write],
    [b.deploymentsPermission, data.deployments_write],
    [b.workflowExists, data.workflow_exists],
    [b.buildEnabled, data.enabled],
    [b.trusted, data.trusted],
  ] : []
  const installationURL = data?.installation_url && /^https:\/\/github\.com\//.test(data.installation_url) ? data.installation_url : undefined
  return <div className="flex flex-col gap-4 border-t border-border-light pt-5">
    <div className="flex items-center justify-between gap-3"><h3 className="text-lg font-medium text-title">{b.integration}</h3><Button type="button" loading={integration.isFetching || workflow.isFetching} onClick={() => { void integration.refetch(); void workflow.refetch() }}>{b.refreshIntegration}</Button></div>
    {integration.isPending && <div role="status" aria-label={t.common.loading} className="flex flex-col divide-y divide-border-light">{[0, 1, 2, 3].map(i => <div key={i} className="flex items-center justify-between gap-3 py-2.5"><Skeleton className="h-3.5 w-40" /><Skeleton className="h-5 w-14 rounded-full" /></div>)}</div>}
    {integration.isError && <ErrorState error={integration.error} onRetry={() => void integration.refetch()} />}
    {data && <>
      <ul className="divide-y divide-border-light">{checks.map(([label, ready]) => <li key={label} className="flex items-center justify-between gap-3 py-2 text-sm"><span>{label}</span><Badge tone={ready === null ? 'neutral' : ready ? 'ok' : 'warn'}>{ready === null ? b.unknown : ready ? b.ready : b.missing}</Badge></li>)}</ul>
      <p className="text-sm text-description">{b.workflowRun}: {data.workflow_run === null ? b.unknown : data.workflow_run ? b.ready : b.missing} · {b.workflowRunHint}</p>
      <p className="text-sm text-description">{b.defaultBranch}: <span className="font-mono">{data.default_branch || '—'}</span></p>
      {installationURL && <a className="text-sm text-primary underline" href={installationURL} target="_blank" rel="noopener noreferrer">{b.installation}</a>}
      {data.workflow_parse_error && <Callout tone="warn">{data.workflow_parse_error}</Callout>}
      <div><h4 className="text-sm font-medium text-title">{b.reusable}</h4>{data.reusable_workflows?.length ? <ul className="mt-1 space-y-1 font-mono text-sm text-description">{data.reusable_workflows.map(w => <li key={w} className="break-all">{w}</li>)}</ul> : <p className="text-sm text-description">{b.noReusable}</p>}</div>
      <div><h4 className="text-sm font-medium text-title">{b.secretKeys}</h4><p className="mt-1 text-sm text-description">{b.secretHint}</p>{data.build_secret_keys?.length ? <ul className="mt-2 flex flex-wrap gap-2">{data.build_secret_keys.map(key => <li key={key}><Badge tone="neutral">{key}</Badge></li>)}</ul> : <p className="mt-2 text-sm text-description">{b.noSecrets}</p>}</div>
    </>}
    <h3 className="text-lg font-medium text-title">{b.generated}</h3>
    <p className="text-sm text-description">{b.generatedHint}</p>
    {workflow.isPending && <div role="status" aria-label={t.common.loading}><Skeleton className="h-48 w-full rounded-lg" /></div>}
    {workflow.isError && <ErrorState error={workflow.error} onRetry={() => void workflow.refetch()} />}
    {workflow.data && <CodeBlock code={workflow.data.content} language="yaml" label={workflow.data.path} copyLabel={b.copyWorkflow} />}
  </div>
}
