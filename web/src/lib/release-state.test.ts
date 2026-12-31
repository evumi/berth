import { describe, expect, it } from 'vitest'
import { isDown, usersUnaffected } from './release-state'
import type { ServiceEnvStatus } from './types'

const env = (x: Partial<ServiceEnvStatus>): ServiceEnvStatus =>
  ({ environment_id: 'env_1', name: 'production', kind: 'production', status: 'failed', live_deployment_id: 'dep_1', instances: 1, ...x }) as ServiceEnvStatus

describe('usersUnaffected', () => {
  it('needs a serving version that every ingress reaches', () => {
    expect(usersUnaffected(env({}), false, false)).toBe(true)
    expect(usersUnaffected(env({}), false, true)).toBe(false)
    expect(usersUnaffected(env({ instances: 0 }), false, false)).toBe(false)
    expect(usersUnaffected(env({ ingress_outages: [{} as never] }), false, false)).toBe(false)
  })
})

describe('isDown', () => {
  it.each([
    ['the old version serves', env({}), false, false, false],
    ['nothing was ever live', env({ live_deployment_id: undefined }), false, false, true],
    ['unhealthy', env({ runtime_status: 'unhealthy' }), false, false, true],
    ['degraded', env({ runtime_status: 'degraded', instances: 0 }), false, false, false],
    ['no instance', env({ instances: 0 }), false, false, true],
    ['asleep', env({ instances: 0 }), false, true, false],
    ['a static site', env({ instances: 0 }), true, false, false],
  ])('%s', (_, e, isStatic, sleeping, want) => {
    expect(isDown(e, isStatic, sleeping)).toBe(want)
  })
})
