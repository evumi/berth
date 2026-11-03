import * as React from 'react'
import { Globe2, Layers3, Network, Pause, Play, Server, ShieldOff, RotateCcw, Waypoints } from 'lucide-react'
import { useEdgeOverviewText } from '@/i18n/edge-overview'
import { cacheHitShare, edgeLaneRate, wafDropShare } from '@/lib/flow'
import { formatRate, rowState, type EdgeOverview, type EdgeOverviewNode } from '@/lib/edge-overview'
import { FlowCanvas, type FlowBox, type FlowLane, type FlowPoint, type FlowSource } from './flow-canvas'
import { Card, CardBody, CardHeader } from './ui/card'
import './edge-flow.css'

// The Traffic block of the Edge overview: one lane per ingress node from the shared Visitors
// box through the node's Traefik and Edge to its apps, with cache hits turning off into the
// cache chip, WAF blocks dropping into the WAF chip, and a dashed control lane from the node up
// to the panel. Rates and shares come from the same 10 s overview poll as the rows below.

const CONTROL_PULSE = 0.6

/** A short lane from a box into a chip beside it, whichever side the layout put the chip on. */
function stub(box: FlowBox, chip: FlowBox): FlowPoint[] {
  const cx = box.x + box.w / 2, cy = box.y + box.h / 2
  if (chip.y + chip.h <= box.y + 1) return [{ x: cx, y: box.y }, { x: chip.x + chip.w / 2, y: chip.y + chip.h }]
  if (chip.y >= box.y + box.h - 1) return [{ x: cx, y: box.y + box.h }, { x: chip.x + chip.w / 2, y: chip.y }]
  const y = chip.y + chip.h / 2
  return chip.x >= box.x + box.w ? [{ x: box.x + box.w, y }, { x: chip.x, y }] : [{ x: box.x, y }, { x: chip.x + chip.w, y: cy }]
}

type NodeShares = { id: string; hit: number; drop: number; control: 'mesh' | 'public' | null }

export function edgeFlowLayout(rows: NodeShares[]): (anchors: Record<string, FlowBox>) => FlowLane[] {
  return (anchors) => {
    const internet = anchors.internet
    if (!internet) return []
    const lanes: FlowLane[] = []
    for (const row of rows) {
      const node = anchors[`node-${row.id}`], edge = anchors[`edge-${row.id}`], apps = anchors[`apps-${row.id}`]
      const panel = anchors[`panel-${row.id}`], cache = anchors[`cache-${row.id}`], waf = anchors[`waf-${row.id}`]
      if (!node || !edge || !apps || !panel || !cache || !waf) continue
      const stacked = node.x < internet.x + internet.w - 1
      const mid = (b: FlowBox) => b.y + b.h / 2
      // Side by side, the lanes fan out from the Visitors box through a shared trunk; stacked,
      // every node is fed from a gutter running down the left of the column.
      const gutter = Math.max(2, node.x - 12)
      const trunk = internet.x + internet.w + (node.x - internet.x - internet.w) / 2
      const into: FlowPoint[] = stacked
        ? [{ x: internet.x + 24, y: internet.y + internet.h }, { x: internet.x + 24, y: internet.y + internet.h + 10 }, { x: gutter, y: internet.y + internet.h + 10 }, { x: gutter, y: mid(node) }, { x: node.x, y: mid(node) }]
        : Math.abs(mid(node) - mid(internet)) < 1
          ? [{ x: internet.x + internet.w, y: mid(node) }, { x: node.x, y: mid(node) }]
          : [{ x: internet.x + internet.w, y: mid(internet) }, { x: trunk, y: mid(internet) }, { x: trunk, y: mid(node) }, { x: node.x, y: mid(node) }]
      // Stacked boxes share a left edge but not a width, so the lane drops from the narrower centre.
      const across = (a: FlowBox, b: FlowBox): FlowPoint[] => stacked
        ? [{ x: Math.min(a.x + a.w / 2, b.x + b.w / 2), y: a.y + a.h }, { x: Math.min(a.x + a.w / 2, b.x + b.w / 2), y: b.y }]
        : [{ x: a.x + a.w, y: mid(a) }, { x: b.x, y: mid(b) }]
      const rest = Math.max(0, 1 - row.hit - row.drop)
      lanes.push(
        { id: `in-${row.id}`, points: into, stroke: 'solid', arrow: true, next: [{ lane: `te-${row.id}`, p: 1 }] },
        { id: `te-${row.id}`, points: across(node, edge), stroke: 'solid', arrow: true, next: [{ lane: `cache-${row.id}`, p: row.hit }, { lane: `waf-${row.id}`, p: row.drop }, { lane: `ea-${row.id}`, p: rest }] },
        { id: `cache-${row.id}`, points: stub(edge, cache), stroke: 'solid', color: 'success' },
        { id: `waf-${row.id}`, points: stub(edge, waf), stroke: 'solid', color: 'danger' },
        { id: `ea-${row.id}`, points: across(edge, apps), stroke: 'solid', arrow: true },
        { id: `ctl-${row.id}`, points: stub(node, panel), stroke: 'dashed', color: row.control === 'mesh' ? 'success' : 'neutral' },
      )
    }
    return lanes
  }
}

export function EdgeTraffic({ view }: { view: EdgeOverview }) {
  const t = useEdgeOverviewText().flow
  const [motion, setMotion] = React.useState(true)
  const ref = React.useRef<HTMLDivElement>(null)
  const nodes = view.nodes
  const shares = nodes.map<NodeShares & { rate: number | null; n: EdgeOverviewNode }>((n) => {
    const rate = edgeLaneRate(n)
    return { id: n.node, n, rate, hit: cacheHitShare(n.cache), drop: wafDropShare(n.waf?.blocked_24h, rate), control: n.connected && n.control ? n.control.path : null }
  })
  const layoutKey = shares.map((s) => `${s.id}:${s.hit.toFixed(3)}:${s.drop.toFixed(4)}:${s.control}`).join('|')
  const layout = React.useMemo(() => edgeFlowLayout(shares.map(({ id, hit, drop, control }) => ({ id, hit, drop, control }))), [layoutKey]) // eslint-disable-line react-hooks/exhaustive-deps
  const sourcesKey = shares.map((s) => `${s.id}:${s.rate}:${s.control}`).join('|')
  const sources = React.useMemo<FlowSource[]>(() => shares.flatMap<FlowSource>((s) => [
    { lane: `in-${s.id}`, rate: s.rate },
    { lane: `ctl-${s.id}`, rate: s.control ? CONTROL_PULSE : null, kind: 'pulse' },
  ]), [sourcesKey]) // eslint-disable-line react-hooks/exhaustive-deps
  const anyOn = shares.some((s) => s.rate !== null)
  return (
    <Card data-testid="edge-flow">
      <CardHeader
        title={t.title}
        description={t.description}
        actions={anyOn && (
          <button type="button" className="edge-flow-toggle" aria-pressed={motion} onClick={() => setMotion((v) => !v)} data-testid="edge-flow-toggle">
            {motion ? <Pause size={12} /> : <Play size={12} />}{motion ? t.pause : t.play}
          </button>
        )}
      />
      <CardBody>
        <div className="edge-flow" ref={ref} style={{ '--edge-flow-rows': nodes.length } as React.CSSProperties}>
          <FlowCanvas layout={layout} layoutKey={layoutKey} sources={sources} paused={!motion} reducedHint={t.reduced} data-testid="edge-flow-canvas" />
          <div className="edge-flow-box edge-flow-internet" data-flow-anchor="internet">
            <Globe2 size={20} strokeWidth={1.5} aria-hidden="true" />
            <span className="edge-flow-title">{t.visitors}</span>
          </div>
          {shares.map(({ n, rate, hit, control }) => {
            const state = rowState(n)
            const off = rate === null
            return (
              <React.Fragment key={n.node}>
                <div className="edge-flow-cell" data-testid={`edge-flow-row-${n.node}`} data-off={off || undefined}>
                  <span className="edge-flow-chip" data-flow-anchor={`panel-${n.node}`} data-tone={control === 'mesh' ? 'good' : control ? 'neutral' : 'off'} title={control === 'mesh' ? t.controlMesh : control ? t.controlPublic : t.controlNone}>
                    <Waypoints size={11} aria-hidden="true" />{t.panel}
                  </span>
                  <div className="edge-flow-box" data-flow-anchor={`node-${n.node}`}>
                    <Network size={18} strokeWidth={1.5} aria-hidden="true" />
                    <span className="edge-flow-title">{n.name}</span>
                    <span className="edge-flow-label" data-testid={`edge-flow-rate-${n.node}`}>
                      {state === 'offline' ? t.offline : state === 'edge_off' ? t.edgeOff : state !== 'serving' ? t.activating : n.http ? t.rate(formatRate(n.http.requests_per_second)) : t.noRate}
                    </span>
                  </div>
                  <span className="edge-flow-chip edge-flow-chip-spacer" aria-hidden="true" />
                </div>
                <div className="edge-flow-cell" data-off={off || undefined}>
                  <span className="edge-flow-chip" data-flow-anchor={`cache-${n.node}`} data-tone={hit > 0 ? 'good' : undefined}>
                    <RotateCcw size={11} aria-hidden="true" />{t.cache}{n.cache?.enabled ? ` ${Math.round(hit * 100)}%` : ''}
                  </span>
                  <div className="edge-flow-box edge-flow-edge" data-flow-anchor={`edge-${n.node}`}>
                    <Layers3 size={18} strokeWidth={1.5} aria-hidden="true" />
                    <span className="edge-flow-title">{t.edge}</span>
                    <span className="edge-flow-label">{t.edgeLabel}</span>
                  </div>
                  <span className="edge-flow-chip" data-flow-anchor={`waf-${n.node}`} data-tone={n.waf && n.waf.blocked_24h ? 'bad' : undefined}>
                    <ShieldOff size={11} aria-hidden="true" />{t.waf}{n.waf?.blocked_24h !== null && n.waf?.blocked_24h !== undefined ? ` ${n.waf.blocked_24h}` : ''}
                  </span>
                </div>
                <div className="edge-flow-cell" data-off={off || undefined}>
                  <span className="edge-flow-chip edge-flow-chip-spacer" aria-hidden="true" />
                  <div className="edge-flow-box" data-flow-anchor={`apps-${n.node}`}>
                    <Server size={18} strokeWidth={1.5} aria-hidden="true" />
                    <span className="edge-flow-title">{t.apps}</span>
                    <span className="edge-flow-label">{t.appsLabel}</span>
                  </div>
                  <span className="edge-flow-chip edge-flow-chip-spacer" aria-hidden="true" />
                </div>
              </React.Fragment>
            )
          })}
        </div>
        <p className="edge-flow-legend">{t.legend}</p>
      </CardBody>
    </Card>
  )
}
