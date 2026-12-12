import { Link } from '@tanstack/react-router'
import { useQuery } from '@tanstack/react-query'
import { ArrowUpRight, ChartNoAxesColumn } from 'lucide-react'
import { useArtifacts } from '@/i18n/artifacts'
import { localeFor, useLang, useT } from '@/i18n'
import { sparklinePath } from '@/lib/artifacts'
import { q } from '@/lib/queries'
import type { ArtifactItem } from '@/lib/types'
import { cn, fmtBytes } from '@/lib/utils'
import { ErrorState } from '../common'
import { Skeleton } from '../ui/feedback'
import { Field, NativeSelect } from '../ui/input'
import { useServiceEnv } from '../service-ctx'

function EvumiStatus({ site }: { site: ArtifactItem }) {
  const a = useArtifacts()
  const state = site.evumi
  const status = state.collecting ? a.collecting : state.bound ? a.bound : state.tracked ? a.tracked : a.untracked
  return (
    <div className="flex min-w-0 flex-wrap items-center justify-between gap-x-3 gap-y-1 text-sm">
      <span className="text-description">Evumi · {status}</span>
      <Link
        to="/o/$org/services/$service/analytics"
        params={{ org: site.org_id, service: site.id }}
        search={{ tab: 'evumi' }}
        className="inline-flex items-center gap-1 text-subtitle underline decoration-border underline-offset-4 hover:text-title max-sm:min-h-10"
      >
        {state.bound ? a.report : a.connect}
        <ArrowUpRight className="size-4" aria-hidden />
      </Link>
    </div>
  )
}

function Sparkline({ values }: { values: number[] }) {
  const a = useArtifacts()
  const locale = localeFor(useLang())
  const points = sparklinePath(values)
  if (!points) return null
  const name = a.requestsTrend(values.map((v) => v.toLocaleString(locale)).join(' · '))
  return (
    <svg
      role="img"
      aria-label={name}
      viewBox="-2 0 124 28"
      className="h-7 min-w-0 max-w-32 text-title"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.8"
      strokeLinejoin="round"
      strokeLinecap="round"
    >
      <title>{name}</title>
      <polyline points={points.slice(0, 6).join(' ')} />
      <polyline points={points.slice(-2).join(' ')} strokeDasharray="3 3" />
    </svg>
  )
}

export function ArtifactTrafficSummary({
  site,
  available,
  expanded = false,
}: {
  site: ArtifactItem
  available: boolean
  expanded?: boolean
}) {
  const a = useArtifacts()
  const t = useT()
  const locale = localeFor(useLang())
  const { traffic } = site
  const labels = t.edgeTraffic.kpi
  const stats = [
    [labels.requests, traffic.requests.toLocaleString(locale)],
    [a.visitors, traffic.visitors.toLocaleString(locale), labels.visitorsMultiDaySub],
    [a.bytes, fmtBytes(traffic.bytes)],
  ] as const
  return (
    <section
      data-testid="artifact-traffic"
      aria-label={a.productionTraffic}
      className="grid min-w-0 gap-2 border-t border-border-light pt-3"
    >
      <div
        className={cn(
          'grid min-w-0 gap-2',
          expanded && '@[40rem]/service:grid-cols-[minmax(0,1fr)_minmax(20rem,2fr)] @[40rem]/service:gap-8',
        )}
      >
        <div className="flex min-w-0 items-center justify-between gap-3">
          <Link
            to="/o/$org/services/$service/analytics"
            params={{ org: site.org_id, service: site.id }}
            search={{ tab: 'edge' }}
            className="inline-flex shrink-0 items-center gap-1 text-sm font-medium text-subtitle hover:text-title max-sm:min-h-10"
          >
            {a.edgeWeek} <ArrowUpRight className="size-4" aria-hidden />
          </Link>
          <Sparkline values={traffic.sparkline} />
        </div>
        <dl className="grid min-w-0 grid-cols-3 gap-2 tabular-nums">
          {stats.map(([label, value, note]) => (
            <div key={label} className="min-w-0" title={note}>
              <dt className="text-xs text-description [overflow-wrap:anywhere]">
                {label}
                {note && <span className="sr-only"> · {note}</span>}
              </dt>
              <dd
                className={cn(
                  'font-medium text-title [overflow-wrap:anywhere]',
                  expanded ? 'text-xl' : 'text-base',
                )}
              >
                {value}
              </dd>
            </div>
          ))}
        </dl>
      </div>
      {available && site.public && <EvumiStatus site={site} />}
    </section>
  )
}

export function StaticTrafficOverview() {
  const { org, svc } = useServiceEnv()
  const report = useQuery(q.artifacts(org, svc.project_id))
  if (report.isPending) return <Skeleton className="h-20" />
  if (report.isError) return <ErrorState error={report.error} onRetry={() => void report.refetch()} />
  const site = report.data.items.find((s) => s.id === svc.id)
  return site ? <ArtifactTrafficSummary site={site} expanded available={report.data.evumi_available} /> : null
}

export function StaticAnalyticsFields({
  org,
  project,
  service,
  disabled,
  value,
  onChange,
}: {
  org: string
  project: string
  service?: string
  disabled?: boolean
  value: boolean | null
  onChange: (next: boolean | null) => void
}) {
  const a = useArtifacts()
  const result = useQuery(q.artifacts(org, project))
  const available = !result.isError && result.data?.evumi_available
  const site = service && result.data?.items.find((s) => s.id === service)
  return (
    <div className="grid min-w-0 gap-3">
      <p className="flex min-w-0 items-start gap-2 font-desc text-sm text-subtitle">
        <ChartNoAxesColumn className="mt-0.5 size-4 shrink-0" aria-hidden />
        {a.edgeHint}
      </p>
      {result.isError && <ErrorState error={result.error} onRetry={() => void result.refetch()} />}
      {available && (
        <>
          <Field label={a.evumiAuto} hint={a.evumiHint} htmlFor="static-auto-evumi">
            <NativeSelect
              id="static-auto-evumi"
              value={value == null ? 'default' : String(value)}
              disabled={disabled}
              onChange={(e) => onChange(e.target.value === 'default' ? null : e.target.value === 'true')}
            >
              <option value="default">{a.evumiDefault}</option>
              <option value="true">{a.evumiOn}</option>
              <option value="false">{a.evumiOff}</option>
            </NativeSelect>
          </Field>
          {site && site.public && <EvumiStatus site={site} />}
        </>
      )}
    </div>
  )
}
