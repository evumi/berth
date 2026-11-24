import { describe, expect, it } from 'vitest'
import { normalizePlatform, type GeoView } from './geo'

const view = (settings: GeoView['settings']): GeoView => ({
  settings,
  state: 'active',
  database_version: 'dbip-country-lite-2026-11',
  nodes: [],
})

describe('normalizePlatform', () => {
  it('shows an auto-picked default node as Automatic', () => {
    const v = normalizePlatform(
      view({ enabled: true, default_node: 'node_control', default_node_auto: true, rules: [], city: false }),
    )
    expect(v.settings.default_node).toBe('')
  })
  it('keeps an explicit default node, the control node included', () => {
    for (const auto of [false, undefined]) {
      const v = normalizePlatform(
        view({ enabled: true, default_node: 'node_control', default_node_auto: auto, rules: [], city: false }),
      )
      expect(v.settings.default_node).toBe('node_control')
    }
  })
  it('fills missing rules', () => {
    const v = normalizePlatform(
      view({ enabled: false, default_node: '', rules: null as unknown as [], city: false }),
    )
    expect(v.settings.rules).toEqual([])
  })
  it('reads city as off when the server predates the field, and keeps it when on', () => {
    const old = { enabled: true, default_node: 'n', rules: [] } as unknown as GeoView['settings']
    expect(normalizePlatform(view(old)).settings.city).toBe(false)
    expect(normalizePlatform(view({ ...old, city: true })).settings.city).toBe(true)
  })
})
