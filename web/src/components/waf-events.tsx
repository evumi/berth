import * as React from 'react'
import { fmtDateTime, useLang, useT } from '@/i18n'
import type { WAFEvent } from '@/lib/waf'
import { sourceIdentifies, sourceLabel } from '@/lib/waf-traffic'
import { CopyButton } from './common'
import { Badge } from './ui/badge'
import { Button } from './ui/button'
import { Dialog, DialogContent } from './ui/dialog'

/** Action, what kind of hit it was, what was asked for, and how many requests the row stands for. */
export function WAFEventHead({ event: e, action }: { event: WAFEvent; action: React.ReactNode }) {
  const t = useT().extensions.waf.traffic.events, lang = useLang()
  return <div className="flex flex-wrap items-center justify-between gap-2">
    <span className="flex min-w-0 flex-wrap items-center gap-2">
      <Badge tone={e.action === 'block' ? 'danger' : 'outline'}>{action}</Badge>
      {/* A protocol hit is a request in a form the rules do not expect, so it does not look like an attack. */}
      {e.kind && <Badge tone={e.kind === 'attack' ? 'warn' : 'neutral'}>{t.kind[e.kind]}</Badge>}
      <span className="min-w-0 break-all font-medium text-title">{e.method} {e.host}{e.route && e.route !== '*' ? e.route : ''}</span>
      {(e.count ?? 0) > 1 && <span className="font-desc text-xs tabular-nums text-description">{t.counts(e.count!)}</span>}
    </span>
    <time dateTime={e.at} className="font-desc text-xs text-description">{fmtDateTime(lang, e.at)}</time>
  </div>
}

/** The address and where it comes from: an address many visitors share must not read as a visitor's. */
export function WAFEventClient({ event: e }: { event: WAFEvent }) {
  const t = useT().extensions.waf.traffic.events
  const label = sourceLabel(e.source, e.client_ip)
  return <span className="min-w-0 break-words">
    <span className="break-all font-mono">{e.client_ip}</span>
    {label && <span className={sourceIdentifies(e.source) ? ' text-description' : ' text-warning-fg'}> · {t.source[label]}</span>}
  </span>
}

export function WAFEventDetails({ event }: { event: WAFEvent }) {
  const t = useT().extensions.waf.traffic.events
  const [open, setOpen] = React.useState(false)
  return <>
    <Button type="button" variant="link" size="xs" className="h-auto px-0 text-xs" onClick={() => setOpen(true)}>{t.details}</Button>
    <Dialog open={open} onOpenChange={setOpen}>
      {open && <DialogContent title={t.detailTitle}><Detail event={event} /></DialogContent>}
    </Dialog>
  </>
}

function Detail({ event: e }: { event: WAFEvent }) {
  const t = useT().extensions.waf.traffic.events, lang = useLang()
  const label = sourceLabel(e.source, e.client_ip)
  const several = (v: string | undefined) => (v === '*' ? t.several : v)
  const rows: { name: string; value: string | undefined; copy?: boolean; mono?: boolean }[] = [
    { name: t.requestId, value: e.request_id, copy: true, mono: true },
    { name: t.clientRequestId, value: e.client_request_id, copy: true, mono: true },
    { name: t.traceId, value: e.trace_id, copy: true, mono: true },
    { name: t.at, value: fmtDateTime(lang, e.at) },
    { name: t.ip, value: e.client_ip, mono: true },
    { name: t.sourceLabel, value: label && t.source[label] },
    { name: t.peer, value: e.peer_ip, mono: true },
    { name: t.route, value: several(e.route), mono: true },
    { name: t.contentType, value: several(e.content_type), mono: true },
  ]
  return <div className="flex flex-col gap-3">
    <dl className="divide-y divide-border-light">{rows.filter((r) => r.value).map((r) => <div key={r.name} className="flex flex-col gap-0.5 py-2 first:pt-0 sm:flex-row sm:items-center sm:gap-3">
      <dt className="shrink-0 font-desc text-sm text-description sm:w-40">{r.name}</dt>
      <dd className="flex min-w-0 flex-1 items-center gap-2">
        <span className={`min-w-0 flex-1 break-all text-sm text-title${r.mono ? ' font-mono' : ''}`}>{r.value}</span>
        {r.copy && <CopyButton value={r.value!} ariaLabel={t.copy(r.name)} />}
      </dd>
    </div>)}</dl>
    {(e.count ?? 0) > 1 && <p className="font-desc text-xs text-description">{t.counts(e.count!)}. {t.mergedNote}</p>}
    <p className="font-desc text-xs text-description">{t.senderNote}</p>
  </div>
}
