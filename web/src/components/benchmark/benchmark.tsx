import * as React from 'react'
import { Link } from '@tanstack/react-router'
import { Activity, ArrowRight, ChevronDown, ShieldCheck } from 'lucide-react'
import { Dot, Lockup, Logo } from '@/components/common'
import { LangToggle, ThemeToggle } from '@/components/shell'
import { Button, buttonVariants } from '@/components/ui/button'
import { LANG_META, SUPPORTED_LANGS, setLang, useLang } from '@/i18n'
import { useBenchmarkText } from '@/i18n/benchmark'
import { cn } from '@/lib/utils'
import '../landing/landing.css'
import './benchmark.css'
import { prefersReducedMotion, useReducedMotion, useScript } from '../landing/hooks'
import { Section, SectionTitle, Seg, linkCls } from '../landing/parts'
import {
  BENCH_META,
  FULLSTACK_ROWS,
  OTEL_COMPARISON_ROWS,
  SWEEP_GROUPS,
  TOPOLOGY_NODES,
  WAF_LATENCY_ROWS,
  filterCeilings,
  formatQps,
  maxCeilingQps,
  pctDelta,
  type CeilingCategory,
  type LayerTabId,
  type SweepGroupId,
  type TopologyNodeId,
} from './data'
import {
  KPI_RATIOS,
  KPI_TARGETS,
  singleflightFinal,
  singleflightReducer,
  singleflightTimeline,
  sweepTimeline,
  topoInitial,
  topoReducer,
  topoTimeline,
  useBarSweep,
  useCountUp,
} from './motion'
import { ConcurrencyChart } from './concurrency-chart'

const navLink =
  'inline-flex min-h-11 items-center rounded-full px-3 text-subtitle no-underline transition-colors duration-100 hover:bg-fill-weak hover:text-title'

export default function BenchmarkPage() {
  const t = useBenchmarkText()
  const lang = useLang()
  const reduced = useReducedMotion()
  const armed = !reduced && typeof IntersectionObserver !== 'undefined'

  // Hero: KPI count-up + bottom hairline sweep on mount
  const kpiCounts = useCountUp(KPI_TARGETS, reduced)
  const heroBarsFilled = useBarSweep(true, 'hero', reduced)

  // Section 1: QPS ceilings ledger + staggered bar sweep on scroll/filter
  const [category, setCategory] = React.useState<CeilingCategory>('all')
  const [selectedCeilingId, setSelectedCeilingId] = React.useState<string>('cache-dual')
  const [ceilingsEntered, setCeilingsEntered] = React.useState(() => reduced)
  const visibleCeilings = React.useMemo(() => filterCeilings(category), [category])
  const peakMax = React.useMemo(() => maxCeilingQps(visibleCeilings), [visibleCeilings])
  const ceilingBarsFilled = useBarSweep(ceilingsEntered, category, reduced)

  React.useEffect(() => {
    if (!visibleCeilings.some((item) => item.id === selectedCeilingId) && visibleCeilings[0]) {
      setSelectedCeilingId(visibleCeilings[0].id)
    }
  }, [visibleCeilings, selectedCeilingId])

  // Section 2: 5-node topology live request trace (Berth McpGates / CommandMap motion)
  const [topo, dispatchTopo] = React.useReducer(topoReducer, 1, topoInitial)
  const { play: playTopoScript, stop: stopTopoScript } = useScript(dispatchTopo)
  const playTopo = React.useCallback(
    (startIndex = 0) => {
      if (!prefersReducedMotion()) playTopoScript(topoTimeline(startIndex), { gap: 1400 })
    },
    [playTopoScript],
  )
  const pickTopoNode = (id: TopologyNodeId) => {
    const idx = TOPOLOGY_NODES.findIndex((n) => n.id === id)
    if (idx < 0) return
    stopTopoScript()
    dispatchTopo({ k: 'hop', index: idx, tone: 'ok' })
    // Pause auto-tour while the visitor reads, then gently resume from the next hop.
    if (!prefersReducedMotion()) {
      playTopoScript([], { gap: 9000, next: () => playTopo((idx + 1) % TOPOLOGY_NODES.length) })
    }
  }
  const activeNode = TOPOLOGY_NODES.find((n) => n.id === topo.nodeId) ?? TOPOLOGY_NODES[0]!
  const activeRole = t.topoRoles[activeNode.id]

  // Section 3: Concurrency sweep explorer (stroke draw + auto-stepping crosshair)
  const [sweepId, setSweepId] = React.useState<SweepGroupId>('http')
  const [sweepIdx, setSweepIdx] = React.useState<number>(2) // default c=32
  const [sweepAnimSeq, setSweepAnimSeq] = React.useState(0)
  const sweepGroup = SWEEP_GROUPS[sweepId]
  const sweepCopy = t.sweepGroups[sweepId]
  const safeSweepIdx = Math.min(sweepIdx, sweepGroup.points.length - 1)
  const activeSweepPoint = sweepGroup.points[safeSweepIdx]!

  const { play: playSweepScript, stop: stopSweepScript } = useScript<number>(setSweepIdx)
  const preferredSweepIndex = React.useCallback((id: SweepGroupId) => {
    const pts = SWEEP_GROUPS[id].points
    const targetC = id === 'cache' ? 64 : 32
    const idx = pts.findIndex((p) => p.c === targetC)
    return idx >= 0 ? idx : Math.min(2, pts.length - 1)
  }, [])

  const playSweep = React.useCallback(
    (id: SweepGroupId) => {
      const pts = SWEEP_GROUPS[id].points
      const settle = preferredSweepIndex(id)
      if (prefersReducedMotion()) {
        setSweepIdx(settle)
        return
      }
      playSweepScript(sweepTimeline(pts.length, settle), { gap: 3400 })
    },
    [preferredSweepIndex, playSweepScript],
  )

  const handleSweepChange = (next: SweepGroupId) => {
    setSweepId(next)
    setSweepAnimSeq((n) => n + 1)
    setSweepIdx(preferredSweepIndex(next))
    playSweep(next)
  }

  const pickSweepIndex = (idx: number) => {
    stopSweepScript()
    setSweepIdx(idx)
    if (!prefersReducedMotion()) {
      playSweepScript([], { gap: 9000, next: () => playSweep(sweepId) })
    }
  }

  // Section 4: Platform layers A/B + live 6-lane Singleflight stampede visualizer
  const [layerTab, setLayerTab] = React.useState<LayerTabId>('cache')
  const [layersEntered, setLayersEntered] = React.useState(() => reduced)
  const layerBarsFilled = useBarSweep(layersEntered, layerTab, reduced)
  const [sf, dispatchSf] = React.useReducer(singleflightReducer, undefined, singleflightFinal)
  const { play: playSfScript, stop: stopSfScript } = useScript(dispatchSf)

  const playSingleflight = React.useCallback(() => {
    if (prefersReducedMotion()) {
      dispatchSf({ k: 'origin-done' })
      return
    }
    playSfScript(singleflightTimeline(), { gap: 2400 })
  }, [playSfScript])

  React.useEffect(() => {
    if (layersEntered && layerTab === 'cache') {
      playSingleflight()
    } else {
      stopSfScript()
    }
  }, [layersEntered, layerTab, playSingleflight, stopSfScript])

  // Section 5: Full-stack comparison staggered bar sweep
  const [stackEntered, setStackEntered] = React.useState(() => reduced)
  const stackBarsFilled = useBarSweep(stackEntered, 'stack', reduced)

  return (
    <div className={cn('ld bm min-h-dvh bg-bg text-base text-body', armed && 'ld-armed')} data-lang={lang}>
      <header className="border-b border-border-light">
        <div className="mx-auto flex min-h-16 max-w-[1200px] flex-wrap items-center justify-between gap-x-4 gap-y-1 px-4 sm:px-8">
          <Link to="/" aria-label="Berth" className="inline-flex min-h-11 items-center rounded-xs no-underline">
            <Lockup className="[&_svg]:size-6" />
          </Link>
          <nav aria-label={t.navLabel} className="flex flex-wrap items-center gap-x-1 gap-y-0">
            <a className={navLink} href="#ceilings">{t.navCeilings}</a>
            <a className={navLink} href="#methodology">{t.navMethodology}</a>
            <a className={navLink} href="#concurrency">{t.navConcurrency}</a>
            <a className={navLink} href="#layers">{t.navLayers}</a>
            <a className={navLink} href="#stack">{t.navStack}</a>
            <a className={navLink} href="/docs/platform/benchmark">{t.navDocs}</a>
            <Link to="/console" className={cn(buttonVariants({ variant: 'primary', size: 'lg' }), 'ml-2 min-h-11 px-[18px] no-underline')}>
              {t.navConsole}
            </Link>
            <span className="ml-2 flex items-center gap-2">
              <ThemeToggle className="max-sm:size-11" />
              <LangToggle className="max-sm:size-11" />
            </span>
          </nav>
        </div>
      </header>

      <main>
        {/* Hero Stage */}
        <section id="top" className="mx-auto max-w-[1200px] px-4 pt-10 sm:px-8">
          <div className="border-y border-border">
            <div className="animate-reveal border-b border-border-light px-6 py-8 sm:px-8 sm:py-10">
              <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2">
                <span className="font-mono text-xs tracking-[0.04em] text-description">{t.eyebrow}</span>
                <span className="flex flex-wrap items-center gap-2">
                  <span className="inline-flex items-center gap-1.5 rounded-full border border-border-light bg-surface px-2.5 py-1 font-mono text-xs text-subtitle">
                    <Dot tone="neutral" />
                    {t.heroBadgeMeasured}
                  </span>
                  <span className="inline-flex items-center gap-1.5 rounded-full border border-border-light bg-surface px-2.5 py-1 font-mono text-xs text-title">
                    <Dot tone="ok" pulse={!reduced} />
                    {t.heroBadgeFixed}
                  </span>
                </span>
              </div>

              <h1 className="m-0 mt-5 max-w-[880px] text-[clamp(30px,4vw,48px)] font-medium leading-[1.15] tracking-[-0.025em] text-title">
                {t.heroTitle}
              </h1>
              <p className="m-0 mt-4 max-w-[760px] font-desc text-lg leading-[28px] text-subtitle">
                {t.heroLead}
              </p>

              <div className="mt-7 flex flex-wrap items-center gap-x-5 gap-y-3">
                <Button asChild variant="primary" size="lg" className="min-h-11 px-5">
                  <a href="#ceilings">{t.heroCtaPrimary}</a>
                </Button>
                <a
                  href="/docs/platform/benchmark"
                  className={cn(linkCls, 'inline-flex min-h-11 items-center gap-1.5 text-base')}
                >
                  {t.heroCtaDocs}
                  <ArrowRight className="size-4" strokeWidth={1.8} aria-hidden />
                </a>
              </div>
            </div>

            {/* 4-column hairline KPI strip with live count-up + bottom meter sweep */}
            <div className="bm-kpis border-b border-border">
              {t.kpis.map((kpi, idx) => (
                <div key={kpi.label} className="bm-kpi relative px-6 py-6">
                  <div className="flex items-baseline gap-1.5">
                    <span className="font-mono text-[clamp(26px,2.4vw,34px)] font-medium leading-none tracking-[-0.03em] tabular-nums text-title">
                      {formatQps(kpiCounts[idx] ?? KPI_TARGETS[idx]!)}
                    </span>
                    <span className={cn('font-mono text-xs', idx === 0 ? 'font-medium text-accent' : 'text-description')}>
                      {kpi.unit}
                    </span>
                  </div>
                  <div className="mt-3 text-base font-medium leading-5 text-title">{kpi.label}</div>
                  <div className="mt-1 font-desc text-sm leading-5 text-description">{kpi.sub}</div>
                  <span
                    aria-hidden
                    className="mt-4 block h-[2px] w-full overflow-hidden rounded-full bg-[var(--bm-bar-bg)]"
                  >
                    <span
                      className={cn(
                        'bm-bar block h-full rounded-full',
                        idx === 0 ? 'bg-accent' : idx === 3 ? 'bg-success' : 'bg-primary',
                      )}
                      style={{
                        transform: `scaleX(${heroBarsFilled ? KPI_RATIOS[idx]!.toFixed(4) : 0})`,
                        transitionDelay: `${idx * 90}ms`,
                      }}
                    />
                  </span>
                </div>
              ))}
            </div>

            {/* 3 provenance hairline rows matching homepage hero */}
            <div className="ld-srow ld-srow-strong bm-stagger animate-reveal items-center" style={{ animationDelay: '100ms' }}>
              <span className="font-desc text-description">{t.rowCluster}</span>
              <span className="text-title">{t.rowClusterVal}</span>
              <span className="font-mono text-xs text-description">{t.rowClusterMeta}</span>
            </div>
            <div className="ld-srow bm-stagger animate-reveal items-center" style={{ animationDelay: '180ms' }}>
              <span className="font-desc text-description">{t.rowRuntime}</span>
              <span className="text-title">{t.rowRuntimeVal}</span>
              <span className="font-mono text-xs text-description">{t.rowRuntimeMeta}</span>
            </div>
            <div className="ld-srow bm-stagger animate-reveal items-center" style={{ animationDelay: '260ms' }}>
              <span className="font-desc text-description">{t.rowSample}</span>
              <span className="text-title">{t.rowSampleVal}</span>
              <span className="inline-flex items-center gap-2 font-mono text-xs text-subtitle">
                <Dot tone="ok" pulse={!reduced} />
                {t.rowSampleOk}
              </span>
            </div>
          </div>
        </section>

        {/* Section 1: QPS Ceilings Ledger */}
        <Section id="ceilings" onEnter={() => setCeilingsEntered(true)}>
          <div className="flex flex-wrap items-end justify-between gap-x-8 gap-y-4">
            <div className="max-w-[680px]">
              <SectionTitle>{t.ceilingsTitle}</SectionTitle>
              <p className="m-0 mt-2 font-desc text-base leading-6 text-subtitle">{t.ceilingsLead}</p>
            </div>
            <Seg<CeilingCategory>
              aria-label={t.filterAria}
              value={category}
              onChange={setCategory}
              options={[
                { value: 'all', label: t.categories.all },
                { value: 'edge', label: t.categories.edge },
                { value: 'data', label: t.categories.data },
                { value: 'security', label: t.categories.security },
              ]}
            />
          </div>

          <div className="mt-8 border-y border-border">
            <div className="bm-row hidden border-b border-border-light px-5 py-3 font-desc text-xs text-description lg:grid">
              <span>{t.colWorkload}</span>
              <span aria-hidden />
              <span className="text-right">{t.colPeak}</span>
              <span>{t.colP50}</span>
              <span className="text-right">{t.colConc}</span>
              <span className="text-right">{t.colErr}</span>
            </div>

            {visibleCeilings.map((item, i) => {
              const name = t.ceilingNames[item.noteKey]
              const note = t.ceilingNotes[item.noteKey]
              const open = selectedCeilingId === item.id
              const ratio = Math.max(item.peakQps / peakMax, 0.04)
              const barColor =
                item.tone === 'accent'
                  ? 'bg-accent'
                  : item.tone === 'success'
                    ? 'bg-success'
                    : 'bg-primary'

              return (
                <div key={item.id} className={cn('border-b border-border-light last:border-b-0', open && 'bg-fill-weak/60')}>
                  <button
                    type="button"
                    aria-expanded={open}
                    onClick={() => setSelectedCeilingId(open ? '' : item.id)}
                    className="bm-row w-full cursor-pointer border-0 bg-transparent px-5 py-4 text-left transition-colors duration-100 hover:bg-fill-weak focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-[var(--focus)]"
                  >
                    <div className="min-w-0">
                      <div className="flex items-center gap-2">
                        <ChevronDown
                          className={cn(
                            'size-4 shrink-0 text-description transition-transform duration-200',
                            open && 'rotate-180 text-title',
                          )}
                          strokeWidth={1.8}
                          aria-hidden
                        />
                        <span className="truncate font-medium text-title">{name.title}</span>
                      </div>
                      <span className="ml-6 mt-0.5 block font-mono text-xs text-description">{name.tag}</span>
                    </div>

                    <div className="bm-row-bar flex items-center">
                      <span className="block h-2 w-full overflow-hidden rounded-full bg-[var(--bm-bar-bg)]">
                        <span
                          className={cn('bm-bar block h-full rounded-full', barColor)}
                          style={{
                            transform: `scaleX(${ceilingBarsFilled ? ratio.toFixed(4) : 0})`,
                            transitionDelay: `${i * 42}ms`,
                          }}
                        />
                      </span>
                    </div>

                    <div className="text-right font-mono tabular-nums">
                      <div className="text-base font-medium text-title">{formatQps(item.peakQps)}</div>
                      {item.secondaryQps != null && (
                        <div className="text-xs text-description">/ {formatQps(item.secondaryQps)}</div>
                      )}
                    </div>

                    <div className="bm-row-desk font-mono text-sm tabular-nums text-subtitle">
                      <div>{item.p50Ms} ms</div>
                      <div className="text-xs text-description">{item.p50Context}</div>
                    </div>

                    <div className="bm-row-desk text-right font-mono text-sm tabular-nums text-subtitle">
                      c={item.maxConcurrency}
                    </div>

                    <div className="bm-row-desk text-right font-mono text-sm tabular-nums text-success">
                      {item.errorRate}
                    </div>

                    <div className="bm-row-mobile-meta flex-wrap items-center gap-x-3 gap-y-1 pl-6 font-mono text-xs text-description">
                      <span>P50 {item.p50Ms} ms ({item.p50Context})</span>
                      <span>·</span>
                      <span>c={item.maxConcurrency}</span>
                      <span>·</span>
                      <span className="text-success">{item.errorRate}</span>
                    </div>
                  </button>

                  {open && (
                    <div
                      key={`${item.id}-note`}
                      className="animate-reveal border-t border-border-light bg-surface/60 px-5 py-3.5 pl-11 font-desc text-sm leading-6 text-subtitle"
                    >
                      {note}
                    </div>
                  )}
                </div>
              )
            })}
          </div>
        </Section>

        {/* Section 2: Methodology & 5-Node Isolated Topology with Live Packet Trace */}
        <Section id="methodology" onEnter={() => playTopo(0)}>
          <div className="max-w-[740px]">
            <SectionTitle>{t.methodTitle}</SectionTitle>
            <p className="m-0 mt-2 font-desc text-base leading-6 text-subtitle">{t.methodLead}</p>
          </div>

          <div className="mt-8 border-y border-border">
            <div role="tablist" aria-label={t.topoAria} className="bm-topo">
              {TOPOLOGY_NODES.map((node, idx) => {
                const role = t.topoRoles[node.id]
                const active = node.id === activeNode.id
                const passed = idx < topo.hop
                const dotTone = active ? (topo.tone === 'moving' ? 'progress' : 'ok') : passed ? 'ok' : 'neutral'
                return (
                  <button
                    key={node.id}
                    type="button"
                    role="tab"
                    aria-selected={active}
                    onClick={() => pickTopoNode(node.id)}
                    className={cn(
                      'bm-topo-node relative flex min-h-[144px] cursor-pointer flex-col justify-between border-0 bg-transparent px-5 py-5 text-left transition-colors duration-200 hover:bg-fill-weak focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-[var(--focus)]',
                      active && 'bg-fill-weak',
                    )}
                  >
                    <span
                      aria-hidden
                      className="bm-bar absolute inset-x-0 top-0 h-[2px] bg-accent"
                      style={{ transform: `scaleX(${active ? 1 : 0})` }}
                    />
                    <div>
                      <div className="flex items-center justify-between gap-2">
                        <span className="font-mono text-xs text-description">{node.step}</span>
                        <span className="inline-flex items-center gap-1.5 font-mono text-xs text-title">
                          <Dot tone={dotTone} pulse={active && !reduced} />
                          {node.hostname}
                        </span>
                      </div>
                      <div className="mt-3 text-base font-medium leading-5 text-title">{role.role}</div>
                      <div className="mt-1 font-desc text-xs leading-4 text-description">{role.short}</div>
                    </div>
                    <div className="mt-4 flex flex-wrap items-center justify-between gap-1 font-mono text-[11px] text-description">
                      <span>{node.vpcIp}</span>
                      <span>{node.engine}</span>
                    </div>
                  </button>
                )
              })}
            </div>

            {/* Gliding request packet rail across the 5 isolated nodes */}
            <div aria-hidden className="border-t border-border-light bg-fill-weak/30 px-8 py-2 lg:px-[10%]">
              <span className="bm-rail">
                <span className="absolute inset-x-0 top-[11px] h-px bg-border" />
                {[0, 25, 50, 75, 100].map((pct, i) => (
                  <span
                    key={pct}
                    className={cn(
                      'absolute top-[7px] h-[9px] w-px transition-colors duration-200',
                      i <= topo.hop ? 'bg-title' : 'bg-description/50',
                    )}
                    style={{ left: `${pct}%` }}
                  />
                ))}
                <span
                  className="bm-rail-glide"
                  style={{ transform: `translateX(${topo.hop * 25}%)` }}
                >
                  <span className="bm-pdot" data-tone={topo.tone} />
                </span>
              </span>
            </div>

            {/* Data flow chain bar */}
            <div className="flex flex-wrap items-center gap-x-2 gap-y-1.5 border-t border-border-light bg-fill-weak/40 px-5 py-3 font-mono text-xs text-description">
              <span className={cn('transition-colors duration-200', topo.hop === 0 ? 'font-medium text-accent' : 'font-medium text-title')}>dock2</span>
              <ArrowRight className="size-3.5 shrink-0" aria-hidden />
              <span>{t.topoLinks[0]}</span>
              <ArrowRight className="size-3.5 shrink-0" aria-hidden />
              <span className={cn('transition-colors duration-200', topo.hop === 1 ? 'font-medium text-accent' : 'font-medium text-title')}>pod</span>
              <ArrowRight className="size-3.5 shrink-0" aria-hidden />
              <span>{t.topoLinks[1]}</span>
              <ArrowRight className="size-3.5 shrink-0" aria-hidden />
              <span className={cn('transition-colors duration-200', topo.hop === 2 ? 'font-medium text-accent' : 'font-medium text-title')}>dock</span>
              <ArrowRight className="size-3.5 shrink-0" aria-hidden />
              <span>{t.topoLinks[2]}</span>
              <ArrowRight className="size-3.5 shrink-0" aria-hidden />
              <span className={cn('transition-colors duration-200', topo.hop === 3 ? 'font-medium text-accent' : 'font-medium text-title')}>pod2</span>
              <span className="mx-1 text-border">|</span>
              <span className={cn('transition-colors duration-200', topo.hop === 4 ? 'font-medium text-accent' : 'font-medium text-title')}>ctl</span>
              <span>({t.topoLinks[3]})</span>
            </div>

            {/* Active node inspector */}
            <div key={activeNode.id} className="ld-srow ld-srow-strong animate-reveal items-start">
              <div>
                <div className="font-mono text-sm font-medium text-title">{activeNode.hostname}</div>
                <div className="mt-0.5 font-mono text-xs text-description">{activeNode.vpcIp}</div>
              </div>
              <div>
                <div className="text-base font-medium text-title">{activeRole.role}</div>
                <p className="m-0 mt-1.5 font-desc text-sm leading-6 text-subtitle">{activeRole.detail}</p>
              </div>
              <div className="flex flex-col items-start gap-1 font-mono text-xs text-description sm:items-end">
                <span className="text-title">{activeNode.engine}</span>
                <span>{activeNode.sandbox}</span>
                <span>{activeNode.quota}</span>
              </div>
            </div>
          </div>

          {/* 4-step measurement protocol */}
          <div className="mt-8 grid grid-cols-1 border-y border-border sm:grid-cols-2 lg:grid-cols-4">
            {t.protocolSteps.map((step, i) => (
              <div
                key={step.num}
                className={cn(
                  'px-5 py-6',
                  i < t.protocolSteps.length - 1 && 'border-b border-border-light lg:border-b-0 lg:border-r',
                  i % 2 === 0 && 'sm:border-r sm:border-border-light',
                  i >= 2 && 'sm:border-b-0',
                )}
              >
                <div className="font-mono text-xs text-accent">{step.num}</div>
                <h3 className="m-0 mt-2 text-base font-medium leading-6 text-title">{step.title}</h3>
                <p className="m-0 mt-1.5 font-desc text-sm leading-6 text-subtitle">{step.desc}</p>
              </div>
            ))}
          </div>
        </Section>

        {/* Section 3: Concurrency Curve Explorer */}
        <Section
          id="concurrency"
          onEnter={() => {
            setSweepAnimSeq((n) => n + 1)
            playSweep(sweepId)
          }}
        >
          <div className="flex flex-wrap items-end justify-between gap-x-8 gap-y-4">
            <div className="max-w-[600px]">
              <SectionTitle>{t.sweepTitle}</SectionTitle>
              <p className="m-0 mt-2 font-desc text-base leading-6 text-subtitle">{t.sweepLead}</p>
            </div>
            <Seg<SweepGroupId>
              aria-label={t.sweepAria}
              value={sweepId}
              onChange={handleSweepChange}
              options={[
                { value: 'http', label: t.sweepGroups.http.tab },
                { value: 'cache', label: t.sweepGroups.cache.tab },
                { value: 'postgres', label: t.sweepGroups.postgres.tab },
                { value: 'kv', label: t.sweepGroups.kv.tab },
                { value: 'mix', label: t.sweepGroups.mix.tab },
              ]}
            />
          </div>

          <div className="mt-8 border-y border-border">
            {/* Legend + Concurrency picker */}
            <div className="flex flex-wrap items-center justify-between gap-4 border-b border-border-light px-6 py-4">
              <div className="flex flex-wrap items-center gap-x-5 gap-y-2 text-sm text-subtitle">
                <span className="inline-flex items-center gap-2">
                  <span className="inline-block h-[2.5px] w-4 rounded-full bg-accent" aria-hidden />
                  {sweepCopy.primary}
                </span>
                <span className="inline-flex items-center gap-2">
                  <span className="inline-block h-0 w-4 border-t-2 border-dashed border-[var(--bm-compare)]" aria-hidden />
                  {sweepCopy.compare}
                </span>
                {sweepCopy.third && (
                  <span className="inline-flex items-center gap-2">
                    <span className="inline-block h-[2.5px] w-4 rounded-full bg-success" aria-hidden />
                    {sweepCopy.third}
                  </span>
                )}
              </div>

              <div role="group" aria-label={t.sweepConcAria} className="flex flex-wrap items-center gap-1">
                {sweepGroup.points.map((pt, i) => (
                  <button
                    key={pt.c}
                    type="button"
                    aria-pressed={i === safeSweepIdx}
                    onClick={() => pickSweepIndex(i)}
                    className={cn(
                      'min-h-8 cursor-pointer rounded-sm border px-2.5 font-mono text-xs transition-colors duration-150',
                      i === safeSweepIdx
                        ? 'border-primary bg-primary text-on-primary'
                        : 'border-border-light bg-surface text-subtitle hover:bg-fill-weak hover:text-title',
                    )}
                  >
                    c={pt.c}
                  </button>
                ))}
              </div>
            </div>

            {/* Interactive SVG chart with stroke-draw + gliding crosshair */}
            <div className="px-4 py-5 sm:px-6">
              <div className="mb-1 flex items-center justify-between px-1 font-mono text-xs text-description">
                <span>{t.chartLegendQps}</span>
                <span>{t.chartLatencyLabel}: c={activeSweepPoint.c}</span>
              </div>
              <ConcurrencyChart
                group={sweepGroup}
                activeIndex={safeSweepIdx}
                onSelectIndex={pickSweepIndex}
                primaryLabel={sweepCopy.primary}
                compareLabel={sweepCopy.compare}
                thirdLabel={sweepCopy.third}
                ariaLabel={`${sweepCopy.tab} QPS concurrency curve`}
                animateKey={`${sweepId}-${sweepAnimSeq}`}
                reducedMotion={reduced}
              />
            </div>

            {/* Numeric readout for selected concurrency */}
            <div
              className={cn(
                'grid grid-cols-1 border-t border-border-light',
                sweepCopy.third ? 'sm:grid-cols-3' : 'sm:grid-cols-2',
              )}
            >
              <div className="border-b border-border-light px-6 py-4 sm:border-b-0 sm:border-r">
                <div className="flex items-center gap-2 font-desc text-xs text-description">
                  <span className="inline-block size-2 rounded-full bg-accent" aria-hidden />
                  {sweepCopy.primary}
                </div>
                <div className="mt-1.5 flex items-baseline gap-3 font-mono tabular-nums">
                  <span className="text-xl font-medium text-title">
                    {activeSweepPoint.primaryQps != null ? `${formatQps(activeSweepPoint.primaryQps)} QPS` : '—'}
                  </span>
                  <span className="text-xs text-description">
                    {activeSweepPoint.primaryP50 != null ? `P50 ${activeSweepPoint.primaryP50} ms` : ''}
                  </span>
                </div>
              </div>

              <div className={cn('px-6 py-4', sweepCopy.third && 'border-b border-border-light sm:border-b-0 sm:border-r')}>
                <div className="flex items-center gap-2 font-desc text-xs text-description">
                  <span className="inline-block size-2 rounded-full bg-[var(--bm-compare)]" aria-hidden />
                  {sweepCopy.compare}
                </div>
                <div className="mt-1.5 flex items-baseline gap-3 font-mono tabular-nums">
                  <span className="text-xl font-medium text-title">
                    {activeSweepPoint.compareQps != null ? `${formatQps(activeSweepPoint.compareQps)} QPS` : '—'}
                  </span>
                  <span className="text-xs text-description">
                    {activeSweepPoint.compareP50 != null ? `P50 ${activeSweepPoint.compareP50} ms` : ''}
                  </span>
                  {activeSweepPoint.primaryQps != null && activeSweepPoint.compareQps != null && (
                    <span className="text-xs text-subtitle">
                      ({pctDelta(activeSweepPoint.primaryQps, activeSweepPoint.compareQps)})
                    </span>
                  )}
                </div>
              </div>

              {sweepCopy.third && (
                <div className="px-6 py-4">
                  <div className="flex items-center gap-2 font-desc text-xs text-description">
                    <span className="inline-block size-2 rounded-full bg-success" aria-hidden />
                    {sweepCopy.third}
                  </div>
                  <div className="mt-1.5 flex items-baseline gap-3 font-mono tabular-nums">
                    <span className="text-xl font-medium text-title">
                      {activeSweepPoint.thirdQps != null ? `${formatQps(activeSweepPoint.thirdQps)} QPS` : '—'}
                    </span>
                    <span className="text-xs text-description">
                      {activeSweepPoint.thirdP50 != null ? `P50 ${activeSweepPoint.thirdP50} ms` : ''}
                    </span>
                  </div>
                </div>
              )}
            </div>

            {/* Takeaway row */}
            <div className="ld-srow ld-srow-strong items-center">
              <span className="inline-flex items-center gap-2 font-mono text-xs text-subtitle">
                <Dot tone="ok" pulse={!reduced} />
                c={activeSweepPoint.c}
              </span>
              <span className="font-desc text-sm leading-6 text-title">{sweepCopy.takeaway}</span>
              <span className="font-mono text-xs text-success">{t.chartZeroErr}</span>
            </div>
          </div>
        </Section>

        {/* Section 4: Platform Layers A/B (Cache / WAF / OTEL) */}
        <Section id="layers" onEnter={() => setLayersEntered(true)}>
          <div className="flex flex-wrap items-end justify-between gap-x-8 gap-y-4">
            <div className="max-w-[600px]">
              <SectionTitle>{t.layersTitle}</SectionTitle>
              <p className="m-0 mt-2 font-desc text-base leading-6 text-subtitle">{t.layersLead}</p>
            </div>
            <Seg<LayerTabId>
              aria-label={t.layersAria}
              value={layerTab}
              onChange={setLayerTab}
              options={[
                { value: 'cache', label: t.layerTabs.cache },
                { value: 'waf', label: t.layerTabs.waf },
                { value: 'otel', label: t.layerTabs.otel },
              ]}
            />
          </div>

          <div className="mt-8 border-y border-border">
            {layerTab === 'cache' && (
              <div key="cache" className="animate-reveal">
                <div className="divide-y divide-border-light">
                  {t.cacheCards.map((card, i) => (
                    <div
                      key={card.label}
                      className="grid grid-cols-1 items-center gap-3 px-6 py-5 md:grid-cols-[260px_minmax(0,1fr)_180px]"
                    >
                      <div>
                        <div className="font-medium text-title">{card.label}</div>
                        <div className="mt-0.5 font-mono text-xs text-description">P50 {card.p50}</div>
                      </div>
                      <div className="h-2.5 w-full overflow-hidden rounded-full bg-[var(--bm-bar-bg)]">
                        <span
                          className={cn(
                            'bm-bar block h-full rounded-full',
                            card.tone === 'accent'
                              ? 'bg-accent'
                              : card.tone === 'primary'
                                ? 'bg-primary'
                                : 'bg-[var(--bm-compare)]',
                          )}
                          style={{
                            transform: `scaleX(${layerBarsFilled ? card.ratio.toFixed(4) : 0})`,
                            transitionDelay: `${i * 80}ms`,
                          }}
                        />
                      </div>
                      <div className="font-mono text-lg font-medium tabular-nums text-title md:text-right">
                        {card.qps}
                      </div>
                    </div>
                  ))}
                </div>

                {/* Live 6-lane Singleflight stampede protection visualizer */}
                <div className="ld-srow ld-srow-strong ld-srow-2 items-start">
                  <span className="inline-flex items-center gap-2 font-desc text-sm text-title">
                    <Dot tone="ok" pulse={!reduced} />
                    {t.cacheProofLabel}
                  </span>
                  <div className="min-w-0">
                    <div className="font-mono text-sm font-medium text-title">{t.cacheProofVal}</div>
                    <p className="m-0 mt-1.5 font-desc text-sm leading-6 text-subtitle">{t.cacheProofNote}</p>

                    <div aria-hidden className="mt-4 max-w-[540px] rounded-sm border border-border-light bg-fill-weak/40 px-4 py-3">
                      <div className="mb-1.5 flex items-center justify-between font-mono text-[11px] text-description">
                        <span>c=256 burst</span>
                        <span>Edge LRU (singleflight)</span>
                        <span>Origin (1×)</span>
                      </div>
                      <div className="space-y-0.5">
                        {sf.pos.map((pos, lane) => (
                          <span key={lane} className="bm-sf-lane">
                            <span className="absolute inset-x-0 top-[8px] h-px bg-border-light" />
                            <span className="absolute left-1/2 top-[3px] h-[10px] w-px bg-border" />
                            <span className="absolute right-0 top-[5px] size-1.5 rounded-[1px] bg-description/60" />
                            <span
                              className="bm-sf-glide"
                              style={{ transform: `translateX(${pos}%)` }}
                            >
                              <span className="bm-sf-dot" data-phase={sf.phase[lane]} />
                            </span>
                          </span>
                        ))}
                      </div>
                      <div className="mt-2 flex items-center justify-between font-mono text-[11px] tabular-nums">
                        <span className="text-success">HIT {formatQps(sf.hits)}</span>
                        <span className="text-accent">ORIGIN MISS {sf.misses}</span>
                      </div>
                    </div>
                  </div>
                </div>
              </div>
            )}

            {layerTab === 'waf' && (
              <div key="waf" className="animate-reveal">
                <div className="px-6 py-5">
                  <div className="font-desc text-sm font-medium text-title">{t.wafSingleTitle}</div>
                  <div className="mt-4 divide-y divide-border-light border-y border-border-light">
                    {WAF_LATENCY_ROWS.map((row, i) => (
                      <div
                        key={row.id}
                        className="grid grid-cols-1 items-center gap-3 py-3.5 md:grid-cols-[240px_minmax(0,1fr)_224px]"
                      >
                        <span className="font-mono text-sm text-title">{row.workload}</span>
                        <div className="h-2 w-full overflow-hidden rounded-full bg-[var(--bm-bar-bg)]">
                          <span
                            className={cn(
                              'bm-bar block h-full rounded-full',
                              row.wafMs > 20 ? 'bg-accent' : 'bg-primary',
                            )}
                            style={{
                              transform: `scaleX(${layerBarsFilled ? Math.min(row.wafMs / 72, 1).toFixed(4) : 0})`,
                              transitionDelay: `${i * 75}ms`,
                            }}
                          />
                        </div>
                        <div className="flex items-center justify-between gap-2.5 whitespace-nowrap font-mono text-xs tabular-nums md:justify-end">
                          <span className="whitespace-nowrap text-description">
                            {row.baselineMs} → {row.wafMs} ms
                          </span>
                          <span
                            className={cn(
                              'whitespace-nowrap rounded-xs px-1.5 py-0.5 font-medium',
                              row.wafMs > 20 ? 'bg-accent/15 text-accent' : 'bg-fill text-title',
                            )}
                          >
                            {row.deltaMs}
                          </span>
                        </div>
                      </div>
                    ))}
                  </div>

                  <div className="mt-4 flex items-center gap-2.5 rounded-sm border border-border-light bg-fill-weak px-4 py-3 text-sm text-title">
                    <ShieldCheck className="size-4 shrink-0 text-success" strokeWidth={1.8} aria-hidden />
                    <span className="font-desc">{t.wafCustomBadge}</span>
                  </div>
                </div>

                <div className="border-t border-border px-6 py-5">
                  <div className="font-desc text-sm font-medium text-title">{t.wafDiffTitle}</div>
                  <div className="mt-3 divide-y divide-border-light border-y border-border-light">
                    {t.wafDiffRows.map((row, i) => (
                      <div
                        key={row.item}
                        className="bm-stagger animate-reveal grid grid-cols-1 gap-2 py-3.5 text-sm md:grid-cols-[180px_minmax(0,1fr)_minmax(0,1fr)] md:gap-4"
                        style={{ animationDelay: `${i * 70}ms` }}
                      >
                        <span className="font-medium text-title">{row.item}</span>
                        <span className="font-mono text-xs leading-5 text-description">
                          v0.3.1: {row.before}
                        </span>
                        <span className="inline-flex items-start gap-2 font-mono text-xs leading-5 text-title">
                          <Dot tone="ok" className="mt-1.5 shrink-0" />
                          <span>v0.3.2: {row.after}</span>
                        </span>
                      </div>
                    ))}
                  </div>
                </div>
              </div>
            )}

            {layerTab === 'otel' && (
              <div key="otel" className="animate-reveal">
                <div className="flex flex-wrap items-center justify-between gap-3 border-b border-border-light px-6 py-4">
                  <span className="font-medium text-title">{t.otelHeadline}</span>
                  <span className="inline-flex items-center gap-2 font-mono text-xs text-success">
                    <Dot tone="ok" pulse={!reduced} />
                    <Activity className="size-3.5 shrink-0" strokeWidth={1.8} aria-hidden />
                    {t.otelBadge}
                  </span>
                </div>

                <div className="overflow-x-auto">
                  <table className="w-full min-w-[600px] border-collapse text-left">
                    <thead>
                      <tr className="border-b border-border-light font-desc text-xs text-description">
                        <th className="px-6 py-3 font-normal">{t.colWorkload}</th>
                        <th className="px-4 py-3 text-right font-normal">{t.otelColOff}</th>
                        <th className="px-4 py-3 text-right font-normal">{t.otelCol100}</th>
                        <th className="px-6 py-3 text-right font-normal text-title">{t.otelCol10}</th>
                      </tr>
                    </thead>
                    <tbody className="divide-y divide-border-light font-mono text-sm tabular-nums">
                      {OTEL_COMPARISON_ROWS.map((row, i) => (
                        <tr
                          key={row.id}
                          className="bm-stagger animate-reveal hover:bg-fill-weak/50"
                          style={{ animationDelay: `${i * 55}ms` }}
                        >
                          <td className="px-6 py-3.5 text-title">{row.label}</td>
                          <td className="px-4 py-3.5 text-right text-subtitle">
                            {formatQps(row.offQps)} QPS
                            <span className="ml-2 text-xs text-description">{row.offP50} ms</span>
                          </td>
                          <td className="px-4 py-3.5 text-right text-description">
                            {formatQps(row.p100Qps)} QPS
                            <span className="ml-2 text-xs">({pctDelta(row.p100Qps, row.offQps)})</span>
                          </td>
                          <td className="px-6 py-3.5 text-right font-medium text-title">
                            {formatQps(row.p10Qps)} QPS
                            <span className="ml-2 text-xs text-success">
                              ({pctDelta(row.p10Qps, row.offQps)})
                            </span>
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>

                <div className="border-t border-border bg-fill-weak/40 px-6 py-4 font-desc text-sm leading-6 text-subtitle">
                  {t.otelNote}
                </div>
              </div>
            )}
          </div>
        </Section>

        {/* Section 5: Full-Stack Everything On, Colocation & v0.3.2 Fixes */}
        <Section
          id="stack"
          wrapClassName="pt-28"
          className="border-t border-border pt-10"
          onEnter={() => setStackEntered(true)}
        >
          <div className="max-w-[740px]">
            <SectionTitle>{t.stackTitle}</SectionTitle>
            <p className="m-0 mt-2 font-desc text-base leading-6 text-subtitle">{t.stackLead}</p>
          </div>

          <div className="mt-8 divide-y divide-border-light border-y border-border">
            {FULLSTACK_ROWS.map((row, i) => {
              const copy = t.stackRows[row.id]
              const ratio = row.qps / FULLSTACK_ROWS[0].qps
              const barCls =
                row.tone === 'danger'
                  ? 'bg-danger'
                  : row.tone === 'success'
                    ? 'bg-success'
                    : 'bg-primary'
              return (
                <div
                  key={row.id}
                  className="grid grid-cols-1 items-center gap-3 px-6 py-5 md:grid-cols-[minmax(0,1.25fr)_minmax(140px,1fr)_180px]"
                >
                  <div>
                    <div className="font-medium text-title">{copy.label}</div>
                    <div className="mt-1 font-desc text-sm text-description">{copy.sub}</div>
                  </div>
                  <div className="h-2.5 w-full overflow-hidden rounded-full bg-[var(--bm-bar-bg)]">
                    <span
                      className={cn('bm-bar block h-full rounded-full', barCls)}
                      style={{
                        transform: `scaleX(${stackBarsFilled ? ratio.toFixed(4) : 0})`,
                        transitionDelay: `${i * 110}ms`,
                      }}
                    />
                  </div>
                  <div className="flex items-baseline justify-between gap-2 font-mono tabular-nums md:flex-col md:items-end md:gap-0.5">
                    <span className="text-lg font-medium text-title">{formatQps(row.qps)} QPS</span>
                    <span
                      className={cn(
                        'text-xs',
                        row.tone === 'danger'
                          ? 'text-danger'
                          : row.tone === 'success'
                            ? 'text-success'
                            : 'text-description',
                      )}
                    >
                      P50 {row.p50Ms} ms · {row.deltaPct}
                    </span>
                  </div>
                </div>
              )
            })}
          </div>

          {/* v0.3.2 fixes ledger */}
          <div className="mt-14">
            <h3 className="m-0 text-xl font-medium tracking-[-0.01em] text-title">{t.fixesTitle}</h3>
            <div className="mt-4 grid grid-cols-1 border-y border-border md:grid-cols-2">
              {t.fixes.map((fix, i) => (
                <div
                  key={fix.title}
                  className={cn(
                    'px-6 py-5',
                    stackEntered && 'bm-stagger animate-reveal',
                    i < 2 && 'border-b border-border-light',
                    i === 2 && 'max-md:border-b max-md:border-border-light',
                    i % 2 === 0 && 'md:border-r md:border-border-light',
                  )}
                  style={stackEntered ? { animationDelay: `${i * 80}ms` } : undefined}
                >
                  <div className="flex items-center gap-2.5">
                    <span className="rounded-xs bg-fill px-1.5 py-0.5 font-mono text-xs font-medium text-title">
                      {fix.prio}
                    </span>
                    <span className="font-medium text-title">{fix.title}</span>
                  </div>
                  <p className="m-0 mt-2 font-desc text-sm leading-6 text-subtitle">{fix.detail}</p>
                </div>
              ))}
            </div>
          </div>

          {/* Closing navigation tiles — exact match to homepage Closing */}
          <nav
            aria-label={t.navDocs}
            className="mt-14 grid grid-cols-[repeat(auto-fit,minmax(220px,1fr))] gap-x-6"
          >
            {t.closingTiles.map((tile) => {
              const content = (
                <>
                  <span className="flex items-center justify-between gap-3 text-xl font-medium leading-[26px]">
                    {tile.title}
                    <ArrowRight className="size-[18px]" strokeWidth={1.8} aria-hidden />
                  </span>
                  <span className="mt-1 block font-desc text-description">{tile.sub}</span>
                </>
              )
              const cls =
                'block rounded-xs border-t border-border px-2 pb-6 pt-5 text-title no-underline transition-colors duration-100 hover:bg-fill-weak'

              if ('isRoute' in tile && tile.isRoute) {
                return (
                  <Link key={tile.title} to="/console" className={cls}>
                    {content}
                  </Link>
                )
              }
              return (
                <a key={tile.title} href={tile.href} className={cls}>
                  {content}
                </a>
              )
            })}
          </nav>
        </Section>
      </main>

      <footer className="mx-auto flex max-w-[1200px] flex-wrap items-center justify-between gap-x-6 gap-y-3 px-4 pb-10 pt-8 sm:px-8">
        <span className="inline-flex items-center gap-2.5 text-subtitle">
          <Logo className="size-5" />
          <span className="font-desc">
            {t.footTag} · {BENCH_META.versionMeasured} → {BENCH_META.versionFixed}
          </span>
        </span>
        <span className="inline-flex flex-wrap items-center gap-x-6 gap-y-1">
          <a
            href="https://github.com/evumi/berth"
            target="_blank"
            rel="noreferrer"
            className="inline-flex min-h-11 items-center rounded-xs text-subtitle hover:text-title"
          >
            {t.footGithub}
          </a>
          <a
            href="https://github.com/evumi/berth/issues"
            target="_blank"
            rel="noreferrer"
            className="inline-flex min-h-11 items-center rounded-xs text-subtitle hover:text-title"
          >
            {t.footIssues}
          </a>
          <span role="group" aria-label={t.langLabel} className="inline-flex flex-wrap items-center gap-4">
            {SUPPORTED_LANGS.map((l) => (
              <button
                key={l}
                type="button"
                aria-pressed={lang === l}
                onClick={() => setLang(l)}
                className={cn(
                  'min-h-11 rounded-xs px-1',
                  lang === l ? 'font-medium text-title' : 'text-subtitle hover:text-title',
                )}
              >
                {LANG_META[l].label}
              </button>
            ))}
          </span>
        </span>
      </footer>
    </div>
  )
}
