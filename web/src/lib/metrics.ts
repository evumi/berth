import type { HTTPMetricPoint } from './types'
import type { TimeRow } from './chart-tooltip'

// A new time window may reuse the previous chart, but never another tenant or environment.
export function metricPlaceholder<T>(scope: readonly unknown[]) {
  return (data: T | undefined, previous: { queryKey: readonly unknown[] } | undefined) =>
    previous?.queryKey.length === scope.length + 1 &&
    scope.every((value, index) => previous.queryKey[index] === value)
      ? data
      : undefined
}

export function httpMetricSeries(points: HTTPMetricPoint[], resolutionSeconds: number) {
  const rows: TimeRow[] = []
  const gaps: { from: number; to: number }[] = []
  const step = resolutionSeconds * 1000
  let segment = 0
  points.forEach((point, index) => {
    const at = Date.parse(point.at)
    const previous = points[index - 1]
    if (previous && at - Date.parse(previous.at) > step * 1.5) {
      gaps.push({ from: Date.parse(previous.at) + step, to: at - step })
      segment++
    }
    rows.push({ t: at, v: point.qps, series: `qps-${segment}` })
  })
  return { rows, gaps }
}
