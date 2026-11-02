import { expect, it } from 'vitest'
import type { ChartPoint } from '@tanstack/charts'
import { timeTooltip } from './chart-tooltip'

const point = (datum: { t: number; series: string; v: number }, yValue = datum.v) =>
  ({ datum, yValue, xValue: datum.t, color: '#06c' }) as unknown as ChartPoint

it('titles the tooltip with the time and formats each series value', () => {
  const t = new Date(2026, 9, 29, 20, 16).getTime()
  const c = timeTooltip('en', (v) => `${v} MB`).content([
    point({ t, series: '5qroi46t', v: 205 }),
    point({ t, series: 'other', v: 10 }, 215), // stacked: yValue is the running total
  ])
  expect(c.title).toBe('29/10, 20:16')
  expect(c.rows).toEqual([
    { label: '5qroi46t', value: '205 MB', color: '#06c' },
    { label: 'other', value: '10 MB', color: '#06c' },
  ])
})

it('uses the public label for disconnected QPS segments', () => {
  for (const series of ['qps-0', 'qps-1']) {
    const c = timeTooltip('en', (v) => `${v}/s`, 'QPS').content([
      point({ t: Date.now(), series, v: 0 }),
    ])
    expect(c.rows).toEqual([{ label: 'QPS', value: '0/s', color: '#06c' }])
  }
})
