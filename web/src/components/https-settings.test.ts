import { describe, expect, it } from 'vitest'
import { credentialShape, defaultProviderID } from './https-settings'

describe('defaultProviderID', () => {
  it('no candidates: "" (automatic match, which has nothing to match against anyway)', () => {
    expect(defaultProviderID([])).toBe('')
  })
  it('exactly one candidate: it is preselected, never left on automatic match', () => {
    expect(defaultProviderID([{ id: 'dns_1' }])).toBe('dns_1')
  })
  it('more than one candidate: "" (automatic match), never snapped to either', () => {
    expect(defaultProviderID([{ id: 'dns_1' }, { id: 'dns_2' }])).toBe('')
  })
})

describe('credentialShape', () => {
  it('token kinds take one token, the rest a key pair', () => {
    for (const k of ['cloudflare', 'digitalocean', 'hetzner'] as const) expect(credentialShape(k)).toBe('token')
    for (const k of ['route53', 'alidns', 'tencentcloud', 'baiducloud'] as const) expect(credentialShape(k)).toBe('pair')
  })
})
