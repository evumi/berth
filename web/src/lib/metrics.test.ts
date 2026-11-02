import { expect, it } from 'vitest'
import { QueryClient, QueryObserver } from '@tanstack/react-query'
import { httpMetricSeries, metricPlaceholder } from './metrics'

it('preserves real zeros and identifies missing buckets at each resolution', () => {
  for (const resolution of [60, 300, 900]) {
    const start = Date.UTC(2026, 10, 2, 13)
    const at = (i: number) => start + i * resolution * 1000
    const { rows, gaps } = httpMetricSeries([0, 1, 4, 5].map((i) => ({
      at: new Date(at(i)).toISOString(), qps: i === 1 ? 0 : 2, requests: 0, statuses: {},
    })), resolution)
    expect(rows.map((r) => r.v)).toEqual([2, 0, 2, 2])
    expect(rows[0]!.series).toBe(rows[1]!.series)
    expect(rows[1]!.series).not.toBe(rows[2]!.series)
    expect(gaps).toEqual([{ from: at(2), to: at(3) }])
  }
})

it('keeps charts while changing time ranges but clears them on scope changes', () => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const initial = ['org', 'org-a', 'service', 'svc-a', 'metrics', 'env-a']
  const options = (scope: string[], since: string) => ({
    queryKey: [...scope, since],
    queryFn: () => new Promise<number[]>(() => {}),
    placeholderData: metricPlaceholder<number[]>(scope),
  })
  client.setQueryData([...initial, '1h'], [42])
  const observer = new QueryObserver<number[]>(client, options(initial, '1h'))
  const unsubscribe = observer.subscribe(() => {})
  observer.setOptions(options(initial, '6h'))
  expect(observer.getCurrentResult()).toMatchObject({ data: [42], isPending: false, isPlaceholderData: true })
  for (const index of [1, 3, 5]) {
    observer.setOptions(options(initial, '1h'))
    const other = [...initial]
    other[index] += '-other'
    observer.setOptions(options(other, '6h'))
    expect(observer.getCurrentResult()).toMatchObject({ data: undefined, isPending: true, isPlaceholderData: false })
  }
  unsubscribe()
  client.clear()
})
