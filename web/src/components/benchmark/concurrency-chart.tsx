import { formatQps, maxSweepQps, type SweepGroup, type SweepPoint } from './data'

interface ConcurrencyChartProps {
  group: SweepGroup
  activeIndex: number
  onSelectIndex: (index: number) => void
  primaryLabel: string
  compareLabel: string
  thirdLabel?: string
  ariaLabel: string
  /** Incrementing or changing this key replays the SVG line draw animation. */
  animateKey?: string
  reducedMotion?: boolean
}

const W = 820
const H = 264
const PAD = { top: 26, right: 24, bottom: 38, left: 60 }
const PLOT_W = W - PAD.left - PAD.right
const PLOT_H = H - PAD.top - PAD.bottom

function niceCeiling(rawMax: number): number {
  if (rawMax <= 1000) return Math.ceil(rawMax / 200) * 200
  if (rawMax <= 2000) return Math.ceil(rawMax / 500) * 500
  return Math.ceil(rawMax / 1000) * 1000
}

function buildPath(
  points: readonly SweepPoint[],
  getter: (p: SweepPoint) => number | null | undefined,
  xAt: (i: number) => number,
  yAt: (v: number) => number,
): string {
  let d = ''
  let open = false
  points.forEach((p, i) => {
    const val = getter(p)
    if (val == null) {
      open = false
      return
    }
    const cmd = open ? 'L' : 'M'
    d += `${cmd}${xAt(i).toFixed(1)},${yAt(val).toFixed(1)} `
    open = true
  })
  return d.trim()
}

export function ConcurrencyChart({
  group,
  activeIndex,
  onSelectIndex,
  primaryLabel,
  compareLabel,
  thirdLabel,
  ariaLabel,
  animateKey = group.id,
  reducedMotion = false,
}: ConcurrencyChartProps) {
  const { points } = group
  const yMax = niceCeiling(maxSweepQps(group) * 1.06)
  const ticks = [0, 0.25, 0.5, 0.75, 1].map((ratio) => Math.round(yMax * ratio))

  const xAt = (i: number) => {
    if (points.length <= 1) return PAD.left + PLOT_W / 2
    return PAD.left + (i / (points.length - 1)) * PLOT_W
  }
  const yAt = (v: number) => PAD.top + PLOT_H - (v / yMax) * PLOT_H

  const primaryPath = buildPath(points, (p) => p.primaryQps, xAt, yAt)
  const comparePath = buildPath(points, (p) => p.compareQps, xAt, yAt)
  const thirdPath = thirdLabel ? buildPath(points, (p) => p.thirdQps, xAt, yAt) : ''

  const safeIdx = Math.min(Math.max(activeIndex, 0), points.length - 1)
  const activePoint = points[safeIdx]!
  const activeX = xAt(safeIdx)

  return (
    <div className="w-full overflow-x-auto">
      <svg
        viewBox={`0 0 ${W} ${H}`}
        role="img"
        aria-label={ariaLabel}
        className="block h-auto min-w-[540px] w-full select-none"
      >
        {/* Horizontal hairline grid */}
        {ticks.map((tick) => {
          const y = yAt(tick)
          return (
            <g key={tick}>
              <line
                x1={PAD.left}
                x2={W - PAD.right}
                y1={y}
                y2={y}
                stroke="var(--bm-chart-grid)"
                strokeWidth={1}
                strokeDasharray={tick === 0 ? undefined : '2 4'}
              />
              <text
                x={PAD.left - 10}
                y={y + 4}
                textAnchor="end"
                className="fill-[var(--text-description)] font-mono text-[11px]"
              >
                {formatQps(tick)}
              </text>
            </g>
          )
        })}

        {/* Smoothly gliding active vertical crosshair */}
        <line
          x1={0}
          x2={0}
          y1={PAD.top}
          y2={PAD.top + PLOT_H}
          stroke="var(--border)"
          strokeWidth={1}
          className="bm-crosshair"
          style={{ transform: `translateX(${activeX.toFixed(1)}px)` }}
        />

        {/* Animated series paths (remounted on animateKey to replay stroke draw cleanly) */}
        <g key={animateKey}>
          {comparePath && (
            <path
              d={comparePath}
              fill="none"
              stroke="var(--bm-compare)"
              strokeWidth={2}
              strokeDasharray="5 4"
              strokeLinecap="round"
              strokeLinejoin="round"
              className={reducedMotion ? undefined : 'bm-chart-dashed'}
            />
          )}

          {thirdPath && (
            <path
              d={thirdPath}
              pathLength={1}
              fill="none"
              stroke="var(--success)"
              strokeWidth={2.2}
              strokeLinecap="round"
              strokeLinejoin="round"
              className={reducedMotion ? undefined : 'bm-chart-line bm-chart-line-2'}
            />
          )}

          {primaryPath && (
            <path
              d={primaryPath}
              pathLength={1}
              fill="none"
              stroke="var(--accent)"
              strokeWidth={2.5}
              strokeLinecap="round"
              strokeLinejoin="round"
              className={reducedMotion ? undefined : 'bm-chart-line'}
            />
          )}
        </g>

        {/* Dots & interactive columns */}
        {points.map((p, i) => {
          const cx = xAt(i)
          const isActive = i === safeIdx
          const colW = points.length > 1 ? PLOT_W / (points.length - 1) : PLOT_W
          return (
            <g key={p.c}>
              <rect
                x={cx - colW / 2}
                y={PAD.top}
                width={colW}
                height={PLOT_H + 28}
                fill="transparent"
                className="cursor-pointer"
                role="button"
                tabIndex={0}
                aria-label={`c=${p.c}, ${primaryLabel}: ${p.primaryQps ?? '-'} QPS, ${compareLabel}: ${p.compareQps ?? '-'} QPS`}
                onClick={() => onSelectIndex(i)}
                onKeyDown={(e) => {
                  if (e.key === 'Enter' || e.key === ' ') {
                    e.preventDefault()
                    onSelectIndex(i)
                  }
                }}
              />

              {p.compareQps != null && (
                <circle
                  cx={cx}
                  cy={yAt(p.compareQps)}
                  r={isActive ? 5 : 3.5}
                  fill={isActive ? 'var(--bg)' : 'var(--bm-compare)'}
                  stroke="var(--bm-compare)"
                  strokeWidth={isActive ? 2.2 : 1.5}
                  className="pointer-events-none transition-all duration-200"
                />
              )}

              {thirdLabel && p.thirdQps != null && (
                <circle
                  cx={cx}
                  cy={yAt(p.thirdQps)}
                  r={isActive ? 5 : 3.5}
                  fill={isActive ? 'var(--bg)' : 'var(--success)'}
                  stroke="var(--success)"
                  strokeWidth={isActive ? 2.2 : 1.5}
                  className="pointer-events-none transition-all duration-200"
                />
              )}

              {p.primaryQps != null && (
                <>
                  {isActive && !reducedMotion && (
                    <circle
                      cx={cx}
                      cy={yAt(p.primaryQps)}
                      r={6}
                      fill="none"
                      stroke="var(--accent)"
                      strokeWidth={1.5}
                      className="bm-halo pointer-events-none"
                    />
                  )}
                  <circle
                    cx={cx}
                    cy={yAt(p.primaryQps)}
                    r={isActive ? 5.5 : 4}
                    fill={isActive ? 'var(--bg)' : 'var(--accent)'}
                    stroke="var(--accent)"
                    strokeWidth={isActive ? 2.5 : 1.5}
                    className="pointer-events-none transition-all duration-200"
                  />
                </>
              )}

              {/* X-axis concurrency labels */}
              <text
                x={cx}
                y={H - 12}
                textAnchor="middle"
                className={
                  isActive
                    ? 'fill-[var(--text-title)] font-mono text-[12px] font-medium pointer-events-none transition-colors duration-200'
                    : 'fill-[var(--text-description)] font-mono text-[11px] pointer-events-none transition-colors duration-200'
                }
              >
                c={p.c}
              </text>
            </g>
          )
        })}

        {/* Floating value callout above the active primary dot */}
        {activePoint.primaryQps != null && (
          <text
            key={`${group.id}-${activePoint.c}`}
            x={activeX}
            y={Math.max(14, yAt(activePoint.primaryQps) - 12)}
            textAnchor={safeIdx === 0 ? 'start' : safeIdx === points.length - 1 ? 'end' : 'middle'}
            className="animate-reveal fill-[var(--text-title)] font-mono text-[11px] font-medium pointer-events-none"
          >
            {formatQps(activePoint.primaryQps)} QPS
          </text>
        )}
      </svg>
    </div>
  )
}
