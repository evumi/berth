import * as React from 'react'
import { easeRate, flowState, particlesPerSecond, pickNext, type FlowNext, type FlowState } from '@/lib/flow'

// A traffic-flow picture: small particles travelling along lanes between anchor boxes, as many
// per second as the measured rate asks for. The anchors are real DOM nodes ([data-flow-anchor])
// in the canvas's parent (which must be positioned), measured with ResizeObserver, so translated
// labels and responsive layouts keep lining up. The canvas fills the parent and ignores pointer events.
//
// Lanes are polylines in canvas pixels, built by the caller's layout() from the anchor boxes. A
// particle spawns on a source lane and, at the end of a lane, continues on one of its `next`
// lanes by probability or ends. Rates ease in over a second when a new sample arrives, a rate
// of 0 keeps a faint idle drift, and a rate of null means the lane is off and nothing moves.

export type FlowBox = { x: number; y: number; w: number; h: number }
export type FlowPoint = { x: number; y: number }
export type FlowColor = 'neutral' | 'success' | 'warning' | 'danger'
export type FlowLane = {
  id: string
  points: FlowPoint[]
  /** How the canvas draws the lane itself; none when another layer (an SVG) already draws it. */
  stroke?: 'solid' | 'dashed' | 'none'
  arrow?: boolean
  /** Colour of the particles on this lane. */
  color?: FlowColor
  /** Particles fade out along the lane and end there, whatever `next` says. */
  fade?: boolean
  /** Where a particle goes at the end of this lane; the leftover probability ends it. */
  next?: FlowNext[]
}
export type FlowSource = {
  lane: string
  /** The real rate behind the lane (req/s or similar); 0 idles, null switches the lane off. */
  rate: number | null
  /** A pulse spawns `rate` particles per second as given and never counts as traffic. */
  kind?: 'traffic' | 'pulse'
}
export type FlowLayout = (anchors: Record<string, FlowBox>, size: { width: number; height: number }) => FlowLane[]

export type FlowCanvasProps = {
  /** Builds the lanes from the [data-flow-anchor] boxes found in the canvas's parent element. */
  layout: FlowLayout
  /** Re-measures the anchors when this changes (anchors added or removed). */
  layoutKey?: string
  sources: FlowSource[]
  paused?: boolean
  /** Shown when the user prefers reduced motion and the picture is static. */
  reducedHint?: string
  className?: string
  'data-testid'?: string
}

const POOL = 320
const TAIL = 10
const RADIUS = 1.8
const SPEED_MIN = 120, SPEED_MAX = 180
const LIVE_ALPHA = 0.9, IDLE_ALPHA = 0.35, PULSE_ALPHA = 0.75

type Lane = FlowLane & { cum: number[]; length: number }
type Particle = { lane: number; s: number; speed: number; alpha: number; alive: boolean }
type Spawner = { lane: number; from: number; to: number; since: number; acc: number; alpha: number }
type Palette = Record<FlowColor, string> & { line: string; dash: string }

function buildLane(lane: FlowLane): Lane {
  const cum = [0]
  for (let i = 1; i < lane.points.length; i++) {
    const a = lane.points[i - 1]!, b = lane.points[i]!
    cum.push(cum[i - 1]! + Math.hypot(b.x - a.x, b.y - a.y))
  }
  return { ...lane, cum, length: cum[cum.length - 1] ?? 0 }
}

function pointAt(lane: Lane, s: number, out: FlowPoint): FlowPoint {
  const pts = lane.points
  if (pts.length === 0) { out.x = 0; out.y = 0; return out }
  if (pts.length === 1 || s <= 0) { out.x = pts[0]!.x; out.y = pts[0]!.y; return out }
  for (let i = 1; i < pts.length; i++) {
    if (s <= lane.cum[i]!) {
      const seg = lane.cum[i]! - lane.cum[i - 1]!
      const t = seg > 0 ? (s - lane.cum[i - 1]!) / seg : 1
      out.x = pts[i - 1]!.x + (pts[i]!.x - pts[i - 1]!.x) * t
      out.y = pts[i - 1]!.y + (pts[i]!.y - pts[i - 1]!.y) * t
      return out
    }
  }
  out.x = pts[pts.length - 1]!.x; out.y = pts[pts.length - 1]!.y
  return out
}

/** The simulation and drawing, kept out of React so a frame allocates nothing. */
class FlowEngine {
  lanes: Lane[] = []
  index = new Map<string, number>()
  spawners = new Map<string, Spawner>()
  pool: Particle[] = Array.from({ length: POOL }, () => ({ lane: 0, s: 0, speed: 0, alpha: 0, alive: false }))
  palette: Palette = { neutral: '#777', success: '#2a7', warning: '#c70', danger: '#c33', line: '#ccc', dash: '#999' }
  private a: FlowPoint = { x: 0, y: 0 }
  private b: FlowPoint = { x: 0, y: 0 }

  setLanes(lanes: FlowLane[]) {
    const previous = this.index
    this.lanes = lanes.map(buildLane)
    this.index = new Map(this.lanes.map((l, i) => [l.id, i]))
    // Keep particles on their lane by id across a re-layout; drop those whose lane is gone.
    const ids = [...previous.entries()].reduce<Map<number, string>>((m, [id, i]) => m.set(i, id), new Map())
    for (const p of this.pool) {
      if (!p.alive) continue
      const next = this.index.get(ids.get(p.lane) ?? '')
      if (next === undefined) p.alive = false
      else { p.lane = next; p.s = Math.min(p.s, this.lanes[next]!.length) }
    }
    for (const [id, s] of this.spawners) {
      const next = this.index.get(id)
      if (next === undefined) this.spawners.delete(id); else s.lane = next
    }
  }

  setSources(sources: FlowSource[], now: number) {
    const seen = new Set<string>()
    for (const src of sources) {
      const lane = this.index.get(src.lane)
      if (lane === undefined || src.rate === null) continue
      seen.add(src.lane)
      const pulse = src.kind === 'pulse'
      const target = pulse ? Math.max(0, src.rate) : particlesPerSecond(src.rate)
      const alpha = pulse ? PULSE_ALPHA : src.rate > 0 ? LIVE_ALPHA : IDLE_ALPHA
      const s = this.spawners.get(src.lane)
      if (!s) this.spawners.set(src.lane, { lane, from: target, to: target, since: now, acc: Math.random(), alpha })
      else if (s.to !== target) { s.from = easeRate(s.from, s.to, now - s.since); s.to = target; s.since = now; s.alpha = alpha }
      else s.alpha = alpha
    }
    for (const id of [...this.spawners.keys()]) if (!seen.has(id)) this.spawners.delete(id)
  }

  clear() { for (const p of this.pool) p.alive = false }

  private spawn(lane: number, alpha: number) {
    for (const p of this.pool) {
      if (p.alive) continue
      p.alive = true; p.lane = lane; p.s = 0; p.alpha = alpha
      p.speed = SPEED_MIN + Math.random() * (SPEED_MAX - SPEED_MIN)
      return
    }
  }

  step(dtMs: number, now: number) {
    const dt = Math.min(dtMs, 100) / 1000
    for (const s of this.spawners.values()) {
      const lane = this.lanes[s.lane]
      if (!lane || lane.length <= 0) continue
      s.acc += easeRate(s.from, s.to, now - s.since) * dt
      while (s.acc >= 1) { this.spawn(s.lane, s.alpha); s.acc -= 1 + (Math.random() - 0.5) * 0.5 }
    }
    for (const p of this.pool) {
      if (!p.alive) continue
      const lane = this.lanes[p.lane]!
      p.s += p.speed * dt
      if (p.s < lane.length) continue
      const next = lane.fade ? null : pickNext(lane.next, Math.random())
      const to = next === null ? undefined : this.index.get(next)
      if (to === undefined) { p.alive = false; continue }
      p.s -= lane.length; p.lane = to
      // Particles leaving a lane with next lanes keep their alpha; the colour follows the lane.
    }
  }

  drawLanes(ctx: CanvasRenderingContext2D) {
    for (const lane of this.lanes) {
      if (!lane.stroke || lane.stroke === 'none' || lane.points.length < 2) continue
      ctx.beginPath()
      ctx.moveTo(lane.points[0]!.x, lane.points[0]!.y)
      for (let i = 1; i < lane.points.length; i++) ctx.lineTo(lane.points[i]!.x, lane.points[i]!.y)
      ctx.lineWidth = lane.stroke === 'dashed' ? 1.2 : 1.5
      ctx.strokeStyle = lane.stroke === 'dashed' ? this.palette.dash : this.palette.line
      ctx.setLineDash(lane.stroke === 'dashed' ? [4, 5] : [])
      ctx.stroke()
      ctx.setLineDash([])
      if (lane.arrow) {
        const end = lane.points[lane.points.length - 1]!, prev = lane.points[lane.points.length - 2]!
        const angle = Math.atan2(end.y - prev.y, end.x - prev.x)
        ctx.save(); ctx.translate(end.x, end.y); ctx.rotate(angle)
        ctx.beginPath(); ctx.moveTo(-5, -3.5); ctx.lineTo(0, 0); ctx.lineTo(-5, 3.5)
        ctx.lineWidth = 1.2; ctx.strokeStyle = this.palette.dash; ctx.stroke(); ctx.restore()
      }
    }
  }

  drawParticles(ctx: CanvasRenderingContext2D) {
    ctx.lineCap = 'round'
    for (const p of this.pool) {
      if (!p.alive) continue
      const lane = this.lanes[p.lane]!
      const alpha = p.alpha * (lane.fade ? 1 - p.s / lane.length : 1)
      if (alpha <= 0.01) continue
      const color = this.palette[lane.color ?? 'neutral']
      pointAt(lane, p.s, this.a)
      pointAt(lane, Math.max(0, p.s - TAIL), this.b)
      ctx.globalAlpha = alpha * 0.3
      ctx.strokeStyle = color; ctx.lineWidth = 2
      ctx.beginPath(); ctx.moveTo(this.b.x, this.b.y); ctx.lineTo(this.a.x, this.a.y); ctx.stroke()
      ctx.globalAlpha = alpha
      ctx.fillStyle = color
      ctx.beginPath(); ctx.arc(this.a.x, this.a.y, RADIUS, 0, Math.PI * 2); ctx.fill()
    }
    ctx.globalAlpha = 1
  }

  /** Reduced motion: a dot at the midpoint of every lane that has a rate, nothing moving. */
  drawStatic(ctx: CanvasRenderingContext2D, active: Set<string>) {
    for (const lane of this.lanes) {
      if (!active.has(lane.id) || lane.length <= 0) continue
      pointAt(lane, lane.length / 2, this.a)
      ctx.globalAlpha = 0.8
      ctx.fillStyle = this.palette[lane.color ?? 'neutral']
      ctx.beginPath(); ctx.arc(this.a.x, this.a.y, RADIUS, 0, Math.PI * 2); ctx.fill()
    }
    ctx.globalAlpha = 1
  }
}

/** Every lane a particle can reach from the source lanes that are on. */
function reachable(lanes: FlowLane[], sources: FlowSource[]): Set<string> {
  const byId = new Map(lanes.map((l) => [l.id, l]))
  const out = new Set<string>()
  const stack = sources.filter((s) => s.rate !== null).map((s) => s.lane)
  while (stack.length) {
    const id = stack.pop()!
    if (out.has(id)) continue
    const lane = byId.get(id)
    if (!lane) continue
    out.add(id)
    for (const n of lane.next ?? []) if (n.p > 0) stack.push(n.lane)
  }
  return out
}

const REDUCED = '(prefers-reduced-motion: reduce)'
function useReducedMotion(): boolean {
  return React.useSyncExternalStore(
    (f) => { const m = window.matchMedia(REDUCED); m.addEventListener('change', f); return () => m.removeEventListener('change', f) },
    () => window.matchMedia(REDUCED).matches,
    () => false,
  )
}

function readPalette(el: HTMLElement): Palette {
  const css = getComputedStyle(el)
  const token = (name: string, fallback: string) => css.getPropertyValue(name).trim() || fallback
  return {
    neutral: token('--text-subtitle', '#555'),
    success: token('--success-fg', '#13725c'),
    warning: token('--warning-fg', '#c2670c'),
    danger: token('--danger-fg', '#b9241c'),
    line: token('--border', '#ccc'),
    dash: token('--text-description', '#7a6f6b'),
  }
}

export function FlowCanvas({ layout, layoutKey = '', sources, paused = false, reducedHint, className, 'data-testid': testid }: FlowCanvasProps) {
  const canvasRef = React.useRef<HTMLCanvasElement>(null)
  const engine = React.useRef<FlowEngine | null>(null)
  if (!engine.current) engine.current = new FlowEngine()
  const layoutRef = React.useRef(layout)
  layoutRef.current = layout
  const sourcesRef = React.useRef(sources)
  sourcesRef.current = sources
  const reduced = useReducedMotion()
  const [visible, setVisible] = React.useState(true)
  const [hidden, setHidden] = React.useState(() => typeof document !== 'undefined' && document.hidden)
  const traffic = sources.filter((s) => s.kind !== 'pulse').map((s) => s.rate)
  const state: FlowState = flowState(traffic, { reduced, paused })
  const stateRef = React.useRef(state)
  stateRef.current = state

  // One static frame: the lanes, then whatever the state leaves on them.
  const drawFrame = React.useCallback(() => {
    const canvas = canvasRef.current, e = engine.current
    if (!canvas || !e) return
    const ctx = canvas.getContext('2d')
    if (!ctx) return
    const dpr = window.devicePixelRatio || 1
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0)
    ctx.clearRect(0, 0, canvas.width / dpr, canvas.height / dpr)
    e.drawLanes(ctx)
    const s = stateRef.current
    if (s === 'reduced') e.drawStatic(ctx, reachable(e.lanes, sourcesRef.current))
    else if (s !== 'off') e.drawParticles(ctx)
  }, [])

  // Measure the anchors whenever they or the container move, and size the bitmap for the DPR.
  React.useLayoutEffect(() => {
    const canvas = canvasRef.current, host = canvas?.parentElement, e = engine.current
    if (!host || !canvas || !e) return
    const measure = () => {
      const box = canvas.getBoundingClientRect()
      const dpr = window.devicePixelRatio || 1
      const width = Math.round(box.width), height = Math.round(box.height)
      if (canvas.width !== Math.round(width * dpr) || canvas.height !== Math.round(height * dpr)) {
        canvas.width = Math.round(width * dpr); canvas.height = Math.round(height * dpr)
      }
      const anchors: Record<string, FlowBox> = {}
      host.querySelectorAll<HTMLElement>('[data-flow-anchor]').forEach((el) => {
        const r = el.getBoundingClientRect()
        anchors[el.dataset.flowAnchor!] = { x: r.x - box.x, y: r.y - box.y, w: r.width, h: r.height }
      })
      e.palette = readPalette(canvas)
      e.setLanes(layoutRef.current(anchors, { width, height }))
      e.setSources(sourcesRef.current, performance.now())
      drawFrame()
    }
    const observer = new ResizeObserver(measure)
    observer.observe(host)
    host.querySelectorAll('[data-flow-anchor]').forEach((el) => observer.observe(el))
    const theme = new MutationObserver(measure)
    theme.observe(document.documentElement, { attributes: true, attributeFilter: ['data-theme'] })
    measure()
    return () => { observer.disconnect(); theme.disconnect() }
  }, [layoutKey, drawFrame])

  // A new sample eases the spawners to the new rates; off lanes drop their particles.
  React.useEffect(() => {
    const e = engine.current
    if (!e) return
    e.setSources(sources, performance.now())
    if (state === 'off') e.clear()
    drawFrame()
  }, [sources, state, drawFrame])

  React.useEffect(() => {
    const canvas = canvasRef.current
    if (!canvas) return
    const io = new IntersectionObserver((entries) => setVisible(entries.some((x) => x.isIntersecting)))
    io.observe(canvas)
    const onVisibility = () => setHidden(document.hidden)
    document.addEventListener('visibilitychange', onVisibility)
    return () => { io.disconnect(); document.removeEventListener('visibilitychange', onVisibility) }
  }, [])

  const running = (state === 'live' || state === 'idle') && visible && !hidden
  React.useEffect(() => {
    if (!running) return
    const e = engine.current!
    let frame = 0, last = performance.now()
    const tick = (now: number) => {
      e.step(now - last, now)
      last = now
      drawFrame()
      frame = requestAnimationFrame(tick)
    }
    frame = requestAnimationFrame(tick)
    return () => cancelAnimationFrame(frame)
  }, [running, drawFrame])

  return <>
    <canvas ref={canvasRef} className={className} data-flow-state={state} data-testid={testid} aria-hidden="true" style={{ position: 'absolute', inset: 0, width: '100%', height: '100%', pointerEvents: 'none' }} />
    {state === 'reduced' && reducedHint && <span className="flow-reduced-hint" style={{ position: 'absolute', right: 0, bottom: 0, fontSize: 11, color: 'var(--text-description)', pointerEvents: 'none' }}>{reducedHint}</span>}
  </>
}

/** A straight lane from the right edge of one box to the left edge of another, at their middles. */
export function rightToLeft(from: FlowBox, to: FlowBox): FlowPoint[] {
  return [{ x: from.x + from.w, y: from.y + from.h / 2 }, { x: to.x, y: to.y + to.h / 2 }]
}
/** A straight lane from the bottom of one box to the top of another, at their centres. */
export function bottomToTop(from: FlowBox, to: FlowBox): FlowPoint[] {
  return [{ x: from.x + from.w / 2, y: from.y + from.h }, { x: to.x + to.w / 2, y: to.y }]
}
