import { describe, expect, it } from 'vitest'
import type { RegistryCredential } from '@/lib/types'
import { canonicalRegistry, templateImageRegistry, templateRegistryChoices } from './template-registry'

const credential = (id: string, server: string): RegistryCredential => ({
  id, server, org_id: 'org', name: id, username: 'owner', password_last4: '1234', created_at: '', updated_at: '',
})
const ghcr = credential('rcr_ghcr', 'ghcr.io')
const docker = credential('rcr_docker', 'docker.io')

describe('template image registry', () => {
  it.each([
    ['ghcr.io/acme/gateway@sha256:abc', 'ghcr.io'],
    ['GHCR.IO/acme/gateway:1', 'ghcr.io'],
    ['MYREGISTRY/app:1', 'myregistry'],
    ['registry.example.com:5000/team/app:1', 'registry.example.com:5000'],
    ['localhost/app:1', 'localhost'],
    ['postgres:17', 'docker.io'],
    ['team/app:1', 'docker.io'],
    ['${REGISTRY}/team/app:1', undefined],
    ['index.docker.io/library/postgres:17', 'docker.io'],
    ['registry-1.docker.io/team/app:1', 'docker.io'],
    ['Registry.Hub.Docker.Com/team/app:1', 'docker.io'],
    ['docker.io/team/app:1', 'docker.io'],
    ['ghcr.io:443/acme/gateway:1', 'ghcr.io'],
    ['docker.io:443/team/app:1', 'docker.io'],
    ['registry.example.com:4430/team/app:1', 'registry.example.com:4430'],
  ])('matches %s to %s', (image, expected) => {
    expect(templateImageRegistry(image!)).toBe(expected)
  })
})

describe('canonical registry host', () => {
  it.each([
    ['docker.io', 'docker.io'],
    ['index.docker.io', 'docker.io'],
    ['registry-1.docker.io', 'docker.io'],
    ['registry.hub.docker.com', 'docker.io'],
    ['INDEX.DOCKER.IO:443', 'docker.io'],
    ['GHCR.io:443', 'ghcr.io'],
    [' ghcr.io ', 'ghcr.io'],
    ['registry.example.com:5000', 'registry.example.com:5000'],
  ])('folds %s to %s', (host, expected) => {
    expect(canonicalRegistry(host!)).toBe(expected)
  })
})

describe('template credential choices', () => {
  it('matches Docker Hub credentials saved under any alias', () => {
    const hub = credential('rcr_hub', 'index.docker.io')
    for (const image of ['postgres:17', 'team/app:1', 'docker.io/team/app:1', 'registry-1.docker.io/team/app:1', 'registry.hub.docker.com/team/app:1']) {
      expect(templateRegistryChoices({ app: image }, [hub, ghcr], {})[0]?.selected, image).toBe(hub.id)
    }
  })
  it('matches a credential saved with an explicit :443 and an image without it, and the reverse', () => {
    expect(templateRegistryChoices({ app: 'ghcr.io/team/app:1' }, [credential('rcr_443', 'GHCR.IO:443')], {})[0]?.selected).toBe('rcr_443')
    expect(templateRegistryChoices({ app: 'ghcr.io:443/team/app:1' }, [ghcr], {})[0]?.selected).toBe(ghcr.id)
  })
  it('treats aliases of one registry as several matches', () => {
    const [row] = templateRegistryChoices({ app: 'team/app:1' }, [docker, credential('rcr_index', 'index.docker.io')], {})
    expect(row?.selected).toBeUndefined()
    expect(row?.matching).toHaveLength(2)
  })
  const images = { sluice: 'ghcr.io/acme/gateway:1' }
  it('automatically selects the single matching credential', () => {
    const [row] = templateRegistryChoices(images, [docker, ghcr], {})
    expect(row?.selected).toBe(ghcr.id)
    expect(row?.matching.map((item) => item.id)).toEqual([ghcr.id])
  })
  it('requires a choice when several credentials match', () => {
    const [row] = templateRegistryChoices(images, [ghcr, credential('another', 'GHCR.IO')], {})
    expect(row?.selected).toBeUndefined()
    expect(row?.dynamic).toBe(false)
  })
  it('uses anonymous pulling when no credential matches', () => {
    expect(templateRegistryChoices(images, [docker], {})[0]?.selected).toBe('')
  })
  it('retains explicit anonymous and credential overrides', () => {
    expect(templateRegistryChoices(images, [ghcr], { sluice: '' })[0]?.selected).toBe('')
    expect(templateRegistryChoices(images, [ghcr, credential('another', 'ghcr.io')], { sluice: 'another' })[0]?.selected).toBe('another')
  })
  it('leaves dynamic images to server matching while allowing an explicit choice', () => {
    const dynamic = { sluice: '${REGISTRY}/acme/gateway:1' }
    const [row] = templateRegistryChoices(dynamic, [docker, ghcr], {})
    expect(row?.selected).toBeUndefined()
    expect(row?.dynamic).toBe(true)
    expect(row?.matching).toHaveLength(2)
    expect(templateRegistryChoices(dynamic, [docker, ghcr], { sluice: ghcr.id })[0]?.selected).toBe(ghcr.id)
  })
})
