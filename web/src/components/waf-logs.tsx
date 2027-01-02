import * as React from 'react'
import { keepPreviousData, useQuery } from '@tanstack/react-query'
import { ScrollText } from 'lucide-react'
import { useT } from '@/i18n'
import { q as queries } from '@/lib/queries'
import { wafAPI } from '@/lib/waf'
import { NO_WAF_LOG_FILTERS, changeWAFLogFilters, type WAFLogAction } from '@/lib/waf-logs'
import { ErrorState } from './common'
import { SEC_BODY, SEC_HEAD } from './project-settings'
import { Card, CardBody, CardHeader } from './ui/card'
import { Badge } from './ui/badge'
import { Button } from './ui/button'
import { Field, Input, NativeSelect } from './ui/input'

/** The platform firewall page's Logs tab: matching events of every organization, newest first. */
export function PlatformWAFLogs() {
  const T = useT(), t = T.extensions.waf.platform.logs, ssrfRules = T.extensions.waf.detection.ssrfRules
  const [state, setState] = React.useState({ filters: NO_WAF_LOG_FILTERS, before: '' })
  const { filters, before } = state
  // The request ID is typed; it queries once typing pauses, not on every key.
  const [idText, setIdText] = React.useState('')
  React.useEffect(() => {
    const id = window.setTimeout(() => setState(s => s.filters.requestID === idText ? s : changeWAFLogFilters(s, { requestID: idText })), 300)
    return () => window.clearTimeout(id)
  }, [idText])
  const orgs = useQuery(queries.platformOrgs())
  // Polls only while the tab is visible (react-query pauses it in the background) and keeps the
  // list on screen while a page or a filter loads.
  const events = useQuery({ queryKey: ['platform-waf-events', filters, before], queryFn: () => wafAPI.platformEvents(filters, before), refetchInterval: 10000, placeholderData: keepPreviousData })
  const filter = (patch: Partial<typeof filters>) => setState(s => changeWAFLogFilters(s, patch))
  const showRequest = (id: string) => { setIdText(id); filter({ requestID: id }) }
  const items = events.data?.items
  return <Card>
    <CardHeader className={SEC_HEAD} icon={<ScrollText />} title={t.title} description={t.description} />
    <CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
      <div className="grid gap-4 sm:grid-cols-3">
        <Field label={t.action} htmlFor="waf-logs-action"><NativeSelect id="waf-logs-action" value={filters.action} onChange={e => filter({ action: e.target.value as WAFLogAction })}>
          <option value="">{t.allActions}</option><option value="block">{t.actions.block}</option><option value="log">{t.actions.log}</option>
        </NativeSelect></Field>
        <Field label={t.org} htmlFor="waf-logs-org"><NativeSelect id="waf-logs-org" value={filters.org} onChange={e => filter({ org: e.target.value })}>
          <option value="">{t.allOrgs}</option>{orgs.data?.items.map(o => <option key={o.id} value={o.id}>{o.name}</option>)}
        </NativeSelect></Field>
        <Field label={t.requestID} htmlFor="waf-logs-request-id"><Input id="waf-logs-request-id" className="font-mono" value={idText} onChange={e => setIdText(e.target.value)} /></Field>
      </div>
      {events.isError && <ErrorState error={events.error} onRetry={() => events.refetch()} />}
      {items?.length === 0 && <p className="font-desc text-sm text-description">{t.empty}</p>}
      <ul className="divide-y divide-border-light">{items?.map(e => <li key={e.id} className="flex flex-col gap-2 py-4 first:pt-0">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <span className="flex flex-wrap items-center gap-2"><Badge tone={e.action === 'block' ? 'danger' : 'outline'}>{t.actions[e.action] ?? e.action}</Badge><span className="break-all font-medium text-title">{e.method} {e.host}</span>{(e.count ?? 0) > 1 && <Badge tone="outline">×{e.count}</Badge>}</span>
          <time dateTime={e.at} className="font-desc text-xs text-description">{new Date(e.at).toLocaleString()}</time>
        </div>
        <p className="font-desc text-xs text-body">{[e.org_name, e.project_name, e.service_name, e.environment_name].map(n => n || t.unknown).join(' / ')}</p>
        <p className="flex flex-wrap gap-x-4 gap-y-1 font-desc text-xs text-description">
          <span className="font-mono">{e.client_ip}</span>
          <button type="button" className="break-all font-mono underline decoration-border hover:text-title" onClick={() => showRequest(e.request_id)}>{e.request_id}</button>
        </p>
        {e.matches.length > 0 && <div className="flex flex-wrap gap-2">{e.matches.map(m => <Badge key={m.rule_id} tone="outline" className="tabular-nums"><span className="font-mono">{m.rule_id}</span>{ssrfRules[m.rule_id]}</Badge>)}</div>}
      </li>)}</ul>
      {(before || events.data?.next) && <div className="flex gap-2">{before && <Button type="button" onClick={() => setState(s => ({ ...s, before: '' }))}>{t.latest}</Button>}{events.data?.next && <Button type="button" onClick={() => setState(s => ({ ...s, before: events.data!.next }))}>{t.older}</Button>}</div>}
    </CardBody>
  </Card>
}
