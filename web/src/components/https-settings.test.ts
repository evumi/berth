import { describe, expect, it } from 'vitest'
import { defaultProviderID } from './https-settings'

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
