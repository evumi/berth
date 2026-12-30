import { describe, expect, it } from 'vitest'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import type { NodeMemory } from '@/lib/types'
import { PartsTable } from './node-memory'

const memory: NodeMemory = {
  at: '2026-01-01T00:00:00Z', detailed: true, total_mb: 4000, used_mb: 1000, workloads_mb: 500, buildkit_mb: 0, ingress_mb: 40,
  proxies_mb: 10, registry_mb: 20, agent_mb: 50, panel_mb: 80, other_mb: 265,
}
const html = (m: Partial<NodeMemory>) => renderToStaticMarkup(createElement(PartsTable, { m: { ...memory, ...m } }))
const rows = (s: string) => s.split('<tr').length - 2 // without the header

describe('PartsTable', () => {
  it('gives Headscale its own row in the platform group', () => {
    const s = html({ headscale_mb: 35 })
    expect(s).toMatch(/Headscale\)?）?<\/span>.*?35 MB/)
    expect(rows(s)).toBe(9)
  })
  it('has no Headscale row when the node does not report it', () => {
    for (const headscale_mb of [null, undefined]) {
      const s = html({ headscale_mb })
      expect(s).not.toContain('Headscale')
      expect(rows(s)).toBe(8)
    }
  })
  it('still lists a part that uses nothing', () => {
    expect(html({}).match(/buildkitd/g)).toHaveLength(1)
  })
})
