import * as React from 'react'
import { useQuery } from '@tanstack/react-query'
import { ShieldCheck } from 'lucide-react'
import { colorLegend, defineChart, lineY } from '@tanstack/charts'
import { scaleLinear } from '@tanstack/charts/scales/linear'
import { crosshair } from '@tanstack/charts/crosshair'
import { Chart } from '@tanstack/charts/react'
import { localeFor, useLang, type Lang } from '@/i18n'
import { useBrowserCheckText, type BrowserCheckText } from '@/i18n/browser-check'
import { BROWSER_CHECK_RANGES, checkSummary, conclude, percent, showsWould, type BrowserCheckEnv, type BrowserCheckRange, type BrowserCheckRecords } from '@/lib/browser-check'
import { timeTooltip, type TimeRow } from '@/lib/chart-tooltip'
import { wafAPI } from '@/lib/waf'
import { cn } from '@/lib/utils'
import { ErrorState, Segmented } from './common'
import { SEC_BODY, SEC_HEAD } from './project-settings'
import { SettingsSkeleton } from './settings-skeleton'
import { Button } from './ui/button'
import { Card, CardBody, CardHeader } from './ui/card'
import { Callout, EmptyState } from './ui/feedback'

type Props = {
  org: string
  project: string
  env: BrowserCheckEnv
  /** The environment also checks everyone during traffic spikes, which records while "off". */
  spikes: boolean
  canSwitch: boolean
  /** Opens the settings with "automatic" picked and not yet saved. */
  onSwitch: () => void
}

export function BrowserCheckRecordsTab(props: Props) {
  const { org, project, env } = props
  const t = useBrowserCheckText()
  const [range, setRange] = React.useState<BrowserCheckRange>('7d')
  // The last range stays up while the next one loads, so title, numbers and chart change together.
  const q = useQuery({
    queryKey: ['browser-check', org, project, env, range],
    queryFn: () => wafAPI.browserCheck(org, project, env, range),
    placeholderData: (previous, query) => (query?.queryKey[3] === env ? previous : undefined),
    refetchInterval: 60_000,
  })
  if (q.isPending) return <SettingsSkeleton />
  if (q.isError) return <ErrorState error={q.error} onRetry={() => q.refetch()} />
  const ranges = <Segmented size="sm" aria-label={t.records.range} value={range} onChange={setRange} options={BROWSER_CHECK_RANGES.map((value) => ({ value, label: t.records.ranges[value] }))} />
  return <Records {...props} data={q.data} ranges={ranges} />
}

function Records({ data, ranges, spikes, canSwitch, onSwitch }: Props & { data: BrowserCheckRecords; ranges: React.ReactNode }) {
  const t = useBrowserCheckText(), r = t.records, lang = useLang()
  const off = data.mode === 'off'
  const note = off ? (spikes ? r.offSpikes : data.since ? r.off : null) : null
  if (!data.since) {
    return <>
      {note && <Callout>{note}</Callout>}
      <Card><CardBody><EmptyState icon={ShieldCheck} title={r.emptyTitle} body={off && !spikes ? r.emptyOff : r.emptyOn} /></CardBody></Card>
    </>
  }
  const would = showsWould(data.mode, data.total)
  const sum = checkSummary(data.total, would)
  const number = (n: number) => n.toLocaleString(localeFor(lang))
  const ofPages = (share: number | null) => (share === null ? '—' : r.ofPages(percent(share)))
  return <>
    {note && <Callout>{note}</Callout>}
    <Card>
      <CardHeader className={SEC_HEAD} title={r.titles[data.range]} description={would ? r.wouldNote : r.realNote} actions={ranges} />
      <CardBody className={cn(SEC_BODY, 'flex flex-col gap-6')}>
        {data.mode === 'observe' && <Verdict data={data} canSwitch={canSwitch} onSwitch={onSwitch} />}
        <dl className={cn('grid grid-cols-2 gap-x-6 gap-y-5', sum.passRate === null && would ? 'lg:grid-cols-4' : 'lg:grid-cols-5')}>
          <Stat label={r.pages} value={number(sum.pages)} sub={r.titles[data.range]} />
          <Stat label={would ? r.wouldLight : r.light} value={number(sum.light)} sub={ofPages(sum.lightShare)} />
          <Stat label={would ? r.wouldFull : r.full} value={number(sum.full)} sub={ofPages(sum.fullShare)} />
          <Stat label={would ? r.wouldRefused : r.refused} value={number(sum.refused)} sub={would ? r.fromSuspicious : r.answered429} />
          {!would && <Stat label={r.passRate} value={sum.passRate === null ? '—' : percent(sum.passRate)} sub={r.passRateHint} />}
        </dl>
        <CheckChart data={data} would={would} text={t} lang={lang} />
        <p className="font-desc text-xs text-description">{r.countsNote}{would && ` ${r.wouldHigher}`}</p>
      </CardBody>
    </Card>
  </>
}

function Verdict({ data, canSwitch, onSwitch }: { data: BrowserCheckRecords; canSwitch: boolean; onSwitch: () => void }) {
  const r = useBrowserCheckText().records
  const c = conclude(data.last7d)
  const [title, body] = c.kind === 'ready' ? [r.readyTitle, r.ready(percent(c.share))]
    : c.kind === 'high' ? [r.highTitle, r.high(percent(c.share))]
    : [r.waitTitle, c.kind === 'wait' ? r.wait(c.days) : r.quiet]
  return (
    <div className="flex flex-wrap items-center justify-between gap-x-6 gap-y-3 rounded-lg bg-fill-weak px-4 py-3.5">
      <div className="min-w-0">
        <p className="text-base font-medium text-title">{title}</p>
        <p className="mt-0.5 font-desc text-sm tabular-nums text-description">{body}</p>
      </div>
      {c.kind === 'ready' && canSwitch && <Button type="button" size="sm" onClick={onSwitch}>{r.toAuto}</Button>}
    </div>
  )
}

function Stat({ label, value, sub }: { label: string; value: string; sub: string }) {
  return <div className="min-w-0">
    <dt className="text-sm text-subtitle">{label}</dt>
    <dd className="mt-1 text-xl font-medium tabular-nums text-title">{value}</dd>
    <dd className="mt-0.5 font-desc text-xs tabular-nums text-description">{sub}</dd>
  </div>
}

// The tooltip look of the service metrics charts.
const chartVars = {
  '--ts-chart-tooltip-background': 'var(--surface-strong)',
  '--ts-chart-tooltip-border': '0.5px solid var(--border-light)',
  '--ts-chart-tooltip-border-radius': 'var(--r-sm)',
  '--ts-chart-tooltip-color': 'var(--text-body)',
  '--ts-chart-tooltip-font': '400 12px/16px var(--font-description)',
  '--ts-chart-tooltip-shadow': 'var(--shadow-popover)',
  '--ts-chart-tooltip-active-row-background': 'var(--fill-weak)',
  '--ts-chart-crosshair-label-halo': 'var(--surface-medium)',
  '--ts-chart-crosshair-marker-fill': 'var(--surface-medium)',
} as React.CSSProperties

function CheckChart({ data, would, text, lang }: { data: BrowserCheckRecords; would: boolean; text: BrowserCheckText; lang: Lang }) {
  const r = text.records
  const hourly = data.range === '24h'
  const title = (would ? r.wouldChart : r.chart)[hourly ? 'hour' : 'day']
  const definition = React.useMemo(() => {
    const series = [r.light, r.full]
    const rows: TimeRow[] = data.items.flatMap(({ at, counts }) => {
      const s = checkSummary(counts, would)
      return [{ t: Date.parse(at), series: series[0]!, v: s.light }, { t: Date.parse(at), series: series[1]!, v: s.full }]
    })
    // Days are UTC days, so they are named as such; hours are shown on the reader's clock.
    const fmt = new Intl.DateTimeFormat(localeFor(lang), hourly ? { hour: '2-digit', minute: '2-digit', hour12: false } : { month: 'numeric', day: 'numeric', timeZone: 'UTC' })
    const every = hourly ? 4 : data.items.length > 7 ? 5 : 1
    const ticks = data.items.map((i) => Date.parse(i.at)).filter((_, i) => (data.items.length - 1 - i) % every === 0)
    const number = (v: number) => v.toLocaleString(localeFor(lang))
    const base = timeTooltip(lang, number)
    return defineChart({
      marks: [lineY(rows, { x: 't', y: 'v', color: 'series', strokeWidth: 2 }), crosshair({ x: true, y: false })],
      scales: {
        x: { scale: scaleLinear, axis: { ticks: { values: ticks, format: (v: number) => fmt.format(v), size: 0 } } },
        y: { scale: scaleLinear().domain([0, Math.max(4, ...rows.map((row) => row.v))]), nice: true, grid: true, axis: { ticks: { count: 4, format: number, size: 0 } } },
      },
      color: { domain: series, range: ['var(--chart-1)', 'var(--chart-2)'], legend: colorLegend({}) },
      focus: 'group-x',
      tooltip: { ...base, content: (points) => ({ ...base.content(points), title: points[0] ? fmt.format((points[0].datum as TimeRow).t) : undefined }) },
    })
  }, [data, would, hourly, lang, r])
  return <figure className="min-w-0">
    <figcaption className="mb-2 text-base font-medium text-title">{title}</figcaption>
    <div className="chart-host -mx-1" style={chartVars}><Chart definition={definition} height={220} initialWidth={680} ariaLabel={title} /></div>
  </figure>
}
