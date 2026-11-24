import { describe, expect, it } from 'vitest'
import { checkApplies, GHCR_TOKEN_URL, isGhcr, needsCredential, pullHost, registryPullFailure, worthChecking } from './registry-check'
import type { RegistryCheck } from './types'

const check = (over: Partial<RegistryCheck> = {}): RegistryCheck => ({ host: 'ghcr.io', public: false, has_credential: false, ...over })

describe('registry check helpers', () => {
  it.each([
    ['ghcr.io/acme/app:1', 'ghcr.io'],
    ['registry.example.com:5000/a/b', 'registry.example.com:5000'],
    ['acme/app:1', 'docker.io'],
    ['nginx:1.27', 'docker.io'],
    ['localhost/a', 'localhost'],
  ])('pulls %s from %s', (image, host) => expect(pullHost(image)).toBe(host))

  it('asks only about names with a namespace or host', () => {
    expect(worthChecking('ghcr.io/acme/app:1')).toBe(true)
    expect(worthChecking('acme/app')).toBe(true)
    expect(worthChecking('nginx:1.27')).toBe(false) // Docker Hub official images are public
    expect(worthChecking('')).toBe(false)
    expect(worthChecking('ghcr.io/')).toBe(false)
    expect(worthChecking('ghcr.io/acme/app:')).toBe(false)
    expect(worthChecking('not a ref/x')).toBe(false)
  })

  it('warns for a private image with no credential for its registry', () => {
    expect(needsCredential(check(), 'ghcr.io/acme/app:1')).toBe(true)
    expect(needsCredential(check({ has_credential: true }), 'ghcr.io/acme/app:1')).toBe(false)
    expect(needsCredential(check({ public: true }), 'ghcr.io/acme/app:1')).toBe(false)
    expect(needsCredential(check({ public: 'unknown', reason: 'timeout' }), 'ghcr.io/acme/app:1')).toBe(false)
    expect(needsCredential(undefined, 'ghcr.io/acme/app:1')).toBe(false)
  })

  it('ignores an answer for another registry while the person keeps typing', () => {
    // The kept-previous answer is for ghcr.io; the field now names another host or is not checkable.
    expect(checkApplies(check(), 'registry.example.com/acme/app')).toBe(false)
    expect(needsCredential(check(), 'registry.example.com/acme/app')).toBe(false)
    expect(needsCredential(check(), 'nginx')).toBe(false)
    expect(needsCredential(check({ host: 'docker.io' }), 'acme/app')).toBe(true)
  })

  it('knows ghcr.io and its token page', () => {
    expect(isGhcr(' GHCR.io ')).toBe(true)
    expect(isGhcr('ghcr.io:443')).toBe(false)
    expect(GHCR_TOKEN_URL).toContain('scopes=read:packages')
  })

  it('reads the registry out of a deployment error', () => {
    const refused = 'Could not pull ghcr.io/a/b:1 on node n1: the registry ghcr.io refused access, and no registry credential was used for ghcr.io. ghcr.io needs a classic personal access token'
    expect(registryPullFailure(refused)).toEqual({ host: 'ghcr.io', kind: 'refused' })
    expect(registryPullFailure('could not pull x on node n: the registry registry.example.com:5000 did not find the image, and no registry credential was used')).toEqual({ host: 'registry.example.com:5000', kind: 'not_found' })
    expect(registryPullFailure('Could not pull ghcr.io/a/b:1 on node n1: dial tcp: no such host')).toBeNull()
    expect(registryPullFailure('container exited with code 1')).toBeNull()
    expect(registryPullFailure(undefined)).toBeNull()
  })
})
