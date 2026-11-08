import { describe, expect, it } from 'vitest'
import type { RegistryCredential } from '@/lib/types'
import { templateImageRegistry, templateRegistryChoices } from './template-registry'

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
  ])('matches %s to %s', (image, expected) => {
    expect(templateImageRegistry(image!)).toBe(expected)
  })
})

describe('template credential choices', () => {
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
