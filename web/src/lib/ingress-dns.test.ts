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
