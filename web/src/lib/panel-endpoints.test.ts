import { describe, expect, it } from 'vitest'
import { agentEndpointState, isValidPanelEndpoint, meshControlState, sameEndpoints } from './panel-endpoints'
import type { PanelEndpointNodeStatus } from './types'

describe('isValidPanelEndpoint', () => {
  it.each([
    'panel.example.com:7001',
    '203.0.113.7:7001',
    'localhost:1',
    '[2001:db8::1]:7001',
    'panel:65535',
  ])('accepts %s', (v) => {
    expect(isValidPanelEndpoint(v)).toBe(true)
  })

  it.each(['', 'panel.example.com', 'panel:0', 'panel:65536', 'panel:', ':7001', 'pa nel:7001', 'http://panel:7001', '2001:db8::1:7001', 'panel:70a1'])(
    'rejects %j',
    (v) => {
      expect(isValidPanelEndpoint(v)).toBe(false)
    },
  )
})

describe('agentEndpointState', () => {
  const node = (over: Partial<PanelEndpointNodeStatus>): PanelEndpointNodeStatus => ({ node_id: 'node_a', supported: true, endpoints: [], ...over })

  it('is current when the agent holds the same list in the same order', () => {
    expect(agentEndpointState(['a:1', 'b:2'], node({ endpoints: ['a:1', 'b:2'] }))).toBe('current')
  })

  it('is outdated when the list differs in content, order or length', () => {
    expect(agentEndpointState(['a:1', 'b:2'], node({ endpoints: ['b:2', 'a:1'] }))).toBe('outdated')
    expect(agentEndpointState(['a:1'], node({ endpoints: ['a:1', 'b:2'] }))).toBe('outdated')
    expect(agentEndpointState([], node({ endpoints: ['old:7001'] }))).toBe('outdated')
  })

  it('is unsupported for an older agent, whatever list it reports', () => {
    expect(agentEndpointState(['a:1'], node({ supported: false, endpoints: ['a:1'] }))).toBe('unsupported')
  })
})

describe('sameEndpoints', () => {
  it('treats legacy null or missing endpoint lists as empty', () => {
    expect(sameEndpoints([], null)).toBe(true)
    expect(sameEndpoints(undefined, [])).toBe(true)
    expect(sameEndpoints(null, null)).toBe(true)
    expect(sameEndpoints(['panel:7001'], null)).toBe(false)
    expect(sameEndpoints(null, ['panel:7001'])).toBe(false)
  })
  it('compares arrays element by element', () => {
    expect(sameEndpoints([], [])).toBe(true)
    expect(sameEndpoints(['a:1'], ['a:1'])).toBe(true)
    expect(sameEndpoints(['a:1'], ['a:2'])).toBe(false)
  })
})

describe('meshControlState', () => {
  it('tells no mesh, a panel host outside the mesh and a known address apart', () => {
    expect(meshControlState(undefined)).toBe('none')
    expect(meshControlState({ configured: false, address: '' })).toBe('none')
    expect(meshControlState({ configured: true, address: '' })).toBe('unknown')
    expect(meshControlState({ configured: true, address: '100.64.0.1:7001' })).toBe('known')
  })
})
