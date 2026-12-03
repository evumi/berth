export type CeilingCategory = 'all' | 'edge' | 'data' | 'security'

export interface CeilingItem {
  id: string
  category: Exclude<CeilingCategory, 'all'>
  peakQps: number
  secondaryQps?: number
  p50Ms: number
  p50Context: string
  maxConcurrency: number
  errorRate: string
  tone: 'primary' | 'accent' | 'success'
  noteKey:
    | 'cacheDual'
    | 'cacheSingle'
    | 'directPing'
    | 'edgePing'
    | 'wafCustom'
    | 'kvRead'
    | 'redisRw'
    | 'pgRw'
    | 'mixEdge'
    | 'fullStack'
}

export const BENCH_META = {
  versionMeasured: 'v0.3.1',
  versionFixed: 'v0.3.2',
  date: '2026-12-03',
  runs: 167,
  totalRequests: 1_692_629,
  unexpectedErrorRate: '0.00%',
  nodesCount: 5,
  nodeSpec: '2 vCPU / 4 GB',
  nodeSku: 'vc2-2c-4gb',
  hourlyCost: '$0.027/h',
  region: 'Tokyo (nrt)',
} as const

export const CEILING_ITEMS: readonly CeilingItem[] = [
  {
    id: 'cache-dual',
    category: 'edge',
    peakQps: 6484,
    p50Ms: 8.53,
    p50Context: 'c=64',
    maxConcurrency: 256,
    errorRate: '0.00%',
    tone: 'accent',
    noteKey: 'cacheDual',
  },
  {
    id: 'cache-single',
    category: 'edge',
    peakQps: 4467,
    p50Ms: 6.08,
    p50Context: 'c=32',
    maxConcurrency: 256,
    errorRate: '0.00%',
    tone: 'accent',
    noteKey: 'cacheSingle',
  },
  {
    id: 'direct-ping',
    category: 'edge',
    peakQps: 4013,
    p50Ms: 28.9,
    p50Context: 'c=128',
    maxConcurrency: 256,
    errorRate: '0.00%',
    tone: 'primary',
    noteKey: 'directPing',
  },
  {
    id: 'edge-ping',
    category: 'edge',
    peakQps: 2862,
    p50Ms: 10.0,
    p50Context: 'c=32 · c=1 2.08ms',
    maxConcurrency: 512,
    errorRate: '0.00%',
    tone: 'primary',
    noteKey: 'edgePing',
  },
  {
    id: 'waf-custom',
    category: 'security',
    peakQps: 2334,
    p50Ms: 1.46,
    p50Context: 'c=1',
    maxConcurrency: 64,
    errorRate: '0.00%',
    tone: 'success',
    noteKey: 'wafCustom',
  },
  {
    id: 'kv-read',
    category: 'data',
    peakQps: 1544,
    p50Ms: 18.9,
    p50Context: 'c=32 · c=1 2.96ms',
    maxConcurrency: 256,
    errorRate: '0.00%',
    tone: 'success',
    noteKey: 'kvRead',
  },
  {
    id: 'redis-rw',
    category: 'data',
    peakQps: 1539,
    secondaryQps: 1436,
    p50Ms: 20.1,
    p50Context: 'c=32 · c=1 3.84ms',
    maxConcurrency: 256,
    errorRate: '0.00%',
    tone: 'success',
    noteKey: 'redisRw',
  },
  {
    id: 'pg-rw',
    category: 'data',
    peakQps: 919,
    secondaryQps: 798,
    p50Ms: 36.8,
    p50Context: 'c=32 · c=1 5.82ms',
    maxConcurrency: 256,
    errorRate: '0.00%',
    tone: 'primary',
    noteKey: 'pgRw',
  },
  {
    id: 'mix-edge',
    category: 'data',
    peakQps: 701,
    secondaryQps: 648,
    p50Ms: 46.2,
    p50Context: 'c=32 · c=1 7.83ms',
    maxConcurrency: 256,
    errorRate: '0.00%',
    tone: 'primary',
    noteKey: 'mixEdge',
  },
  {
    id: 'full-stack',
    category: 'security',
    peakQps: 563,
    secondaryQps: 3358,
    p50Ms: 11.2,
    p50Context: 'c=1 (+3.3ms)',
    maxConcurrency: 128,
    errorRate: '0.00%',
    tone: 'accent',
    noteKey: 'fullStack',
  },
] as const

export type TopologyNodeId = 'dock2' | 'pod' | 'dock' | 'pod2' | 'ctl'

export interface TopologyNode {
  id: TopologyNodeId
  hostname: string
  vpcIp: string
  engine: string
  sandbox: string
  quota: string
  step: string
}

export const TOPOLOGY_NODES: readonly TopologyNode[] = [
  {
    id: 'dock2',
    hostname: 'dock2',
    vpcIp: '10.77.0.5',
    engine: 'Docker 29',
    sandbox: 'gVisor runsc',
    quota: '1.5 vCPU · Go stdlib',
    step: '01',
  },
  {
    id: 'pod',
    hostname: 'pod',
    vpcIp: '10.77.0.4',
    engine: 'Podman 6.2',
    sandbox: 'gVisor runsc',
    quota: '2 vCPU · Ingress',
    step: '02',
  },
  {
    id: 'dock',
    hostname: 'dock',
    vpcIp: '10.77.0.6',
    engine: 'Docker 29',
    sandbox: 'gVisor runsc',
    quota: '1.5 vCPU · Bun 1.4.3',
    step: '03',
  },
  {
    id: 'pod2',
    hostname: 'pod2',
    vpcIp: '10.77.0.7',
    engine: 'Podman 6.2',
    sandbox: 'gVisor runsc',
    quota: 'PG 1.0 + Redis 0.5 vCPU',
    step: '04',
  },
  {
    id: 'ctl',
    hostname: 'ctl',
    vpcIp: '10.77.0.3',
    engine: 'Docker 29',
    sandbox: 'Control plane',
    quota: '2 vCPU · Panel + SQLite',
    step: '05',
  },
] as const

export type SweepGroupId = 'http' | 'cache' | 'postgres' | 'kv' | 'mix'

export interface SweepPoint {
  c: number
  primaryQps: number | null
  primaryP50: number | null
  compareQps: number | null
  compareP50: number | null
  thirdQps?: number | null
  thirdP50?: number | null
}

export interface SweepGroup {
  id: SweepGroupId
  points: readonly SweepPoint[]
}

export const SWEEP_GROUPS: Record<SweepGroupId, SweepGroup> = {
  http: {
    id: 'http',
    points: [
      { c: 1, primaryQps: 446, primaryP50: 2.08, compareQps: 960, compareP50: 0.94 },
      { c: 8, primaryQps: 2120, primaryP50: 3.32, compareQps: 3546, compareP50: 1.96 },
      { c: 32, primaryQps: 2862, primaryP50: 10.0, compareQps: 3392, compareP50: 8.23 },
      { c: 64, primaryQps: 2264, primaryP50: 24.2, compareQps: 3430, compareP50: 16.8 },
      { c: 128, primaryQps: 1617, primaryP50: 64.1, compareQps: 4013, compareP50: 28.9 },
      { c: 256, primaryQps: 1215, primaryP50: 148, compareQps: 3118, compareP50: 73.9 },
      { c: 512, primaryQps: 406, primaryP50: 1031, compareQps: null, compareP50: null },
    ],
  },
  cache: {
    id: 'cache',
    points: [
      { c: 1, primaryQps: 917, primaryP50: 1.0, compareQps: 410, compareP50: 2.26, thirdQps: null, thirdP50: null },
      { c: 8, primaryQps: 3725, primaryP50: 1.84, compareQps: 1693, compareP50: 4.14, thirdQps: null, thirdP50: null },
      { c: 32, primaryQps: 4467, primaryP50: 6.08, compareQps: 2171, compareP50: 12.6, thirdQps: null, thirdP50: null },
      { c: 64, primaryQps: 4114, primaryP50: 12.4, compareQps: 2056, compareP50: 26.6, thirdQps: 6484, thirdP50: 8.53 },
      { c: 128, primaryQps: 3993, primaryP50: 25.2, compareQps: 1682, compareP50: 60.1, thirdQps: 5158, thirdP50: 18.4 },
      { c: 256, primaryQps: 3100, primaryP50: 62.2, compareQps: null, compareP50: null, thirdQps: 3420, thirdP50: 40.8 },
    ],
  },
  postgres: {
    id: 'postgres',
    points: [
      { c: 1, primaryQps: 161, primaryP50: 5.82, compareQps: null, compareP50: null, thirdQps: null, thirdP50: null },
      { c: 8, primaryQps: 588, primaryP50: 12.3, compareQps: 530, compareP50: 14.2, thirdQps: 406, thirdP50: 16.6 },
      { c: 32, primaryQps: 798, primaryP50: 36.8, compareQps: 791, compareP50: 38.9, thirdQps: 215, thirdP50: 103 },
      { c: 64, primaryQps: 770, primaryP50: 77.1, compareQps: 764, compareP50: 75.2, thirdQps: 226, thirdP50: 250 },
      { c: 128, primaryQps: 764, primaryP50: 142, compareQps: 919, compareP50: 123, thirdQps: 224, thirdP50: 509 },
      { c: 256, primaryQps: 707, primaryP50: 286, compareQps: null, compareP50: null, thirdQps: null, thirdP50: null },
    ],
  },
  kv: {
    id: 'kv',
    points: [
      { c: 1, primaryQps: 311, primaryP50: 2.96, compareQps: 238, compareP50: 3.84, thirdQps: null, thirdP50: null },
      { c: 8, primaryQps: 1080, primaryP50: 6.8, compareQps: 1058, compareP50: 6.9, thirdQps: null, thirdP50: null },
      { c: 32, primaryQps: 1544, primaryP50: 18.9, compareQps: 1436, compareP50: 20.1, thirdQps: 1434, thirdP50: 21.0 },
      { c: 64, primaryQps: 1312, primaryP50: 46.9, compareQps: 1189, compareP50: 47.4, thirdQps: 1539, thirdP50: 39.9 },
      { c: 128, primaryQps: 1027, primaryP50: 108, compareQps: 954, compareP50: 114, thirdQps: 1252, thirdP50: 85.4 },
      { c: 256, primaryQps: 995, primaryP50: 226, compareQps: 831, compareP50: 242, thirdQps: null, thirdP50: null },
    ],
  },
  mix: {
    id: 'mix',
    points: [
      { c: 1, primaryQps: 124, primaryP50: 7.83, compareQps: null, compareP50: null, thirdQps: null, thirdP50: null },
      { c: 8, primaryQps: 472, primaryP50: 15.8, compareQps: null, compareP50: null, thirdQps: null, thirdP50: null },
      { c: 32, primaryQps: 648, primaryP50: 46.2, compareQps: 774, compareP50: 40.1, thirdQps: 679, thirdP50: 44.8 },
      { c: 64, primaryQps: 627, primaryP50: 101, compareQps: 931, compareP50: 64.7, thirdQps: 595, thirdP50: 105 },
      { c: 128, primaryQps: 642, primaryP50: 191, compareQps: 1057, compareP50: 113, thirdQps: 514, thirdP50: 241 },
      { c: 256, primaryQps: 634, primaryP50: 344, compareQps: null, compareP50: null, thirdQps: 701, thirdP50: 321 },
    ],
  },
}

export type LayerTabId = 'cache' | 'waf' | 'otel'

export const WAF_LATENCY_ROWS = [
  { id: 'get', workload: 'GET /ping (c=1)', baselineMs: 2.08, wafMs: 4.77, deltaMs: '+2.4 ms', note: 'p1' },
  { id: 'p2', workload: 'GET /ping · PL2 + Phase 3', baselineMs: 2.08, wafMs: 6.33, deltaMs: '+3.9 ms', note: 'p2' },
  { id: 'post64', workload: 'POST 64B JSON /mix (c=1)', baselineMs: 7.83, wafMs: 13.4, deltaMs: '+5.5 ms', note: 'post64' },
  { id: 'post36', workload: 'POST 3.6KB JSON /mix (c=1)', baselineMs: 7.83, wafMs: 69.2, deltaMs: '+60 ms', note: 'post36' },
] as const

export const OTEL_COMPARISON_ROWS = [
  { id: 'ping1', label: 'GET /ping · c=1', offQps: 446, offP50: 2.08, p100Qps: 344, p100P50: 2.53, p10Qps: 441, p10P50: 2.09 },
  { id: 'ping32', label: 'GET /ping · c=32', offQps: 2862, offP50: 10.0, p100Qps: 1681, p100P50: 15.6, p10Qps: 2363, p10P50: 11.8 },
  { id: 'mix8', label: 'GET /mix · c=8', offQps: 472, offP50: 15.8, p100Qps: 373, p100P50: 19.3, p10Qps: 476, p10P50: 15.8 },
  { id: 'mix32', label: 'GET /mix · c=32', offQps: 648, offP50: 46.2, p100Qps: 519, p100P50: 58.3, p10Qps: 579, p10P50: 50.8 },
  { id: 'mix128', label: 'GET /mix · c=128', offQps: 642, offP50: 191, p100Qps: 556, p100P50: 206, p10Qps: 590, p10P50: 197 },
] as const

export const FULLSTACK_ROWS = [
  { id: 'bare', qps: 648, p50Ms: 46.2, deltaPct: '0%', tone: 'primary' as const },
  { id: 'dedicated', qps: 563, p50Ms: 55.4, deltaPct: '-12.3%', tone: 'success' as const },
  { id: 'colocated', qps: 373, p50Ms: 158, deltaPct: '-41.9%', tone: 'danger' as const },
] as const

export function filterCeilings(category: CeilingCategory): readonly CeilingItem[] {
  if (category === 'all') return CEILING_ITEMS
  return CEILING_ITEMS.filter((item) => item.category === category)
}

export function maxCeilingQps(items: readonly CeilingItem[]): number {
  return items.reduce((max, item) => Math.max(max, item.peakQps), 1)
}

export function maxSweepQps(group: SweepGroup): number {
  let max = 1
  for (const p of group.points) {
    if (p.primaryQps != null && p.primaryQps > max) max = p.primaryQps
    if (p.compareQps != null && p.compareQps > max) max = p.compareQps
    if (p.thirdQps != null && p.thirdQps > max) max = p.thirdQps
  }
  return max
}

export function formatQps(n: number): string {
  return n.toLocaleString('en-US')
}

export function pctDelta(value: number, baseline: number): string {
  if (!baseline) return '0%'
  const pct = ((value - baseline) / baseline) * 100
  const rounded = Math.round(pct * 10) / 10
  if (Math.abs(rounded) < 0.2) return '~0%'
  return `${rounded > 0 ? '+' : ''}${rounded.toFixed(1)}%`
}
