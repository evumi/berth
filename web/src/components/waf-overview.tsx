import * as React from 'react'
import { Activity, ArrowDownLeft, ArrowUpRight, Check, CircleHelp, Cloud, Globe2, Layers3, LockKeyhole, Network, Pause, Play, Server, ShieldCheck, ShieldOff, TriangleAlert } from 'lucide-react'
import { useT } from '@/i18n'
import type { WAFPlatformView } from '@/lib/waf'
import { SEC_HEAD, SEC_BODY } from './project-settings'
import { Card, CardHeader, CardBody } from './ui/card'
import './waf-overview.css'

type NodeID = 'visitor' | 'traefik' | 'edge' | 'app' | 'waf'
type Tone = 'neutral' | 'good' | 'warning' | 'off'
type Link = { id: string; path: string; branch: boolean }

// Connections follow the actual node bounds, including translated labels and container resizing.
function useConnections(ref: React.RefObject<HTMLDivElement | null>) {
  const [links, setLinks] = React.useState<Link[]>([])
  React.useLayoutEffect(() => {
    const canvas = ref.current
    if (!canvas) return
    const draw = () => {
      const box = canvas.getBoundingClientRect()
      const bounds = (id: NodeID) => {
        const r = canvas.querySelector<HTMLElement>(`[data-flow-node="${id}"]`)!.getBoundingClientRect()
        return { x: r.x - box.x, y: r.y - box.y, w: r.width, h: r.height }
      }
      const nodes = { visitor: bounds('visitor'), traefik: bounds('traefik'), edge: bounds('edge'), app: bounds('app'), waf: bounds('waf') }
      const vertical = nodes.traefik.y > nodes.visitor.y + 10
      const chain: [NodeID, NodeID][] = [['visitor', 'traefik'], ['traefik', 'edge'], ['edge', 'app']]
      const next = chain.map(([a, b]) => {
        const from = nodes[a], to = nodes[b]
        let path = `M ${from.x + from.w} ${from.y + from.h / 2} L ${to.x} ${to.y + to.h / 2}`
        if (vertical) {
          const x = from.x + from.w / 2, start = from.y + from.h, end = to.y
          path = a === 'edge'
            ? `M ${from.x} ${from.y + from.h / 2} H 10 Q 2 ${from.y + from.h / 2} 2 ${from.y + from.h / 2 + 8} V ${to.y + to.h / 2 - 8} Q 2 ${to.y + to.h / 2} 10 ${to.y + to.h / 2} H ${to.x}`
            : `M ${x} ${start} L ${to.x + to.w / 2} ${end}`
        }
        return { id: `${a}-${b}`, path, branch: false }
      })
      const from = nodes.edge, to = nodes.waf
      const x = from.x + from.w / 2, start = from.y + from.h, end = to.y
      const target = to.x + (vertical ? to.w / 2 : 34)
      const mid = (start + end) / 2
      next.push({ id: 'inspection', path: vertical ? `M ${x} ${start} V ${end}` : `M ${x} ${start} V ${mid - 6} Q ${x} ${mid} ${x + (target > x ? 6 : -6)} ${mid} H ${target - (target > x ? 6 : -6)} Q ${target} ${mid} ${target} ${mid + 6} V ${end}`, branch: true })
      setLinks(next)
    }
    const observer = new ResizeObserver(draw)
    observer.observe(canvas)
    canvas.querySelectorAll('[data-flow-node]').forEach(node => observer.observe(node))
    draw()
    return () => observer.disconnect()
  }, [ref])
  return links
}

export function WAFOverview({ view }: { view: WAFPlatformView }) {
  const t = useT().extensions.waf
  const [selected, setSelected] = React.useState<NodeID>('waf')
  const [motion, setMotion] = React.useState(true)
  const ref = React.useRef<HTMLDivElement>(null)
  const svg = React.useRef<SVGSVGElement>(null)
  const links = useConnections(ref)
  const marker = React.useId().replace(/:/g, '')
  const online = view.nodes.filter(n => n.state === 'running')
  const reporting = view.nodes.filter(n => n.state !== 'offline' && n.state !== 'pending')
  const enabled = view.settings.enabled
  const ready = enabled && view.nodes.length > 0 && online.length === view.nodes.length
  const tone: Tone = !enabled ? 'off' : ready ? 'good' : view.nodes.length ? 'warning' : 'neutral'
  const StatusIcon = !enabled ? Pause : ready ? Check : view.nodes.length ? TriangleAlert : CircleHelp
  const status = !enabled ? t.status.off : ready ? t.status.running : view.nodes.length ? t.status.attention : t.status.waiting
  const cloud = view.settings.client_ip.mode === 'cloudflare'
  const proxy = view.settings.client_ip.mode === 'custom'
  const total = (key: 'inspections' | 'blocked' | 'logged' | 'timeouts' | 'failures') => reporting.reduce((sum, n) => sum + (n[key] || 0), 0)
  const inspections = total('inspections')

  // The flow plays once when nodes report more inspections than last time: it marks real
  // traffic, not a decorative loop. Reduced motion and the toggle both suppress it.
  const seen = React.useRef<number | null>(null)
  React.useEffect(() => {
    const before = seen.current
    seen.current = inspections
    if (before === null || inspections <= before || !ready || !motion) return
    if (window.matchMedia?.('(prefers-reduced-motion: reduce)').matches) return
    svg.current?.querySelectorAll<SVGAnimationElement>('animate, animateMotion').forEach(a => { try { a.beginElement() } catch { /* SMIL unsupported */ } })
  }, [inspections, ready, motion])

  const nodes = [
    { id: 'visitor' as const, icon: cloud ? Cloud : Globe2, title: cloud ? 'Cloudflare' : proxy ? t.node.upstream : t.node.visitors, label: cloud ? t.node.trustedRanges : proxy ? t.node.customProxy : t.node.publicRequests },
    { id: 'traefik' as const, icon: Network, title: 'Traefik', label: t.node.ingress },
    { id: 'edge' as const, icon: Layers3, title: 'Berth Edge', label: t.node.edge },
    { id: 'app' as const, icon: Server, title: t.node.app, label: t.node.appLabel },
  ]
  const d = t.detail
  const detail = {
    visitor: { title: cloud ? d.visitorCloudTitle : d.visitorTitle, body: cloud ? d.visitorCloud : proxy ? d.visitorProxy : d.visitorDirect },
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
      <div className="waf-flow-intro"><span><LockKeyhole size={14} aria-hidden="true" />{t.selectHint}</span>{ready && <span className="waf-flow-tools"><button type="button" aria-pressed={motion} onClick={() => setMotion(v => !v)} title={t.activity} aria-label={motion ? t.activityPause : t.activityPlay}>{motion ? <Pause size={12} /> : <Play size={12} />}{motion ? t.activityPause : t.activityPlay}</button></span>}</div>
      <div className="waf-flow-canvas" ref={ref}>
        <svg className="waf-flow-lines" aria-hidden="true" ref={svg}>
          <defs><marker id={marker} markerWidth="7" markerHeight="7" refX="6" refY="3.5" orient="auto"><path d="M 1 1 L 5 3.5 L 1 6" fill="none" stroke="currentColor" strokeWidth="1.2" /></marker></defs>
          {links.map((link, i) => {
            const start = link.branch ? 0.30 : i === 2 ? 0.66 : i * 0.30
            const end = link.branch ? 0.66 : start + 0.30
            return <React.Fragment key={link.id}>
              <path d={link.path} className={link.branch ? 'waf-flow-branch' : 'waf-flow-route'} markerEnd={`url(#${marker})`} />
              {ready && <g className="waf-flow-particle" opacity="0">
                <path d="M -3 0 H 3" />
                <animate attributeName="opacity" begin="indefinite" dur="1.8s" fill="remove" values="0;0;1;1;0;0" keyTimes={`0;${start};${start + 0.02};${end - 0.02};${end};1`} />
                <animateMotion begin="indefinite" dur="1.8s" fill="remove" path={link.path} rotate="auto" keyPoints={link.branch ? '0;0;1;0;0' : '0;0;1;1'} keyTimes={link.branch ? `0;${start};${(start + end) / 2};${end};1` : `0;${start};${end};1`} calcMode="linear" />
              </g>}
            </React.Fragment>
          })}
        </svg>
        {nodes.map(({ id, title, label, icon: Icon }) => <button key={id} type="button" data-flow-node={id} className={`waf-flow-node waf-flow-${id}`} aria-pressed={selected === id} onClick={() => setSelected(id)} aria-controls="waf-flow-detail">
          <span className="waf-flow-node-icon"><Icon aria-hidden="true" size={25} strokeWidth={1.5} /></span><span className="waf-flow-node-title">{title}</span><span className="waf-flow-node-label">{label}</span>
        </button>)}
        <button type="button" data-flow-node="waf" className="waf-flow-node waf-flow-inspector" aria-pressed={selected === 'waf'} onClick={() => setSelected('waf')} aria-controls="waf-flow-detail">
          <span className="waf-inspector-symbol" data-tone={tone}>{enabled ? <ShieldCheck size={25} strokeWidth={1.6} /> : <ShieldOff size={25} strokeWidth={1.6} />}</span>
          <span className="waf-inspector-copy"><span className="waf-flow-node-title">Coraza <span className="waf-inspector-crs">+ CRS</span></span><span className="waf-flow-node-label">{t.node.engine}</span></span>
          <span className="waf-inspector-phases"><span><ArrowUpRight size={13} />{t.node.request}</span><span><ArrowDownLeft size={13} />{t.node.headers}</span></span>
          <span className="waf-inspector-health" data-tone={tone}><StatusIcon size={13} />{ready ? t.node.running(online.length) : status}</span>
        </button>
      </div>
      <div className="waf-flow-bottom"><span><span className="waf-line-key" aria-hidden="true" />{t.legendForward}</span><span><span className="waf-line-key waf-line-key-branch" aria-hidden="true" />{t.legendInspect}</span><span className="waf-flow-scope">{t.legendScope}</span></div>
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
