import { describe, expect, it } from 'vitest'
import type { StorageArchive, StorageCluster, StorageClusterMember, StorageTransfer } from './storage'
import {
  amplification, archiveCanDelete, archiveCanRollback, archiveLeft, archiveUnsettled, boundApps, canFormCluster, canMigrate, clampReplicas, clusterBusy, clusterTone, clusterUnsettled, defaultReplicas, formBody, memberTone, regionSpread,
  fmtPct, gatewayState, hostHitPct, memberUsage, MIGRATION_STAGES, nextWizardStep, prevWizardStep, projectNameMatches, replaceTargets, replicaOptions, selectionIssue, stageState, storagePollMs, toggleNode, transferCounts, transferRatio, validMemberCount, wizardCanContinue,
} from './storage-cluster'

const member = (id: string, patch: Partial<StorageClusterMember> = {}): StorageClusterMember => ({ service_id: `svc_${id}`, node_id: id, status: 'ready', ...patch })
const cluster = (patch: Partial<StorageCluster> = {}): StorageCluster => ({
  state: 'ready', replicas: 3, allow_stretch: false, voters: 3, live: 3, quorum: 2, members: [member('a'), member('b'), member('c')], ...patch,
})
const nodes = [
  { id: 'a', name: 'a', region: 'hk' }, { id: 'b', name: 'b', region: 'hk' }, { id: 'c', name: 'c', region: 'sg' },
  { id: 'd', name: 'd', region: '' }, { id: 'e', name: 'e' },
]

describe('node selection', () => {
  it('forms with 3 or 5 members only', () => {
    expect([0, 1, 2, 3, 4, 5, 6].filter(validMemberCount)).toEqual([3, 5])
    expect([0, 1, 2, 3, 4, 5].map(selectionIssue)).toEqual(['few', 'few', 'few', null, 'four', null])
  })
  it('toggles nodes and stops at five', () => {
    expect(toggleNode(['a'], 'b')).toEqual(['a', 'b'])
    expect(toggleNode(['a', 'b'], 'a')).toEqual(['b'])
    const five = ['a', 'b', 'c', 'd', 'e']
    expect(toggleNode(five, 'f')).toEqual(five)
    expect(toggleNode(five, 'f')).not.toBe(five)
    expect(toggleNode(five, 'e')).toEqual(['a', 'b', 'c', 'd'])
  })
})

describe('copies', () => {
  it('runs from 2 up to the number of members', () => {
    expect(replicaOptions(3)).toEqual([2, 3])
    expect(replicaOptions(5)).toEqual([2, 3, 4, 5])
    expect(replicaOptions(0)).toEqual([2])
  })
  it('defaults to min(members, 3)', () => {
    expect([3, 4, 5].map(defaultReplicas)).toEqual([3, 3, 3])
    expect(defaultReplicas(2)).toBe(2)
  })
  it('keeps a valid choice and falls back when the members shrink', () => {
    expect(clampReplicas(5, 5)).toBe(5)
    expect(clampReplicas(5, 3)).toBe(3)
    expect(clampReplicas(1, 3)).toBe(3)
  })
})

describe('regions', () => {
  it('tells one region from several', () => {
    expect(regionSpread(nodes, ['a', 'b'])).toBe('single')
    expect(regionSpread(nodes, ['a', 'c'])).toBe('multi')
    // An unlabeled node is a region of its own.
    expect(regionSpread(nodes, ['a', 'd'])).toBe('multi')
    expect(regionSpread(nodes, ['d'])).toBe('single')
  })
  it('cannot tell when the panel reports no regions', () => {
    expect(regionSpread(nodes, ['a', 'e'])).toBe('unknown')
    expect(regionSpread(nodes, ['e'])).toBe('unknown')
    expect(regionSpread(nodes, ['a', 'c', 'e'])).toBe('multi')
  })
  it('sends allow_stretch only when the nodes call for it', () => {
    expect(formBody(nodes, ['a', 'b', 'c'], 3, true)).toEqual({ nodes: ['a', 'b', 'c'], replicas: 3, allow_stretch: true })
    expect(formBody(nodes, ['a', 'b', 'c'], 3, false)).toEqual({ nodes: ['a', 'b', 'c'], replicas: 3 })
    // A stale switch from an earlier pick does not leak into a single-region cluster.
    expect(formBody([{ id: 'a', name: 'a', region: 'hk' }, { id: 'b', name: 'b', region: 'hk' }, { id: 'c', name: 'c', region: 'hk' }], ['a', 'b', 'c'], 3, true)).toEqual({ nodes: ['a', 'b', 'c'], replicas: 3 })
    expect(formBody(nodes, ['a', 'b', 'c', 'd', 'e'], 9, false).replicas).toBe(3)
  })
})

describe('state', () => {
  it('maps every state and status to a tone', () => {
    expect(clusterTone).toEqual({ forming: 'progress', ready: 'ok', degraded: 'warn', no_quorum: 'danger' })
    expect(memberTone.ready).toBe('ok')
    expect(memberTone.failed).toBe('danger')
    expect(memberTone.offline).toBe('warn')
    expect(['provisioning', 'joining', 'leaving'].map((s) => memberTone[s as keyof typeof memberTone])).toEqual(['progress', 'progress', 'progress'])
  })
  it('is busy while an operation or a repair scan runs', () => {
    expect(clusterBusy(cluster())).toBe(false)
    expect(clusterBusy(cluster({ operation: { kind: 'repair', step: 'repairing', started_at: '2026-01-01T00:00:00Z' } }))).toBe(true)
    expect(clusterBusy(cluster({ repair: { scanned: 1, repaired: 0, undecidable: 0, unrecoverable: 0, bytes_copied: 0, running: true } }))).toBe(true)
    expect(clusterBusy(cluster({ repair: { scanned: 1, repaired: 0, undecidable: 0, unrecoverable: 0, bytes_copied: 0, running: false } }))).toBe(false)
  })
})

describe('polling', () => {
  it('polls quickly until the cluster has settled', () => {
    expect(storagePollMs(undefined)).toBe(15_000)
    expect(storagePollMs({ status: 'ready' })).toBe(15_000)
    expect(storagePollMs({ status: 'provisioning' })).toBe(2_000)
    expect(storagePollMs({ status: 'ready', cluster: cluster() })).toBe(15_000)
    for (const state of ['forming', 'degraded', 'no_quorum'] as const) expect(storagePollMs({ status: 'ready', cluster: cluster({ state }) })).toBe(3_000)
    expect(storagePollMs({ status: 'ready', cluster: cluster({ operation: { kind: 'form', step: 'starting', started_at: '2026-01-01T00:00:00Z' } }) })).toBe(3_000)
    expect(clusterUnsettled(undefined)).toBe(false)
  })
})

describe('replace targets', () => {
  it('offers online workers that carry no other member', () => {
    const c = cluster()
    const pool = [{ id: 'a', name: 'a' }, { id: 'b', name: 'b' }, { id: 'x', name: 'x' }, { id: 'y', name: 'y' }]
    expect(replaceTargets(c, pool, c.members[1]!).map((n) => n.id)).toEqual(['x', 'y'])
  })
})

describe('forming', () => {
  it('only without storage: single-node storage is not converted', () => {
    expect(canFormCluster({ enabled: false })).toBe(true)
    expect(canFormCluster({ enabled: true, service_id: 'svc' })).toBe(false)
    expect(canFormCluster({ enabled: false, service_id: 'svc' })).toBe(false)
    expect(canFormCluster({ enabled: true, cluster: cluster() })).toBe(false)
  })
})

const transfer = (patch: Partial<StorageTransfer> = {}): StorageTransfer => ({
  step: 'copying', pass: 1, objects_copied: 0, bytes_copied: 0, pass_objects_copied: 0, pass_bytes_copied: 0, objects_scanned: 0, bytes_scanned: 0,
  last_pass_objects: 0, last_pass_bytes: 0, apps: 2, failed: false, started_at: '2026-11-24T12:00:00Z', ...patch,
})
const archive = (patch: Partial<StorageArchive> = {}): StorageArchive => ({
  kind: 'single', status: 'ready', since: '2026-11-24T12:00:00Z', expires_at: '2026-12-01T12:00:00Z', nodes: ['tokyo-1'], members: 0, standbys: 0, ...patch,
})
const single = { enabled: true, status: 'ready' as const, service_id: 'svc', ownership: 'managed' as const }

describe('who can migrate', () => {
  it('offers it for running Berth-managed single-node storage only', () => {
    expect(canMigrate({ ...single })).toBe(true)
    for (const patch of [
      { enabled: false }, { status: 'provisioning' as const }, { status: 'failed' as const }, { service_id: '' }, { ownership: 'attached' as const },
      { owner_service_id: 'svc_app' }, { cluster: cluster() }, { archive: archive() },
    ]) expect(canMigrate({ ...single, ...patch })).toBe(false)
  })
  it('does not offer a new cluster where storage exists', () => {
    expect(canFormCluster({ enabled: true, service_id: 'svc', cluster: undefined })).toBe(false)
  })
})

describe('the wizard', () => {
  it('walks nodes, copies, confirm and stops at the ends', () => {
    expect(nextWizardStep('nodes')).toBe('copies')
    expect(nextWizardStep('copies')).toBe('confirm')
    expect(nextWizardStep('confirm')).toBe('confirm')
    expect(prevWizardStep('confirm')).toBe('copies')
    expect(prevWizardStep('nodes')).toBe('nodes')
  })
  it('needs 3 or 5 nodes to leave the first step and an acknowledgement to start', () => {
    expect([0, 2, 3, 4, 5].map((n) => wizardCanContinue('nodes', n, false))).toEqual([false, false, true, false, true])
    expect(wizardCanContinue('copies', 3, false)).toBe(true)
    expect(wizardCanContinue('confirm', 3, false)).toBe(false)
    expect(wizardCanContinue('confirm', 3, true)).toBe(true)
    expect(wizardCanContinue('confirm', 4, true)).toBe(false)
  })
  it('names the apps that restart once each, however many bindings they have', () => {
    expect(boundApps({ bindings: [] })).toBe(0)
    expect(boundApps({ bindings: [{ service_id: 'a' }, { service_id: 'a' }, { service_id: 'b' }] as never })).toBe(2)
  })
})

describe('migration progress', () => {
  it('marks the stages before the current one done', () => {
    expect(MIGRATION_STAGES.map((s) => stageState('diffing', s))).toEqual(['done', 'done', 'current', 'pending'])
    expect(MIGRATION_STAGES.map((s) => stageState('forming', s))).toEqual(['current', 'pending', 'pending', 'pending'])
    expect(MIGRATION_STAGES.map((s) => stageState('final', s))).toEqual(['done', 'done', 'done', 'current'])
  })
  it('knows how far only the first pass is', () => {
    expect(transferRatio(transfer())).toBeNull()
    expect(transferRatio(transfer({ objects_scanned: 100, pass_objects_copied: 25 }))).toBe(0.25)
    expect(transferRatio(transfer({ objects_scanned: 100, pass_objects_copied: 25, bytes_scanned: 1000, pass_bytes_copied: 500 }))).toBe(0.5)
    expect(transferRatio(transfer({ objects_scanned: 10, pass_objects_copied: 12 }))).toBe(1)
    expect(transferRatio(transfer({ step: 'diffing', pass: 2, objects_scanned: 100, pass_objects_copied: 25 }))).toBeNull()
    expect(transferRatio(transfer({ step: 'forming' }))).toBeNull()
  })
  it('adds the running pass to what earlier passes copied', () => {
    expect(transferCounts(transfer({ objects_copied: 10, bytes_copied: 100, pass_objects_copied: 5, pass_bytes_copied: 50 }))).toEqual({ objects: 15, bytes: 150 })
  })
  it('polls fast while a migration, a rollback or the end of a switch runs', () => {
    expect(storagePollMs({ status: 'ready', cluster: cluster({ migration: transfer() }), archive: undefined })).toBe(3_000)
    expect(storagePollMs({ status: 'ready', cluster: undefined, archive: archive({ status: 'finishing' }) })).toBe(3_000)
    expect(storagePollMs({ status: 'ready', cluster: undefined, archive: archive({ status: 'rolling_back' }) })).toBe(3_000)
    expect(storagePollMs({ status: 'ready', cluster: undefined, archive: archive() })).toBe(15_000)
    expect(archiveUnsettled(archive({ status: 'finishing' }))).toBe(true)
    expect(archiveUnsettled(undefined)).toBe(false)
  })
})

describe('the archive', () => {
  const at = Date.parse('2026-11-24T12:00:00Z')
  it('counts the time left', () => {
    expect(archiveLeft('2026-12-01T12:00:00Z', at)).toEqual({ expired: false, days: 7, hours: 0 })
    expect(archiveLeft('2026-11-26T15:00:01Z', at)).toEqual({ expired: false, days: 2, hours: 4 })
    expect(archiveLeft('2026-11-24T12:20:00Z', at)).toEqual({ expired: false, days: 0, hours: 1 })
    expect(archiveLeft('2026-11-24T12:00:00Z', at).expired).toBe(true)
    expect(archiveLeft('garbage', at).expired).toBe(true)
  })
  it('rolls back only when the switch has finished, and deletes unless a rollback is running', () => {
    expect([archive(), archive({ status: 'finishing' }), archive({ status: 'rolling_back' })].map(archiveCanRollback)).toEqual([true, false, false])
    expect([archive(), archive({ status: 'finishing' })].map(archiveCanDelete)).toEqual([true, true])
    expect(archiveCanDelete(archive({ status: 'rolling_back', rollback: transfer() }))).toBe(false)
    expect(archiveCanDelete(archive({ status: 'rolling_back', rollback: transfer({ failed: true }) }))).toBe(true)
  })
  it('asks for the project name exactly', () => {
    expect(projectNameMatches('Shop', 'Shop')).toBe(true)
    for (const typed of ['', 'shop', 'Shop ', ' Shop']) expect(projectNameMatches(typed, 'Shop')).toBe(false)
    expect(projectNameMatches('', '')).toBe(false)
  })
})

describe('capacity and gateway readings', () => {
  const GiB = 1 << 30
  it('reads a member disk: used bytes, free share, low below 10 %', () => {
    expect(memberUsage({})).toEqual({ used: null, freePct: null, low: false })
    expect(memberUsage({ used_bytes: 5 })).toEqual({ used: 5, freePct: null, low: false })
    expect(memberUsage({ used_bytes: 20 * GiB, disk_total_bytes: 100 * GiB, disk_free_bytes: 80 * GiB })).toEqual({ used: 20 * GiB, freePct: 80, low: false })
    expect(memberUsage({ used_bytes: 1, disk_total_bytes: 100, disk_free_bytes: 9 })).toMatchObject({ freePct: 9, low: true })
    expect(memberUsage({ used_bytes: 1, disk_total_bytes: 100, disk_free_bytes: 10 })).toMatchObject({ freePct: 10, low: false })
    expect(memberUsage({ disk_total_bytes: 100, disk_free_bytes: 0 })).toMatchObject({ freePct: 0, low: true })
    // A reading that cannot be right is clamped, not shown as 120 %.
    expect(memberUsage({ disk_total_bytes: 100, disk_free_bytes: 120 })).toMatchObject({ freePct: 100 })
  })
  it('calls amplification high only beyond the copies by half, with real data', () => {
    expect(amplification({ replicas: 3 })).toBeNull()
    expect(amplification({ replicas: 3, amplification: 3.04, object_bytes: 10 * GiB })).toEqual({ ratio: 3, high: false })
    expect(amplification({ replicas: 3, amplification: 4.5, object_bytes: 10 * GiB })).toEqual({ ratio: 4.5, high: false })
    expect(amplification({ replicas: 3, amplification: 5.82, object_bytes: 10 * GiB })).toEqual({ ratio: 5.8, high: true })
    // Small clusters are metadata and Raft files: never flagged.
    expect(amplification({ replicas: 3, amplification: 40, object_bytes: 3 << 20 })).toEqual({ ratio: 40, high: false })
    expect(amplification({ replicas: 2, amplification: 3.2, object_bytes: 2 * GiB })).toEqual({ ratio: 3.2, high: true })
  })
  it('formats percentages and edge host ratios', () => {
    expect([92.3, 4.26, 100, 0, 9.99].map(fmtPct)).toEqual(['92%', '4.3%', '100%', '0%', '10%'])
    expect(hostHitPct({ hit_ratio: null })).toBeNull()
    expect(hostHitPct({ hit_ratio: 0.923 })).toBeCloseTo(92.3)
    expect(hostHitPct({ hit_ratio: 0 })).toBe(0)
  })
  it('classifies a member by what the gateways saw', () => {
    expect(gatewayState(undefined)).toBe('none')
    expect(gatewayState({ picks: 10, dial_failures: 0, probe_ms: 1.2 })).toBe('ok')
    expect(gatewayState({ picks: 10, dial_failures: 3, probe_ms: 1.2 })).toBe('failing')
    expect(gatewayState({ picks: 0, dial_failures: 3, probe_ms: 0, down: true })).toBe('down')
  })
})
