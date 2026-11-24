import { describe, expect, it } from 'vitest'
import { primaryOutsidePreferred } from './database-cluster'

const plan = (...regions: (string | [string, string])[]) => ({
  instances: regions.map((r, i) => (typeof r === 'string' ? { role: i === 0 ? 'primary' : 'replica', region: r } : { role: r[0], region: r[1] })),
})

describe('primaryOutsidePreferred', () => {
  it('names both regions when the primary is not in the first deployment region', () => {
    expect(primaryOutsidePreferred(plan('hk', 'us-west'), ['us-west', 'hk'])).toEqual({ primary: 'hk', preferred: 'us-west' })
  })
  it('is quiet when the primary is in the preferred region, whatever the replicas do', () => {
    expect(primaryOutsidePreferred(plan('us-west', 'hk'), ['us-west', 'hk'])).toBeNull()
    expect(primaryOutsidePreferred(plan(['replica', 'hk'], ['primary', 'us-west']), ['us-west'])).toBeNull()
  })
  it('is quiet in Auto, before the plan loads, and without a primary', () => {
    expect(primaryOutsidePreferred(plan('hk'), [])).toBeNull()
    expect(primaryOutsidePreferred(plan('hk'), undefined)).toBeNull()
    expect(primaryOutsidePreferred(undefined, ['us-west'])).toBeNull()
    expect(primaryOutsidePreferred({ instances: [{ role: 'proxy', region: 'hk' }] }, ['us-west'])).toBeNull()
  })
  it('reports a primary on a node without a region as an empty region', () => {
    expect(primaryOutsidePreferred(plan(''), ['hk'])).toEqual({ primary: '', preferred: 'hk' })
  })
})
