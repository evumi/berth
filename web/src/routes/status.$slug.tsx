import * as React from 'react'
import { createFileRoute } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { AlertOctagon, AlertTriangle, CheckCircle2, Globe, Rss, RotateCw, XOctagon } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { qk } from '@/lib/queries'
import type { PublicStatusDay, PublicStatusIncident, PublicStatusItem, StatusOverall } from '@/lib/types'
import { cn } from '@/lib/utils'
import { fmtDateTime, useLang, useT } from '@/i18n'
import { useStatusPageText } from '@/i18n/status-pages'
import { Badge, Chip } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/feedback'

export const Route = createFileRoute('/status/$slug')({
  component: PublicStatusPageRoute,
})

const OVERALL_META: Record<
  StatusOverall,
  { icon: typeof CheckCircle2; banner: string; iconCls: string }
> = {
  operational: {
    icon: CheckCircle2,
    banner: 'border-success-border bg-success-bg text-success-fg',
    iconCls: 'text-success-fg',
  },
  degraded: {
    icon: AlertTriangle,
    banner: 'border-warning-border bg-warning-bg text-warning-fg',
    iconCls: 'text-warning-fg',
  },
  partial_outage: {
    icon: AlertOctagon,
    banner: 'border-warning-border bg-warning-bg text-warning-fg',
    iconCls: 'text-warning-fg',
  },
  major_outage: {
    icon: XOctagon,
    banner: 'border-danger-border bg-danger-bg text-danger-fg',
    iconCls: 'text-danger-fg',
  },
}

const ITEM_TONE = {
  operational: 'ok',
  degraded: 'warn',
  down: 'danger',
  unknown: 'neutral',
} as const

const IMPACT_TONE = {
  none: 'neutral',
  minor: 'warn',
  major: 'danger',
  critical: 'danger',
} as const

function PublicStatusPageRoute() {
  const { slug } = Route.useParams()
  const sp = useStatusPageText()
  const t = useT()
  const lang = useLang()

  const query = useQuery({
    queryKey: qk.publicStatusPage(slug),
    queryFn: () => api.publicStatusPage(slug),
    refetchInterval: 60_000,
    retry: (count, err) => !(err instanceof ApiError && err.status === 404) && count < 2,
  })

  if (query.isPending) {
    return (
      <main className="mx-auto max-w-4xl space-y-6 px-4 py-12 sm:px-6">
        <Skeleton className="h-10 w-64" />
        <Skeleton className="h-20 w-full rounded-xl" />
        <Skeleton className="h-56 w-full rounded-xl" />
      </main>
    )
  }

  if (query.isError) {
    const is404 = query.error instanceof ApiError && query.error.status === 404
    return (
      <main className="mx-auto flex min-h-[70vh] max-w-md flex-col items-center justify-center px-4 text-center">
        <span className="grid size-14 place-items-center rounded-xl border border-border-light bg-surface text-description">
          <Globe className="size-6" />
        </span>
        <h1 className="mt-5 text-2xl font-semibold text-title">{sp.pub.notFoundTitle}</h1>
        <p className="mt-2 font-desc text-sm text-description">{sp.pub.notFoundBody}</p>
        {!is404 && (
          <Button className="mt-6" onClick={() => query.refetch()}>
            <RotateCw />
            {t.common.retry}
          </Button>
        )}
      </main>
    )
  }

  const page = query.data
  const overall = OVERALL_META[page.overall_status] ?? OVERALL_META.operational
  const OverallIcon = overall.icon

  const itemNameById = new Map<string, string>()
  for (const g of page.groups) {
    for (const it of g.items) {
      itemNameById.set(it.id, it.display_name)
    }
  }

  const activeIncidents = page.incidents.filter((i) => i.status !== 'resolved')
  const pastIncidents = page.incidents.filter((i) => i.status === 'resolved')
  const atomHref = `/api/v1/public/status/${encodeURIComponent(page.slug)}/feed.atom`

  return (
    <div className="min-h-[100dvh] bg-bg text-body">
      <main className="mx-auto max-w-4xl space-y-8 px-4 py-10 sm:px-6 sm:py-14">
        {/* Header */}
        <header className="flex flex-wrap items-start justify-between gap-4">
          <div className="min-w-0">
            <h1 className="text-3xl font-semibold tracking-tight text-title">{page.title}</h1>
            {page.description && <p className="mt-1.5 max-w-2xl font-desc text-base text-description">{page.description}</p>}
          </div>
          <a
            href={atomHref}
            target="_blank"
            rel="noreferrer"
            className="inline-flex h-9 items-center gap-1.5 rounded-lg border border-border-light bg-surface px-3 text-sm font-medium text-subtitle transition-colors hover:border-border hover:text-title"
          >
            <Rss className="size-3.5" />
            {sp.atomFeed}
          </a>
        </header>

        {/* Overall status banner */}
        <section
          aria-live="polite"
          className={cn('flex flex-wrap items-center justify-between gap-3 rounded-xl border px-5 py-4', overall.banner)}
        >
          <div className="flex items-center gap-3">
            <OverallIcon className={cn('size-6 shrink-0', overall.iconCls)} />
            <span className="text-lg font-semibold">{sp.pub.overall[page.overall_status]}</span>
          </div>
          <span className="font-desc text-xs opacity-80">
            {sp.pub.updatedAt} {fmtDateTime(lang, page.generated_at)}
          </span>
        </section>

        {/* Active incidents */}
        {activeIncidents.length > 0 && (
          <section className="space-y-4">
            <h2 className="text-lg font-semibold text-title">{sp.pub.activeIncidents}</h2>
            <div className="space-y-4">
              {activeIncidents.map((inc) => (
                <PublicIncidentCard key={inc.id} incident={inc} itemNameById={itemNameById} />
              ))}
            </div>
          </section>
        )}

        {/* Grouped services & 90-day uptime bars */}
        <section className="space-y-5">
          {page.groups.map((group) => (
            <div key={group.name || '_default'} className="overflow-hidden rounded-xl border border-border-light bg-surface shadow-xs">
              {group.name && (
                <div className="border-b border-border-light px-5 py-3.5">
                  <h2 className="text-sm font-semibold text-title">{group.name}</h2>
                </div>
              )}
              <div className="divide-y divide-border-light">
                {group.items.map((item) => (
                  <PublicServiceRow
                    key={item.id}
                    item={item}
                    showUptimePct={page.show_uptime_pct}
                    showLatency={page.show_latency}
                  />
                ))}
              </div>
            </div>
          ))}
        </section>

        {/* Past incidents */}
        <section className="space-y-4">
          <h2 className="text-lg font-semibold text-title">{sp.pub.pastIncidents}</h2>
          {pastIncidents.length === 0 ? (
            <div className="rounded-xl border border-border-light bg-surface px-5 py-8 text-center font-desc text-sm text-description shadow-xs">
              {sp.pub.noRecentIncidents}
            </div>
          ) : (
            <div className="space-y-4">
              {pastIncidents.map((inc) => (
                <PublicIncidentCard key={inc.id} incident={inc} itemNameById={itemNameById} />
              ))}
            </div>
          )}
        </section>

        <footer className="flex flex-wrap items-center justify-between gap-3 border-t border-border-light pt-6 font-desc text-xs text-description">
          <span>{page.title}</span>
          <a href={atomHref} target="_blank" rel="noreferrer" className="hover:text-title hover:underline">
            {sp.atomFeed}
          </a>
        </footer>
      </main>
    </div>
  )
}

function PublicServiceRow({
  item,
  showUptimePct,
  showLatency,
}: {
  item: PublicStatusItem
  showUptimePct: boolean
  showLatency: boolean
}) {
  const sp = useStatusPageText()
  const [hovered, setHovered] = React.useState<PublicStatusDay | null>(null)

  return (
    <div className="space-y-2.5 px-5 py-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <span className="font-medium text-title">{item.display_name}</span>
        <div className="flex flex-wrap items-center gap-2.5">
          {showLatency && item.avg_latency_ms !== undefined && (
            <span className="font-mono text-xs text-description tabular-nums">{sp.pub.latency(item.avg_latency_ms)}</span>
          )}
          {showUptimePct && item.uptime_90d !== undefined && (
            <span className="font-mono text-xs font-medium text-subtitle tabular-nums">
              {sp.pub.uptime90d(item.uptime_90d)}
            </span>
          )}
          <Badge tone={ITEM_TONE[item.status]}>{sp.pub.itemStatus[item.status]}</Badge>
        </div>
      </div>

      {/* 90-day daily uptime bar strip */}
      <div
        className="flex h-8 items-stretch gap-[2px]"
        role="img"
        aria-label={`${item.display_name} 90-day uptime`}
        onMouseLeave={() => setHovered(null)}
      >
        {item.days.map((d) => (
          <button
            key={d.day}
            type="button"
            tabIndex={0}
            aria-label={`${d.day}: ${sp.pub.dayStatus[d.status]}`}
            title={
              d.total === 0
                ? `${d.day} · ${sp.pub.noData}`
                : `${d.day} · ${sp.pub.checks(d.ok, d.total)}${d.avg_latency_ms !== undefined ? ` · ${sp.pub.latency(d.avg_latency_ms)}` : ''}`
            }
            onMouseEnter={() => setHovered(d)}
            onFocus={() => setHovered(d)}
            onBlur={() => setHovered(null)}
            className={cn(
              'min-w-0 flex-1 rounded-[2px] transition-opacity hover:opacity-80 focus-visible:outline-2 focus-visible:outline-primary',
              d.status === 'operational'
                ? 'bg-success-fg'
                : d.status === 'degraded'
                  ? 'bg-warning-fg'
                  : d.status === 'down'
                    ? 'bg-danger-fg'
                    : 'bg-fill',
            )}
          />
        ))}
      </div>

      <div className="flex min-h-4 flex-wrap items-center justify-between gap-2 font-desc text-xs text-description">
        {hovered ? (
          <span className="font-mono text-subtitle">
            {hovered.day} · {sp.pub.dayStatus[hovered.status]} ·{' '}
            {hovered.total === 0 ? sp.pub.noData : sp.pub.checks(hovered.ok, hovered.total)}
            {showLatency && hovered.avg_latency_ms !== undefined ? ` · ${sp.pub.latency(hovered.avg_latency_ms)}` : ''}
          </span>
        ) : (
          <>
            <span>{sp.pub.daysAgo}</span>
            <span>{sp.pub.today}</span>
          </>
        )}
      </div>
    </div>
  )
}

function PublicIncidentCard({
  incident,
  itemNameById,
}: {
  incident: PublicStatusIncident
  itemNameById: Map<string, string>
}) {
  const sp = useStatusPageText()
  const lang = useLang()

  return (
    <article className="space-y-4 rounded-xl border border-border-light bg-surface p-5 shadow-xs">
      <div className="min-w-0">
        <div className="flex flex-wrap items-center gap-2">
          <h3 className="text-md font-medium text-title">{incident.title}</h3>
          <Badge tone={incident.status === 'resolved' ? 'ok' : IMPACT_TONE[incident.impact]}>
            {sp.statuses[incident.status]}
          </Badge>
          {incident.impact !== 'none' && <Badge tone={IMPACT_TONE[incident.impact]}>{sp.impacts[incident.impact]}</Badge>}
        </div>
        <p className="mt-1 font-desc text-xs text-description">
          {incident.resolved_at
            ? `${sp.pub.resolvedAt} ${fmtDateTime(lang, incident.resolved_at)}`
            : `${sp.pub.updatedAt} ${fmtDateTime(lang, incident.updated_at)}`}
        </p>
      </div>
      {incident.affected_item_ids.length > 0 && (
        <div className="flex flex-wrap gap-1.5">
          {incident.affected_item_ids.map((id) => (
            <Chip key={id}>{itemNameById.get(id) ?? id}</Chip>
          ))}
        </div>
      )}
      {incident.updates.length > 0 && (
        <ol className="space-y-3 border-l-2 border-border-light pl-4">
          {[...incident.updates].reverse().map((u) => (
            <li key={u.id} className="space-y-1">
              <div className="flex flex-wrap items-center gap-2">
                <Badge tone={u.status === 'resolved' ? 'ok' : 'neutral'}>{sp.statuses[u.status]}</Badge>
                <span className="font-desc text-xs text-description">{fmtDateTime(lang, u.created_at)}</span>
              </div>
              <p className="whitespace-pre-wrap text-sm text-body">{u.message}</p>
            </li>
          ))}
        </ol>
      )}
    </article>
  )
}
