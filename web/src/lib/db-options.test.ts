import { describe, expect, it } from 'vitest'
import { catalogVersions, creatableVersions, credentialMatches, imageRegistryHost, singleLabelServer, defaultVersionId, eolState, parseVolumeSize, usagePercent, validCustomImage } from './db-options'
import type { DatabaseCatalog, DatabaseVersion } from './types'

const v = (id: string, extra: Partial<DatabaseVersion> = {}): DatabaseVersion => ({
  id, label: `PostgreSQL ${id}`, engine: 'postgres', image: `postgres:${id}`, mount_path: '/var/lib/postgresql/data', default: false, max_members: 5, license: 'PostgreSQL', ...extra,
})
const catalog: DatabaseCatalog = {
  engines: [{ kind: 'postgres', port: 5432, url_variable: 'POSTGRES_URL', default_version: '17', memory_mb: 512, versions: [v('18'), v('17', { default: true }), v('16')], features: { replication: true, external_tls: true } }],
  storage: { driver: 'local', enforced: false, min_gb: 1, max_gb: 16384, warn_percent: 80 },
}

describe('database options', () => {
  it('lists catalog versions with the default, or the fallback without a catalog', () => {
    const fallback = v('17', { default: true })
    expect(catalogVersions(catalog, 'postgres', fallback).map((x) => x.id)).toEqual(['18', '17', '16'])
    expect(defaultVersionId(catalogVersions(catalog, 'postgres', fallback))).toBe('17')
    expect(catalogVersions(undefined, 'postgres', fallback)).toEqual([fallback])
    expect(catalogVersions(catalog, 'mysql', fallback)).toEqual([fallback])
  })
  it('offers only supported versions for new databases', () => {
    const now = new Date(Date.UTC(2026, 10, 12))
    const list = [v('8.4', { default: true, eol: '2032-04' }), v('8.0', { eol: '2026-04', deprecated: true }), v('5.7', { eol: '2023-10' })]
    expect(creatableVersions(list, now).map((x) => x.id)).toEqual(['8.4'])
    expect(creatableVersions([v('5.7', { eol: '2023-10' })], now).map((x) => x.id)).toEqual(['5.7'])
  })
  it('classifies end of life by month', () => {
    const now = new Date(Date.UTC(2026, 10, 12))
    expect(eolState('2026-04', now)).toBe('ended')
    expect(eolState('2026-11', now)).toBe('supported')
    expect(eolState(undefined, now)).toBe('none')
    expect(eolState('soon', now)).toBe('none')
  })
  it.each([
    ['', 0], ['20', 20], [' 1 ', 1], ['16384', 16384], ['0', null], ['16385', null], ['1.5', null], ['-2', null], ['ten', null],
  ])('size %j → %j', (input, want) => {
    expect(parseVolumeSize(input, 1, 16384)).toBe(want)
  })
  it('validates custom images and their credential host', () => {
    expect(validCustomImage('ghcr.io/acme/postgis:16-3.5')).toBe(true)
    expect(validCustomImage('postgis/postgis@sha256:abc')).toBe(true)
    expect(validCustomImage('-bad')).toBe(false)
    expect(validCustomImage('berth/acme/pg:1')).toBe(false)
    expect(validCustomImage('')).toBe(false)
    expect(validCustomImage('ghcr.io/' + 'a'.repeat(247))).toBe(true)
    expect(validCustomImage('ghcr.io/' + 'a'.repeat(248))).toBe(false) // 256: over the server's 255
    expect(credentialMatches('ghcr.io/acme/pg:1', 'GHCR.io')).toBe(true)
    expect(credentialMatches('registry.example.com/acme/pg:1', 'ghcr.io')).toBe(false)
    expect(credentialMatches('postgres:17', 'docker.io')).toBe(false)
    // Docker reads acme/app as Docker Hub's acme namespace: a legacy "acme" credential never matches.
    expect(credentialMatches('acme/app:1', 'acme')).toBe(false)
    expect(credentialMatches('localhost:5000/app', 'localhost:5000')).toBe(true)
    expect(imageRegistryHost('acme/app')).toBeNull()
    expect(imageRegistryHost('localhost/app')).toBe('localhost')
    expect(singleLabelServer('acme')).toBe(true)
    expect(singleLabelServer('ghcr.io')).toBe(false)
    expect(singleLabelServer('localhost')).toBe(false)
  })
  it('computes usage against the threshold', () => {
    expect(usagePercent(8 * 1024 ** 3, 10)).toBe(80)
    expect(usagePercent(null, 10)).toBeNull()
    expect(usagePercent(5, 0)).toBeNull()
  })
})
