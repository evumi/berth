import * as React from 'react'
import { Activity, ArrowDownLeft, ArrowUpRight, Check, CircleHelp, Globe2, Layers3, LockKeyhole, Network, Pause, Play, Server, ShieldCheck, ShieldOff, TriangleAlert } from 'lucide-react'
import { useT } from '@/i18n'
import { counterRate, pushSample, type CounterSample } from '@/lib/flow'
import { formatRate } from '@/lib/edge-overview'
import type { WAFPlatformView } from '@/lib/waf'
import { FlowCanvas, type FlowBox, type FlowLane, type FlowPoint, type FlowSource } from './flow-canvas'
import { SEC_HEAD, SEC_BODY } from './project-settings'
import { Card, CardHeader, CardBody } from './ui/card'
import './waf-overview.css'

type NodeID = 'visitor' | 'traefik' | 'edge' | 'app' | 'waf'
type Tone = 'neutral' | 'good' | 'warning' | 'off'
type Link = { id: string; path: string; branch: boolean }
type Boxes = Record<NodeID, FlowBox>

const svgPath = (pts: FlowPoint[]) => pts.map((p, i) => `${i ? 'L' : 'M'} ${p.x} ${p.y}`).join(' ')

// The geometry both layers share: the SVG draws the lines and arrowheads from `links`, the
// canvas moves particles along `lanes`. Both follow the actual node bounds, including translated
// labels and the stacked layout under 480px.
function geometry(nodes: Boxes): { links: Link[]; lanes: FlowLane[] } {
  const vertical = nodes.traefik.y > nodes.visitor.y + 10
  const between = (a: FlowBox, b: FlowBox): FlowPoint[] => vertical
    ? [{ x: a.x + a.w / 2, y: a.y + a.h }, { x: b.x + b.w / 2, y: b.y }]
    : [{ x: a.x + a.w, y: a.y + a.h / 2 }, { x: b.x, y: b.y + b.h / 2 }]
  const visitorTraefik = between(nodes.visitor, nodes.traefik)
  const traefikEdge = between(nodes.traefik, nodes.edge)
  // Stacked, the edge → app line leaves to the left and runs down the gutter past the inspector.
  const edgeApp: FlowPoint[] = vertical
    ? [{ x: nodes.edge.x, y: nodes.edge.y + nodes.edge.h / 2 }, { x: 2, y: nodes.edge.y + nodes.edge.h / 2 }, { x: 2, y: nodes.app.y + nodes.app.h / 2 }, { x: nodes.app.x, y: nodes.app.y + nodes.app.h / 2 }]
    : between(nodes.edge, nodes.app)
  const edgeAppPath = vertical
    ? `M ${nodes.edge.x} ${nodes.edge.y + nodes.edge.h / 2} H 10 Q 2 ${nodes.edge.y + nodes.edge.h / 2} 2 ${nodes.edge.y + nodes.edge.h / 2 + 8} V ${nodes.app.y + nodes.app.h / 2 - 8} Q 2 ${nodes.app.y + nodes.app.h / 2} 10 ${nodes.app.y + nodes.app.h / 2} H ${nodes.app.x}`
    : svgPath(edgeApp)
  const from = nodes.edge, to = nodes.waf
  const x = from.x + from.w / 2, start = from.y + from.h, end = to.y
  const target = to.x + (vertical ? to.w / 2 : 34)
  const mid = (start + end) / 2
  const inspect: FlowPoint[] = vertical
    ? [{ x, y: start }, { x, y: end }]
    : [{ x, y: start }, { x, y: mid }, { x: target, y: mid }, { x: target, y: end }]
  const inspectPath = vertical
    ? `M ${x} ${start} V ${end}`
    : `M ${x} ${start} V ${mid - 6} Q ${x} ${mid} ${x + (target > x ? 6 : -6)} ${mid} H ${target - (target > x ? 6 : -6)} Q ${target} ${mid} ${target} ${mid + 6} V ${end}`
  const links: Link[] = [
    { id: 'visitor-traefik', path: svgPath(visitorTraefik), branch: false },
    { id: 'traefik-edge', path: svgPath(traefikEdge), branch: false },
    { id: 'edge-app', path: edgeAppPath, branch: false },
    { id: 'inspection', path: inspectPath, branch: true },
  ]
  const lanes: FlowLane[] = [
    { id: 'visitor-traefik', points: visitorTraefik, next: [{ lane: 'traefik-edge', p: 1 }] },
    { id: 'traefik-edge', points: traefikEdge, next: [{ lane: 'edge-inspect', p: 1 }] },
    { id: 'edge-inspect', points: inspect, next: [] },
    { id: 'inspect-return', points: [...inspect].reverse(), color: 'success', next: [{ lane: 'edge-app', p: 1 }] },
    // Blocked requests bounce off the inspector and fade in the gap above it, away from the return lane.
    { id: 'inspect-blocked', points: [{ x: target, y: end }, { x: target - 22, y: end - 14 }], color: 'danger', fade: true },
    { id: 'edge-app', points: edgeApp, color: 'success' },
  ]
  return { links, lanes }
}

function measure(canvas: HTMLElement): Boxes {
  const box = canvas.getBoundingClientRect()
  const bounds = (id: NodeID) => {
    const r = canvas.querySelector<HTMLElement>(`[data-flow-anchor="${id}"]`)!.getBoundingClientRect()
    return { x: r.x - box.x, y: r.y - box.y, w: r.width, h: r.height }
  }
  return { visitor: bounds('visitor'), traefik: bounds('traefik'), edge: bounds('edge'), app: bounds('app'), waf: bounds('waf') }
}

// Connections follow the actual node bounds, including translated labels and container resizing.
function useConnections(ref: React.RefObject<HTMLDivElement | null>) {
  const [links, setLinks] = React.useState<Link[]>([])
  React.useLayoutEffect(() => {
    const canvas = ref.current
    if (!canvas) return
    const draw = () => setLinks(geometry(measure(canvas)).links)
    const observer = new ResizeObserver(draw)
    observer.observe(canvas)
    canvas.querySelectorAll('[data-flow-anchor]').forEach(node => observer.observe(node))
    draw()
    return () => observer.disconnect()
  }, [ref])
  return links
}

export function WAFOverview({ view, updatedAt }: { view: WAFPlatformView; updatedAt?: number }) {
  const t = useT().extensions.waf
  const [selected, setSelected] = React.useState<NodeID>('waf')
  const [motion, setMotion] = React.useState(true)
  const ref = React.useRef<HTMLDivElement>(null)
  const links = useConnections(ref)
  const marker = React.useId().replace(/:/g, '')
  const online = view.nodes.filter(n => n.state === 'running')
  const reporting = view.nodes.filter(n => n.state !== 'offline' && n.state !== 'pending')
  const enabled = view.settings.enabled
  const ready = enabled && view.nodes.length > 0 && online.length === view.nodes.length
  const tone: Tone = !enabled ? 'off' : ready ? 'good' : view.nodes.length ? 'warning' : 'neutral'
  const StatusIcon = !enabled ? Pause : ready ? Check : view.nodes.length ? TriangleAlert : CircleHelp
  const status = !enabled ? t.status.off : ready ? t.status.running : view.nodes.length ? t.status.attention : t.status.waiting
  const proxy = view.settings.client_ip.mode === 'custom'
  const total = (key: 'inspections' | 'blocked' | 'logged' | 'timeouts' | 'failures') => reporting.reduce((sum, n) => sum + (n[key] || 0), 0)
  const inspections = total('inspections'), blocked = total('blocked')
  const troubled = total('timeouts') + total('failures') > 0

  // The flow runs at the rate the counters grew between the last two polls. The first sample
  // gives no rate yet, so a ready firewall idles until the next one.
  const [samples, setSamples] = React.useState<CounterSample[]>([])
  React.useEffect(() => {
    if (!ready) { setSamples([]); return }
    setSamples(s => pushSample(s, { at: updatedAt || Date.now(), inspections, blocked }))
  }, [ready, updatedAt, inspections, blocked])
  const live = counterRate(samples)
  const rate = ready ? live.rate ?? 0 : null
  const blockedShare = live.blockedShare
  const sources = React.useMemo<FlowSource[]>(() => [{ lane: 'visitor-traefik', rate }], [rate])
  const layout = React.useCallback((anchors: Record<string, FlowBox>) => {
    const boxes = anchors as Boxes
    if (!boxes.visitor || !boxes.traefik || !boxes.edge || !boxes.app || !boxes.waf) return []
    return geometry(boxes).lanes.map(lane => {
      if (lane.id === 'edge-inspect') return { ...lane, color: troubled ? 'warning' as const : undefined, next: [{ lane: 'inspect-return', p: 1 - blockedShare }, { lane: 'inspect-blocked', p: blockedShare }] }
      return lane
    })
  }, [blockedShare, troubled])

  const nodes = [
    { id: 'visitor' as const, icon: Globe2, title: proxy ? t.node.upstream : t.node.visitors, label: proxy ? t.node.customProxy : t.node.automatic },
    { id: 'traefik' as const, icon: Network, title: 'Traefik', label: t.node.ingress },
    { id: 'edge' as const, icon: Layers3, title: 'Berth Edge', label: t.node.edge },
    { id: 'app' as const, icon: Server, title: t.node.app, label: t.node.appLabel },
  ]
  const d = t.detail
  const detail = {
    visitor: { title: d.visitorTitle, body: proxy ? d.visitorProxy : d.visitorAutomatic },
    traefik: { title: d.traefikTitle, body: d.traefik },
    edge: { title: d.edgeTitle, body: d.edge },
    app: { title: d.appTitle, body: d.app },
    waf: { title: d.wafTitle, body: !enabled ? d.wafOff : !view.nodes.length ? d.wafNoNodes : d.wafOn },
  }[selected]
  const secondary = (['blocked', 'logged', 'timeouts', 'failures'] as const).map(key => ({ key, value: total(key), warn: (key === 'timeouts' || key === 'failures') && total(key) > 0 }))

  return <Card className="waf-overview" aria-label={t.overview}>
    <CardHeader className={SEC_HEAD} icon={<ShieldCheck />} title={t.flowTitle} description={t.flowDescription} actions={<span className="waf-flow-status" data-tone={tone}><StatusIcon size={14} aria-hidden="true" />{status}</span>} />
    <CardBody className={SEC_BODY}>
    <div className="waf-flow-frame">
      <div className="waf-flow-intro"><span><LockKeyhole size={14} aria-hidden="true" />{t.selectHint}</span>{ready && <span className="waf-flow-tools"><button type="button" aria-pressed={motion} onClick={() => setMotion(v => !v)} title={t.activity} aria-label={motion ? t.activityPause : t.activityPlay} data-testid="waf-flow-toggle">{motion ? <Pause size={12} /> : <Play size={12} />}{motion ? t.activityPause : t.activityPlay}</button></span>}</div>
      <div className="waf-flow-canvas" ref={ref}>
        <svg className="waf-flow-lines" aria-hidden="true">
          <defs><marker id={marker} markerWidth="7" markerHeight="7" refX="6" refY="3.5" orient="auto"><path d="M 1 1 L 5 3.5 L 1 6" fill="none" stroke="currentColor" strokeWidth="1.2" /></marker></defs>
          {links.map(link => <path key={link.id} d={link.path} className={link.branch ? 'waf-flow-branch' : 'waf-flow-route'} data-warn={link.branch && troubled ? '' : undefined} markerEnd={`url(#${marker})`} />)}
        </svg>
        <FlowCanvas layout={layout} sources={sources} paused={!motion} reducedHint={t.reducedHint} className="waf-flow-particles" data-testid="waf-flow-canvas" />
        {nodes.map(({ id, title, label, icon: Icon }) => <button key={id} type="button" data-flow-anchor={id} className={`waf-flow-node waf-flow-${id}`} aria-pressed={selected === id} onClick={() => setSelected(id)} aria-controls="waf-flow-detail">
          <span className="waf-flow-node-icon"><Icon aria-hidden="true" size={25} strokeWidth={1.5} /></span><span className="waf-flow-node-title">{title}</span><span className="waf-flow-node-label">{label}</span>
        </button>)}
        <button type="button" data-flow-anchor="waf" className="waf-flow-node waf-flow-inspector" aria-pressed={selected === 'waf'} onClick={() => setSelected('waf')} aria-controls="waf-flow-detail">
          <span className="waf-inspector-symbol" data-tone={tone}>{enabled ? <ShieldCheck size={25} strokeWidth={1.6} /> : <ShieldOff size={25} strokeWidth={1.6} />}</span>
          <span className="waf-inspector-copy"><span className="waf-flow-node-title">Coraza <span className="waf-inspector-crs">+ CRS</span></span><span className="waf-flow-node-label">{t.node.engine}</span></span>
          <span className="waf-inspector-phases"><span><ArrowUpRight size={13} />{t.node.request}</span><span><ArrowDownLeft size={13} />{t.node.headers}</span></span>
          <span className="waf-inspector-health" data-tone={tone}><StatusIcon size={13} />{ready ? t.node.running(online.length) : status}</span>
        </button>
      </div>
      <div className="waf-flow-bottom">
        <span><span className="waf-line-key" aria-hidden="true" />{t.legendForward}</span>
        <span><span className="waf-line-key waf-line-key-branch" aria-hidden="true" />{t.legendInspect}</span>
        {ready && <span className="waf-flow-caption" data-testid="waf-flow-caption" aria-live="polite">{live.rate === null ? t.liveWaiting : t.liveCaption(formatRate(live.rate), Math.round(live.blockedShare * 100))}</span>}
        <span className="waf-flow-scope">{t.legendScope}</span>
      </div>
      <div className="waf-flow-detail" id="waf-flow-detail" aria-live="polite"><span className="waf-detail-marker" aria-hidden="true" /><div><h4>{detail.title}</h4><p>{detail.body}</p></div></div>
      <div className="waf-flow-metrics">
        <div className="waf-metric-primary"><span className="waf-metric-value">{reporting.length ? inspections.toLocaleString() : '—'}</span><span className="waf-metric-label">{reporting.length ? t.metrics.inspections : t.metricsNone}</span></div>
        <dl>{secondary.map(m => <div key={m.key} data-warn={m.warn || undefined}><dt>{m.warn && <TriangleAlert size={12} aria-hidden="true" />}{t.metrics[m.key]}</dt><dd>{reporting.length ? m.value.toLocaleString() : '—'}</dd></div>)}</dl>
      </div>
      <footer className="waf-flow-footer"><span><Activity size={13} />{t.plugins(online.length, view.nodes.length)}</span><details><summary>{t.aboutCounts}</summary><p>{t.aboutCountsBody}</p></details></footer>
    </div>
    </CardBody>
  </Card>
}
