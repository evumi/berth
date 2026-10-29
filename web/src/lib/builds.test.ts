import { describe, expect, it } from 'vitest'
import { deploymentRequest } from './builds'
import { isTerminal, type Deployment, type Environment, type Service } from './types'

const dep = { environment_id: 'env', commit_sha: 'a'.repeat(40) } as Deployment
const git = { source: { type: 'git' } } as Service
const production = { kind: 'production' } as Environment

describe('deployment requests', () => {
  it('pins the selected production commit on rebuild', () => {
    expect(deploymentRequest(dep, git, production, 'rebuild')).toEqual({ environment_id: 'env', mode: 'rebuild', ref: dep.commit_sha })
  })
  it('never sends a historical ref on redeploy of the current live image', () => {
    expect(deploymentRequest(dep, git, production, 'redeploy')).toEqual({ environment_id: 'env', mode: 'redeploy' })
  })
  it('lets the server resolve a preview head rather than overriding it', () => {
    expect(deploymentRequest(dep, git, { kind: 'preview' } as Environment, 'rebuild')).not.toHaveProperty('ref')
  })
  it('does not send refs for image services or invalid commit IDs', () => {
    expect(deploymentRequest(dep, { source: { type: 'image' } } as Service, production, 'rebuild')).not.toHaveProperty('ref')
    expect(deploymentRequest({ ...dep, commit_sha: 'main' }, git, production, 'rebuild')).not.toHaveProperty('ref')
  })
  it.each(['dispatching', 'waiting_runner', 'artifact_ready'] as const)('keeps %s active for deployment streaming', status => {
    expect(isTerminal(status)).toBe(false)
  })
})
