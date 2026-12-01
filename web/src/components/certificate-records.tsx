import * as React from 'react'
import { useQuery } from '@tanstack/react-query'
import { RefreshCw } from 'lucide-react'
import { q } from '@/lib/queries'
import type { CertificateRecord, CertStatus } from '@/lib/types'
import { fmtDateTime, useLang, useT } from '@/i18n'
import { ErrorState } from './common'
import { SEC_BODY, SEC_HEAD } from './project-settings'
import { Badge } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardBody, CardHeader } from './ui/card'
import { Callout, Skeleton } from './ui/feedback'
import { Field, Input, NativeSelect } from './ui/input'

type Usage = CertificateRecord['usages'][number]
const usages: Usage[] = ['platform', 'preview', 'service', 'storage']
const statuses: CertStatus[] = ['waiting_dns', 'pending', 'issuing', 'deploying', 'issued', 'failed']

/** This component only mounts inside the platform-admin route. */
export function CertificateRecords() {
  const t = useT(), h = t.certificateRecords
  const records = useQuery(q.certificateRecords())
  const [search, setSearch] = React.useState('')
  const [usage, setUsage] = React.useState('')
  const [status, setStatus] = React.useState('')
  const [scope, setScope] = React.useState('')
  const items = records.data?.items ?? []
  const needle = search.trim().toLowerCase()
  const filtered = items.filter(c => (!usage || c.usages.includes(usage as Usage)) && (!status || c.status === status) && (!scope || c.scope === scope) &&
    (!needle || [...c.names, ...(c.domains ?? []), c.project_name, c.project_id, c.org_name, c.org_id, c.provider_name, c.issuer].some(v => v?.toLowerCase().includes(needle))))
  const groups = new Map<string, { title: string; org?: string; items: CertificateRecord[] }>()
  for (const c of filtered) {
    const key = c.scope === 'platform' ? 'platform' : `project:${c.org_id ?? ''}/${c.project_id ?? ''}`
    let group = groups.get(key)
    if (!group) {
      group = { title: c.scope === 'platform' ? h.platform : c.project_name || h.unknownProject, org: c.scope === 'project' ? c.org_name : undefined, items: [] }
      groups.set(key, group)
    }
    group.items.push(c)
  }
  return <section className="flex min-w-0 flex-col gap-6" data-testid="certificate-records">
    <Card>
      <CardHeader className={SEC_HEAD} description={h.description} actions={<Button size="sm" variant="ghost" loading={records.isFetching} onClick={() => records.refetch()}><RefreshCw />{h.refresh}</Button>} />
      <CardBody className={`${SEC_BODY} flex min-w-0 flex-col gap-3`}>
        <div className="grid min-w-0 gap-3 sm:grid-cols-2 xl:grid-cols-4">
          <Field label={h.search} htmlFor="certificate-search"><Input id="certificate-search" type="search" value={search} onChange={e => setSearch(e.target.value)} placeholder={h.searchHint} /></Field>
          <Field label={h.scope} htmlFor="certificate-scope"><NativeSelect id="certificate-scope" value={scope} onChange={e => setScope(e.target.value)}><option value="">{h.allScopes}</option><option value="platform">{h.platform}</option><option value="project">{h.projects}</option></NativeSelect></Field>
          <Field label={h.usage} htmlFor="certificate-usage"><NativeSelect id="certificate-usage" value={usage} onChange={e => setUsage(e.target.value)}><option value="">{h.allUsages}</option>{usages.map(u => <option key={u} value={u}>{h.usages[u]}</option>)}</NativeSelect></Field>
          <Field label={h.status} htmlFor="certificate-status"><NativeSelect id="certificate-status" value={status} onChange={e => setStatus(e.target.value)}><option value="">{h.allStatuses}</option>{statuses.map(s => <option key={s} value={s}>{t.certStatus[s]}</option>)}</NativeSelect></Field>
        </div>
        <p className="font-desc text-xs text-description">{h.auto}</p>
        {records.data && <p className="font-desc text-xs text-description">{h.count(filtered.length, items.length)}</p>}
      </CardBody>
    </Card>
    {records.isError ? <ErrorState error={records.error} onRetry={() => records.refetch()} /> : records.isPending ? <Skeleton className="h-48 rounded-lg" /> : !filtered.length ?
      <p className="rounded-lg bg-fill-weak px-4 py-6 text-center font-desc text-sm text-description">{items.length ? h.noMatches : h.empty}</p> :
      [...groups.entries()].sort(([a], [b]) => a === 'platform' ? -1 : b === 'platform' ? 1 : a.localeCompare(b)).map(([key, group]) =>
        <Card key={key} data-testid="certificate-record-group"><CardHeader className={SEC_HEAD} title={group.title} description={group.org ? `${h.organization}: ${group.org}` : undefined} /><CardBody className={SEC_BODY}><ul className="divide-y divide-border-light">{group.items.map(c => <CertificateRow key={`${c.scope}:${c.org_id ?? ''}:${c.project_id ?? ''}:${c.id}`} record={c} />)}</ul></CardBody></Card>)}
  </section>
}

function CertificateRow({ record: c }: { record: CertificateRecord }) {
  const t = useT(), h = t.certificateRecords, lang = useLang()
  const date = (value?: string) => value && !value.startsWith('0001') ? fmtDateTime(lang, value) : '—'
  const validDuringRetry = c.status === 'failed' && c.not_after && new Date(c.not_after).getTime() > Date.now()
  return <li className="flex min-w-0 flex-col gap-3 py-4 first:pt-1 last:pb-0" data-testid={`certificate-record-${c.id}`}>
    <div className="flex min-w-0 flex-wrap items-start justify-between gap-2">
      <div className="min-w-0 flex-1 basis-48">{c.names.map(name => <p key={name} className="break-all font-mono text-sm text-title">{name}</p>)}</div>
      <span role="status"><Badge tone={c.status === 'issued' ? 'ok' : c.status === 'failed' ? 'danger' : 'warn'}>{t.certStatus[c.status]}</Badge></span>
    </div>
    <div className="flex flex-wrap gap-1.5">{c.usages.length ? c.usages.map(u => <Badge key={u} tone="outline">{h.usages[u]}</Badge>) : <Badge tone="outline">{h.unbound}</Badge>}</div>
    <dl className="grid min-w-0 gap-x-5 gap-y-2 font-desc text-xs sm:grid-cols-2 xl:grid-cols-3">
      <div className="min-w-0"><dt className="text-description">{h.issuer}</dt><dd className="break-words text-title">{c.issuer || '—'}</dd></div>
      {c.provider_name && <div className="min-w-0"><dt className="text-description">{t.projectHTTPS.provider}</dt><dd className="break-words text-title">{c.provider_name}</dd></div>}
      <div><dt className="text-description">{t.projectHTTPS.expires}</dt><dd>{date(c.not_after)}</dd></div>
      <div><dt className="text-description">{t.projectHTTPS.renew}</dt><dd>{date(c.renew_after)}</dd></div>
    </dl>
    {c.error && <Callout tone="danger">{c.error}</Callout>}
    {validDuringRetry && <p className="font-desc text-xs text-description">{t.projectHTTPS.valid}</p>}
    {c.retry_at && !c.retry_at.startsWith('0001') && <p className="font-desc text-xs text-description">{t.projectHTTPS.retryAt}: {date(c.retry_at)}</p>}
    <details className="min-w-0 font-desc text-xs text-description">
      <summary className="cursor-pointer rounded-xs text-subtitle focus-visible:outline-2">{h.details}</summary>
      <dl className="mt-2 grid min-w-0 gap-x-3 gap-y-2 sm:grid-cols-[auto_minmax(0,1fr)]">
        <dt>{h.issuedAt}</dt><dd>{date(c.not_before)}</dd>
        <dt>{h.updatedAt}</dt><dd>{date(c.updated_at)}</dd>
        {c.attempts !== undefined && <><dt>{t.projectHTTPS.attempts}</dt><dd>{c.attempts}</dd></>}
        {!!c.domains?.length && <><dt>{h.domains}</dt><dd className="min-w-0 break-all font-mono">{c.domains.join(', ')}</dd></>}
      </dl>
    </details>
  </li>
}
