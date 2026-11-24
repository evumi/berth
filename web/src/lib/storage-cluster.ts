// Object storage cluster console logic (API.md "Object storage": PUT /cluster, member remove and
// replace, repair). Pure functions, so the rules the form enforces are tested without a browser.
import type { StorageArchive, StorageCluster, StorageClusterMember, StorageClusterMemberStatus, StorageClusterState, StorageEdgeHost, StorageMemberGateway, StorageTransfer, StorageTransferStep, StorageView } from './storage'

export const CLUSTER_MIN_MEMBERS = 3
export const CLUSTER_MAX_MEMBERS = 5
export const CLUSTER_MIN_REPLICAS = 2

export interface ClusterNode { id: string; name: string; region?: string }
export type ClusterTone = 'ok' | 'progress' | 'warn' | 'danger' | 'neutral'

/** A cluster has 3 or 5 members: four voters tolerate no more failures than three. */
export const validMemberCount = (n: number) => n === CLUSTER_MIN_MEMBERS || n === CLUSTER_MAX_MEMBERS

/** Picking nodes appends up to five; picking one again removes it. */
export function toggleNode(selected: readonly string[], id: string): string[] {
  if (selected.includes(id)) return selected.filter((n) => n !== id)
  return selected.length >= CLUSTER_MAX_MEMBERS ? [...selected] : [...selected, id]
}

export type SelectionIssue = 'few' | 'four' | null
/** Why the picked nodes cannot form a cluster yet; null when they can. */
export function selectionIssue(count: number): SelectionIssue {
  if (validMemberCount(count)) return null
  return count === 4 ? 'four' : 'few'
}

/** Copies per object: 2 up to the number of members. */
export function replicaOptions(members: number): number[] {
  const max = Math.max(CLUSTER_MIN_REPLICAS, members)
  return Array.from({ length: max - CLUSTER_MIN_REPLICAS + 1 }, (_, i) => CLUSTER_MIN_REPLICAS + i)
}
/** The server's default is min(members, 3). */
export const defaultReplicas = (members: number) => Math.min(Math.max(members, CLUSTER_MIN_REPLICAS), 3)
/** Keeps a chosen count while the member count still allows it, else falls back to the default. */
export function clampReplicas(replicas: number, members: number): number {
  return replicaOptions(members).includes(replicas) ? replicas : defaultReplicas(members)
}

/**
 * Whether the picked nodes sit in one region. `unknown` when a panel does not report regions
 * (the server still enforces one region unless stretch is allowed), so the switch stays available.
 */
export type RegionSpread = 'single' | 'multi' | 'unknown'
export function regionSpread(nodes: readonly ClusterNode[], selected: readonly string[]): RegionSpread {
  const picked = nodes.filter((n) => selected.includes(n.id))
  const known = new Set(picked.filter((n) => n.region !== undefined).map((n) => n.region))
  if (known.size > 1) return 'multi'
  return picked.some((n) => n.region === undefined) ? 'unknown' : 'single'
}

/** The request body for forming a cluster; stretch is only sent when the nodes call for it. */
export function formBody(nodes: readonly ClusterNode[], selected: readonly string[], replicas: number, allowStretch: boolean) {
  const spread = regionSpread(nodes, selected)
  return { nodes: [...selected], replicas: clampReplicas(replicas, selected.length), ...(spread !== 'single' && allowStretch ? { allow_stretch: true } : {}) }
}

export const clusterTone: Record<StorageClusterState, ClusterTone> = { forming: 'progress', ready: 'ok', degraded: 'warn', no_quorum: 'danger' }
export const memberTone: Record<StorageClusterMemberStatus, ClusterTone> = { provisioning: 'progress', joining: 'progress', ready: 'ok', degraded: 'warn', offline: 'warn', leaving: 'progress', failed: 'danger' }

/** One change at a time: member actions and repair wait while an operation or a repair scan runs. */
export const clusterBusy = (c: StorageCluster) => !!c.operation || !!c.repair?.running

/** The cluster is changing or unhealthy, so the view is worth fetching often. */
export const clusterUnsettled = (c: StorageCluster | undefined) => !!c && (clusterBusy(c) || c.state !== 'ready' || !!c.migration)

/** A rollback runs, or the switch is still revoking keys and restarting applications. */
export const archiveUnsettled = (a: StorageArchive | undefined) => !!a && a.status !== 'ready'

const SLOW_POLL = 15_000
const FAST_POLL = 3_000
/** Refetch interval of the storage view: quick while storage deploys or a cluster changes, else the usual 15 s. */
export function storagePollMs(view: Pick<StorageView, 'status' | 'cluster' | 'archive'> | undefined): number {
  if (view?.status === 'provisioning') return 2_000
  return clusterUnsettled(view?.cluster) || archiveUnsettled(view?.archive) ? FAST_POLL : SLOW_POLL
}

/** Nodes a replaced member may move to: online workers not already carrying another member. */
export function replaceTargets(cluster: StorageCluster, nodes: readonly ClusterNode[], member: StorageClusterMember): ClusterNode[] {
  const taken = new Set(cluster.members.filter((m) => m.service_id !== member.service_id).map((m) => m.node_id))
  return nodes.filter((n) => n.id !== member.node_id && !taken.has(n.id))
}

/** Where a new cluster can be formed: no storage yet. Single-node storage is not converted. */
export const canFormCluster = (v: Pick<StorageView, 'enabled' | 'service_id' | 'cluster'>) => !v.cluster && !v.enabled && !v.service_id

/** Members, head first as the API sends them; the leader is marked, not moved. */
export const memberName = (m: Pick<StorageClusterMember, 'node_name' | 'node_id'>) => m.node_name || m.node_id

export function operationTarget(c: StorageCluster): StorageClusterMember | undefined {
  const target = c.operation?.target
  return target ? c.members.find((m) => m.service_id === target) : undefined
}

// ---------- Migrating single-node storage into a cluster ----------

/** The server's rule: a pass that copies at most this much leaves little behind, and the next one is the final pass. */
export const CONVERGED_OBJECTS = 25
export const CONVERGED_MB = 64
/** How long the retired storage is kept for a rollback. */
export const ARCHIVE_DAYS = 7

/** Where the console offers to migrate: Berth-managed single-node storage that runs, with nothing kept from an earlier switch. */
export function canMigrate(v: Pick<StorageView, 'enabled' | 'status' | 'service_id' | 'cluster' | 'archive' | 'ownership' | 'owner_service_id'>): boolean {
  return v.enabled && v.status === 'ready' && !!v.service_id && !v.cluster && !v.archive && v.ownership === 'managed' && !v.owner_service_id
}

/** The wizard asks for the nodes, then the copies, then confirms what the switch does. */
export type WizardStep = 'nodes' | 'copies' | 'confirm'
export const WIZARD_STEPS: readonly WizardStep[] = ['nodes', 'copies', 'confirm']
export const nextWizardStep = (s: WizardStep): WizardStep => WIZARD_STEPS[Math.min(WIZARD_STEPS.indexOf(s) + 1, WIZARD_STEPS.length - 1)]!
export const prevWizardStep = (s: WizardStep): WizardStep => WIZARD_STEPS[Math.max(WIZARD_STEPS.indexOf(s) - 1, 0)]!
/** Whether the wizard may leave `step` forward (or, on the last step, start): nodes need 3 or 5, the last step needs the owner's acknowledgement. */
export function wizardCanContinue(step: WizardStep, picked: number, acknowledged: boolean): boolean {
  if (step === 'nodes') return validMemberCount(picked)
  if (step === 'confirm') return validMemberCount(picked) && acknowledged
  return true
}

/** Stages of a migration, in order; the switch itself is instant and has none. */
export const MIGRATION_STAGES: readonly StorageTransferStep[] = ['forming', 'copying', 'diffing', 'final']
export type StageState = 'done' | 'current' | 'pending'
export function stageState(current: StorageTransferStep, stage: StorageTransferStep): StageState {
  const a = MIGRATION_STAGES.indexOf(stage)
  const b = MIGRATION_STAGES.indexOf(current)
  return a < b ? 'done' : a === b ? 'current' : 'pending'
}

/** How far the running pass is, 0 to 1; only the first pass knows its size (it lists as it copies, so the ratio can only grow). */
export function transferRatio(t: Pick<StorageTransfer, 'step' | 'pass' | 'objects_scanned' | 'objects_copied' | 'pass_objects_copied' | 'bytes_scanned' | 'pass_bytes_copied'>): number | null {
  if (t.step !== 'copying' || t.pass !== 1) return null
  if (t.bytes_scanned > 0) return Math.min(t.pass_bytes_copied / t.bytes_scanned, 1)
  if (t.objects_scanned > 0) return Math.min(t.pass_objects_copied / t.objects_scanned, 1)
  return null
}

/** Files and bytes the console shows for a transfer: the running pass while it has numbers, else the total so far. */
export function transferCounts(t: StorageTransfer): { objects: number; bytes: number } {
  return { objects: t.objects_copied + t.pass_objects_copied, bytes: t.bytes_copied + t.pass_bytes_copied }
}

/** Time left of the archive: whole days, then the hours of the last day. */
export function archiveLeft(expiresAt: string, now: number): { expired: boolean; days: number; hours: number } {
  const ms = Date.parse(expiresAt) - now
  if (!Number.isFinite(ms) || ms <= 0) return { expired: true, days: 0, hours: 0 }
  const hours = Math.ceil(ms / 3_600_000)
  return { expired: false, days: Math.floor(hours / 24), hours: hours % 24 }
}

/** Rolling back needs a finished switch; deleting waits only for a rollback that is still going. */
export const archiveCanRollback = (a: StorageArchive) => a.status === 'ready'
export const archiveCanDelete = (a: StorageArchive) => a.status !== 'rolling_back' || !!a.rollback?.failed
/** Both destructive archive actions are confirmed by typing the project's name exactly. */
export const projectNameMatches = (typed: string, name: string) => name !== '' && typed === name

/** Bound applications named in the confirmation: the unique services of this environment's bindings. */
export const boundApps = (v: Pick<StorageView, 'bindings'>) => new Set(v.bindings.map((b) => b.service_id)).size

// ---------- Observability: capacity, gateways, edge hosts ----------

/** A member whose filesystem has less than this share free is shown as running low (the alert default). */
export const DISK_LOW_PCT = 10
/** Stored bytes beyond the copies by more than this share are worth a look (the alert's default threshold). */
export const AMPLIFICATION_HIGH_PCT = 50

export interface MemberUsage {
  used: number | null
  /** Free share of the member's filesystem, whole percent; null while unknown. */
  freePct: number | null
  low: boolean
}

/** What a member row says about its disk: used bytes, and the free share when the filesystem is known. */
export function memberUsage(m: Pick<StorageClusterMember, 'used_bytes' | 'disk_total_bytes' | 'disk_free_bytes'>): MemberUsage {
  const total = m.disk_total_bytes ?? 0
  const freePct = total > 0 && m.disk_free_bytes !== undefined ? Math.max(0, Math.min(100, Math.round((m.disk_free_bytes / total) * 100))) : null
  return { used: m.used_bytes ?? null, freePct, low: freePct !== null && freePct < DISK_LOW_PCT }
}

/** Stored-to-object ratio against the copies: `high` when it exceeds them by more than the alert's share. */
export function amplification(c: Pick<StorageCluster, 'amplification' | 'replicas' | 'object_bytes'>): { ratio: number; high: boolean } | null {
  if (!c.amplification || c.amplification <= 0) return null
  // A few bytes of objects are mostly metadata and Raft files: the ratio says nothing.
  const meaningful = (c.object_bytes ?? 0) >= 1 << 30
  return { ratio: Math.round(c.amplification * 10) / 10, high: meaningful && c.amplification > c.replicas * (1 + AMPLIFICATION_HIGH_PCT / 100) }
}

/** Whole percent, one decimal below 10: 92.3 → "92%", 4.26 → "4.3%". */
export function fmtPct(v: number): string {
  return v >= 10 ? `${Math.round(v)}%` : `${Math.round(v * 10) / 10}%`
}

/** An edge host's hit ratio as a percentage, or null before its first request. */
export function hostHitPct(h: Pick<StorageEdgeHost, 'hit_ratio'>): number | null {
  return h.hit_ratio === null || h.hit_ratio === undefined ? null : h.hit_ratio * 100
}

/** Gateway counters of a member: has it been picked, and did dialing it fail? */
export function gatewayState(g: StorageMemberGateway | undefined): 'none' | 'ok' | 'failing' | 'down' {
  if (!g) return 'none'
  if (g.down) return 'down'
  return g.dial_failures > 0 ? 'failing' : 'ok'
}
