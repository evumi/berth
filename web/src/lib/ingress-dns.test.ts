import { expect, it } from 'vitest'
import { groupIngressDNS } from './ingress-dns'

const record = (host: string, type = 'A', value = '203.0.113.20') => ({
  host,
  type,
  value,
  state: 'unchecked',
})

it('shows one wildcard suggestion and keeps child checks under it', () => {
  const child = {
    ...record('evumi-production.acme.preview.example.com'),
    state: 'other_target',
  }
  const wildcard = record('*.acme.preview.example.com')
  const records = [
    child,
    wildcard,
    record('panel.example.com'),
    record('code.example.org'),
  ]
  expect(groupIngressDNS(records)).toEqual([
    { record: wildcard, covered: [child] },
    { record: records[2], covered: [] },
    { record: records[3], covered: [] },
  ])
  expect(records).toHaveLength(4)
})

it('keeps apexes, deeper domains, and different address targets separate', () => {
  const records = [
    record('*.example.com'),
    record('example.com'),
    record('app.team.example.com'),
    record('app.example.com', 'AAAA', '2001:db8::1'),
    record('old.example.com', 'A', '203.0.113.10'),
  ]
  expect(groupIngressDNS(records).map((g) => g.record)).toEqual(records)
})

it('groups under the more specific wildcard without hiding wildcard records', () => {
  const records = [
    record('*.example.com'),
    record('*.team.example.com'),
    record('app.team.example.com'),
  ]
  const groups = groupIngressDNS(records)
  expect(groups).toHaveLength(2)
  expect(groups[0]!.covered).toEqual([])
  expect(groups[1]!.covered).toEqual([records[2]])
})

import {
  blockingMembers,
  lastChecked,
  migrationTargets,
  switchable,
  type BackendRecord,
  type IngressInstance,
} from './ingress-dns'

const inst = (over: Partial<IngressInstance> = {}): IngressInstance => ({
  org_id: 'org_harbor',
  service_id: 'svc_api',
  service: 'api',
  environment_id: 'env_prod',
  instance_id: 'ins_1',
  node: 'node_tokyo1',
  node_name: 'tokyo-1',
  addr: '127.0.0.1:32001',
  ok: false,
  reason: 'loopback_on_node',
  migrate: 'rolling',
  ...over,
})

it('offers only served and partial hostnames', () => {
  expect(switchable('served')).toBe(true)
  expect(switchable('partial')).toBe(true)
  expect(switchable('unserved')).toBe(false)
  expect(switchable('unchecked')).toBe(false)
})

it('lists one migration per service, with its mode, skipping instances that need none', () => {
  const records: BackendRecord[] = [
    { host: 'a.example.com', backend: 'unserved', instances: [inst(), inst({ instance_id: 'ins_2' })] },
    { host: 'b.example.com', backend: 'unserved', instances: [inst({ service_id: 'svc_pg', service: 'main-db', migrate: 'restart' })] },
    { host: 'c.example.com', backend: 'partial', instances: [inst({ ok: true, reason: undefined, migrate: '' }), inst({ reason: 'unreachable', migrate: undefined })] },
  ]
  expect(migrationTargets(records)).toEqual([
    { org_id: 'org_harbor', service_id: 'svc_api', service: 'api', environment_id: 'env_prod', mode: 'rolling' },
    { org_id: 'org_harbor', service_id: 'svc_pg', service: 'main-db', environment_id: 'env_prod', mode: 'restart' },
  ])
})

it('names the members that block a wildcard group, from the API and from covered records', () => {
  const wildcard: BackendRecord & { type: string; value: string } = { host: '*.acme.preview.example.com', type: 'A', value: '203.0.113.20', backend: 'unserved', instances: [], blocking: ['web-pr-7.acme.preview.example.com'] }
  const covered = [
    { host: 'web-pr-7.acme.preview.example.com', type: 'A', value: '203.0.113.20', backend: 'unserved' as const, instances: [] },
    { host: 'web-pr-8.acme.preview.example.com', type: 'A', value: '203.0.113.20', backend: 'unchecked' as const, instances: [] },
    { host: 'web-pr-9.acme.preview.example.com', type: 'A', value: '203.0.113.20', backend: 'served' as const, instances: [] },
  ]
  expect(blockingMembers({ record: wildcard, covered })).toEqual([
    'web-pr-7.acme.preview.example.com',
    'web-pr-8.acme.preview.example.com',
  ])
  const served: typeof wildcard = { ...wildcard, backend: 'served', blocking: undefined }
  expect(blockingMembers({ record: served, covered: [covered[2]!] })).toEqual([])
})

it('reports the newest check time', () => {
  expect(lastChecked([])).toBeUndefined()
  expect(
    lastChecked([
      { host: 'a', backend: 'served', instances: [], checked_at: '2026-11-03T10:00:00Z' },
      { host: 'b', backend: 'served', instances: [] },
      { host: 'c', backend: 'served', instances: [], checked_at: '2026-11-03T10:05:00Z' },
    ]),
  ).toBe('2026-11-03T10:05:00Z')
})

import { dnsStateTone, dnsSummaryTone, type IngressDNSSummary } from './ingress-dns'

const dnsSummary = (over: Partial<IngressDNSSummary>): IngressDNSSummary => ({
  state: 'unchecked',
  total: 4,
  points_to_node: 0,
  proxy: 0,
  other_target: 0,
  missing: 0,
  lookup_failed: 0,
  unchecked: 0,
  ...over,
})

it('only a check where every hostname points to the node reads as passing', () => {
  expect(dnsSummaryTone(undefined)).toBeUndefined()
  expect(dnsSummaryTone(dnsSummary({ unchecked: 4 }))).toBeUndefined()
  expect(dnsSummaryTone(dnsSummary({ state: 'pointing', points_to_node: 4 }))).toBe('ok')
  expect(dnsSummaryTone(dnsSummary({ state: 'proxied', points_to_node: 3, proxy: 1 }))).toBe('warn')
  expect(dnsSummaryTone(dnsSummary({ state: 'mismatch', points_to_node: 3, missing: 1 }))).toBe('warn')
  // failed or unreached lookups: no conclusion, never ok even when the rest point here
  expect(dnsSummaryTone(dnsSummary({ state: 'incomplete', points_to_node: 3, lookup_failed: 1 }))).toBe('danger')
  expect(dnsSummaryTone(dnsSummary({ state: 'incomplete', points_to_node: 3, unchecked: 1 }))).toBe('danger')
})

it('a failed lookup is told apart from a missing record and from an unchecked one', () => {
  expect(dnsStateTone('points_to_node')).toBe('ok')
  expect(dnsStateTone('lookup_failed')).toBe('danger')
  expect(dnsStateTone('missing')).toBe('warn')
  expect(dnsStateTone('other_target')).toBe('warn')
  expect(dnsStateTone('unchecked')).toBe('neutral')
  expect(dnsStateTone('cloudflare_proxy')).toBe('neutral')
})
