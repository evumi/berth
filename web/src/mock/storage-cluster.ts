// Object storage cluster mock (API.md "Object storage": PUT /cluster, member remove and replace,
// repair). The cluster is the project's, so it is shared by every environment's storage view.
//
// Seeds, per project (the `?cluster=` switch picks what prj_internal starts with):
//   prj_blog      no storage: form a cluster from the node list (forming → ready).
//   prj_internal  ready (default) | pressure (ready, but a disk is nearly full, stored bytes are far
//                 above the copies, one member fails dials) | degraded (a member is offline and a replace is running, it
//                 finishes after a few polls) | offline (a member is offline, nothing runs) |
//                 noquorum (two of three are offline) | none.
//   prj_shop      single-node storage: owners migrate it into a cluster (forming → copying → diff passes
//                 → final pass → switch), which leaves an archive to roll back to or delete. `?migrate=fail`
//                 makes the first copy stop with an error until it is retried.
// Every GET of the storage view is one poll: operations move one step per poll.
import type { StorageArchive, StorageCluster, StorageClusterMember, StorageClusterOperation, StorageEdgeHost, StorageTransfer, StorageView } from '@/lib/storage'
import * as F from './fixtures'

type Json = (status: number, body?: unknown) => Response
type Err = (status: number, code: string, message: string, field?: string) => Response

interface MockOp extends StorageClusterOperation { polls: number; new_member?: StorageClusterMember }
/** A migration in progress: the transfer the view shows, and what it takes to finish a pass. */
interface MockMigration { transfer: StorageTransfer; polls: number; failedOnce: boolean; fail: boolean }
interface MockArchive extends StorageArchive { polls: number }
interface MockCluster {
  project?: string
  migration?: MockMigration
  members: StorageClusterMember[]
  replicas: number
  stretch: boolean
  op?: MockOp
  repair?: StorageCluster['repair']
  lastError?: string
  /** Capacity trouble: a nearly full disk, amplified use and failing dials (`?cluster=pressure`). */
  pressure?: boolean
}

/** Online workers; hk-4 stays free for replace and add. lab-1 carries no region label. */
export const CLUSTER_NODES = [
  { id: 'node_cl_hk1', name: 'hk-1', region: 'hk' },
  { id: 'node_cl_hk2', name: 'hk-2', region: 'hk' },
  { id: 'node_cl_hk3', name: 'hk-3', region: 'hk' },
  { id: 'node_cl_hk4', name: 'hk-4', region: 'hk' },
  { id: 'node_cl_sg2', name: 'sg-2', region: 'sg' },
  { id: 'node_cl_lab1', name: 'lab-1', region: '' },
]

/** The node the single-node storage runs on: a migration may use it too. */
const TOKYO = { id: 'node_tokyo1', name: 'tokyo-1', region: 'jp' }
export const MIGRATION_NODES = [TOKYO, ...CLUSTER_NODES]

/** Steps of each operation, one per poll. */
const STEPS: Record<StorageClusterOperation['kind'], string[]> = {
  form: ['starting', 'joining', 'repairing'],
  add: ['starting', 'joining', 'repairing'],
  remove: ['drain', 'leave', 'repairing', 'delete'],
  replace: ['starting', 'joining', 'removing', 'repairing'],
  reconfigure: ['restarting', 'restarting'],
  repair: ['repairing', 'repairing', 'repairing'],
  migrate: ['forming', 'copying', 'diffing', 'final'],
}

const clusters = new Map<string, MockCluster>()
const seeded = new Set<string>()
let seq = 0
const now = () => new Date().toISOString()
const ago = (minutes: number) => new Date(Date.now() - minutes * 60_000).toISOString()
const nodeOf = (id: string) => CLUSTER_NODES.find((n) => n.id === id) ?? (id === TOKYO.id ? TOKYO : undefined)
const archives = new Map<string, MockArchive>()
/** Totals of the single-node storage being copied. */
const TOTAL_OBJECTS = 1240
const TOTAL_BYTES = 3_650_722_201
const majority = (n: number) => Math.floor(n / 2) + 1

function member(node: string, status: StorageClusterMember['status'], patch: Partial<StorageClusterMember> = {}): StorageClusterMember {
  const n = nodeOf(node)!
  return { service_id: `svc_cluster_${node.replace('node_cl_', '')}_${++seq}`, node_id: n.id, node_name: n.name, region: n.region, status, joined_at: ago(60 * 24 * 3), ...patch }
}

function seed(project: string, flag: string): MockCluster | undefined {
  if (project !== 'prj_internal' || flag === 'none') return undefined
  const [a, b, c] = [member('node_cl_hk1', 'ready', { head: true }), member('node_cl_hk2', 'ready'), member('node_cl_hk3', 'ready')]
  const cluster: MockCluster = { members: [a, b, c], replicas: 3, stretch: false, repair: { scanned: 1280, repaired: 0, undecidable: 0, unrecoverable: 0, bytes_copied: 0, last_run: ago(90), running: false } }
  if (flag === 'pressure') cluster.pressure = true
  if (flag === 'degraded') {
    b.status = 'offline'
    b.error = 'The node has been offline for 12 minutes.'
    cluster.op = { kind: 'replace', step: 'starting', target: b.service_id, started_at: now(), polls: 0 }
  }
  if (flag === 'offline') { b.status = 'offline'; b.error = 'The node has been offline for 12 minutes.' }
  if (flag === 'noquorum') { b.status = 'offline'; c.status = 'offline'; b.error = c.error = 'The node has been offline for 12 minutes.' }
  return cluster
}

function stateOf(c: MockCluster): { state: StorageCluster['state']; voters: number; live: number } {
  const joined = c.members.filter((m) => !['provisioning', 'joining'].includes(m.status))
  const live = joined.filter((m) => m.status === 'ready').length
  if (c.op?.kind === 'form' && joined.length < c.members.length) return { state: 'forming', voters: joined.length, live }
  if (c.migration?.transfer.step === 'forming') return { state: 'forming', voters: joined.length, live }
  if (live < majority(Math.max(joined.length, 1))) return { state: 'no_quorum', voters: joined.length, live }
  return { state: live < joined.length ? 'degraded' : 'ready', voters: joined.length, live }
}

const GiB = 1 << 30
/** What a ready member reports: bytes held, its filesystem and what the gateways did with it. */
function observe(c: MockCluster, m: StorageClusterMember, index: number): Partial<StorageClusterMember> {
  if (m.status === 'offline') return { gateway: { picks: 3120 - index * 400, dial_failures: 41 + index, probe_ms: 0, down: true } }
  if (m.status !== 'ready' && m.status !== 'leaving') return {}
  const used = (11.2 + index * 0.4) * GiB
  const total = 100 * GiB
  const low = c.pressure && index === 2
  const free = low ? 6 * GiB : total - used - 22 * GiB
  return {
    voter: true, used_bytes: Math.round(low ? 93 * GiB : used), disk_total_bytes: total, disk_free_bytes: Math.round(free),
    gateway: { picks: 5210 - index * 740, dial_failures: c.pressure && index === 1 ? 38 : 0, probe_ms: 1.2 + index * 0.9 },
  }
}

function viewOf(c: MockCluster): StorageCluster {
  const { state, voters, live } = stateOf(c)
  const leader = state === 'no_quorum' ? undefined : c.members.find((m) => m.status === 'ready')?.service_id
  const op = c.op && { kind: c.op.kind, step: c.op.step, target: c.op.target, started_at: c.op.started_at, error: c.op.error }
  return {
    state, replicas: c.replicas, allow_stretch: c.stretch, voters, live, quorum: majority(Math.max(c.members.length, 1)), leader,
    members: c.members.map((m, i) => ({ ...m, leader: m.service_id === leader && !c.migration, head: c.migration ? false : m.head, ...observe(c, m, i) })), ...(op ? { operation: op } : {}), ...(c.migration ? { migration: { ...c.migration.transfer } } : {}), ...(c.lastError ? { last_error: c.lastError } : {}), ...(c.repair ? { repair: { ...c.repair } } : {}),
    ...capacity(c, state),
  }
}

/** The capacity reading and the gateways' connections; none while the cluster is forming. */
function capacity(c: MockCluster, state: StorageCluster['state']): Partial<StorageCluster> {
  if (state === 'forming') return {}
  const objects = 11.3 * GiB
  const stored = c.members.reduce((sum, m, i) => sum + (observe(c, m, i).used_bytes ?? 0), 0)
  const copies = c.pressure ? 5.8 : c.replicas
  return {
    object_bytes: Math.round(objects), stored_bytes: Math.round(c.pressure ? objects * copies : stored), amplification: Math.round(copies * 100) / 100, observed_at: ago(0.3),
    gateway: { connections: 14, nodes: Math.min(3, c.members.length) },
  }
}

/** Public bucket domains of the project, as the edge reports them: busy, no requests yet, not reported. */
const EDGE_HOSTS: StorageEdgeHost[] = [
  { host: 'cdn.harbor.dev', bucket: 'assets', hits: 184_220, misses: 14_870, hit_ratio: 0.925, bytes: 3.4 * GiB, entries: 2_410, nodes: 2 },
  { host: 'files.harbor.dev', bucket: 'downloads', hits: 0, misses: 0, hit_ratio: null, bytes: 0, entries: 0, nodes: 2 },
  { host: 'media.harbor.dev', bucket: 'media', hits: 0, misses: 0, hit_ratio: null, bytes: 0, entries: 0, nodes: 0 },
]

/** One poll: the running operation takes its next step; when its last step is done it applies. */
function advance(c: MockCluster) {
  if (c.migration) { advanceMigration(c); return }
  const op = c.op
  if (!op) return
  const steps = STEPS[op.kind]
  op.polls++
  if (op.polls < steps.length + 1) {
    op.step = steps[Math.min(op.polls, steps.length - 1)]!
    if (op.kind === 'form') for (const m of c.members) m.status = op.polls === 1 ? 'provisioning' : op.polls === 2 ? 'joining' : 'ready'
    if (op.kind === 'repair') c.repair = { ...(c.repair ?? { scanned: 0, repaired: 0, undecidable: 0, unrecoverable: 0, bytes_copied: 0 }), scanned: 400 * op.polls, repaired: 12 * op.polls, bytes_copied: 3_145_728 * op.polls, running: true }
    return
  }
  if (op.kind === 'remove') c.members = c.members.filter((m) => m.service_id !== op.target)
  if (op.kind === 'replace') {
    const old = c.members.find((m) => m.service_id === op.target)
    const next = op.new_member ?? member(old?.node_id ?? CLUSTER_NODES[3]!.id, 'ready')
    c.members = c.members.map((m) => (m.service_id === op.target ? { ...next, status: 'ready', joined_at: now(), head: old?.head } : m))
  }
  if (op.kind === 'add') for (const m of c.members) m.status = 'ready'
  if (op.kind === 'form') for (const m of c.members) m.status = 'ready'
  if (op.kind === 'repair' || op.kind === 'replace' || op.kind === 'remove' || op.kind === 'add') c.repair = { ...(c.repair ?? { scanned: 0, repaired: 0, undecidable: 0, unrecoverable: 0, bytes_copied: 0 }), scanned: 1320, repaired: op.kind === 'repair' ? 36 : 18, bytes_copied: 9_437_184, last_run: now(), running: false }
  c.op = undefined
}

export function clusterFor(project: string, flag: string): MockCluster | undefined {
  if (!seeded.has(project)) {
    seeded.add(project)
    const c = seed(project, flag)
    if (c) clusters.set(project, c)
  }
  return clusters.get(project)
}

/** Brings a project's storage view in line with its cluster: storage is on once there is one. */
export function syncCluster(v: StorageView, project: string, flag: string) {
  const c = clusterFor(project, flag)
  const archive = archives.get(project)
  if (archive) v.archive = archiveView(archive)
  else delete v.archive
  if (!c) {
    delete v.cluster
    delete v.edge_hosts
    // Nothing to attach to yet: offer the nodes a new cluster could use.
    if (!v.enabled && !v.service_id) v.replica_nodes = CLUSTER_NODES.map((n) => ({ ...n }))
    if (v.enabled && v.service_id) v.migration_nodes = MIGRATION_NODES.map((n) => ({ ...n }))
    // After a rollback the single source serves again.
    if (project === 'prj_shop' && v.enabled) Object.assign(v, { service_id: 'svc_storage', node_id: 'node_tokyo1', node_name: 'tokyo-1' })
    return
  }
  delete v.migration_nodes
  if (c.migration) {
    // The old storage keeps serving: only the cluster being built shows.
    v.cluster = viewOf(c)
    return
  }
  const head = c.members.find((m) => m.head) ?? c.members[0]!
  const forming = stateOf(c).state === 'forming'
  Object.assign(v, {
    enabled: true, status: forming ? 'provisioning' : 'ready', ownership: 'managed', error: '', service_id: head.service_id, node_id: head.node_id, node_name: head.node_name,
    endpoint: 'https://s3.harbor.preview.example.com', default_domain: 's3.harbor.preview.example.com', primary_domain: 's3.harbor.preview.example.com',
    replica_nodes: CLUSTER_NODES.filter((n) => !c.members.some((m) => m.node_id === n.id)).map((n) => ({ ...n })),
    cluster: viewOf(c),
    edge_hosts: forming ? [] : EDGE_HOSTS.map((h) => ({ ...h })),
  })
}

interface Hooks {
  on: (method: string, pattern: string, handler: (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>) => void
  json: Json
  err: Err
  role: () => string | undefined
  flag: (name: string, fallback: string) => string
  /** The storage view of the request's project, or an error response. */
  view: (m: RegExpMatchArray, url: URL) => StorageView | Response
}

export function installClusterMock({ on, json, err, role, flag, view }: Hooks) {
  const base = '/orgs/:org/projects/:project/storage/cluster'
  const mode = () => flag('cluster', 'ready')
  /** Common checks: a project, member role, and the cluster record. */
  function guard(m: RegExpMatchArray, url: URL): { v: StorageView; project: string } | Response {
    const v = view(m, url)
    if (v instanceof Response) return v
    if (role() === 'viewer') return err(403, 'forbidden', 'Members only')
    return { v, project: m[2]! }
  }
  const finish = (v: StorageView, project: string) => { syncCluster(v, project, mode()); return json(200, v) }

  on('PUT', base, (m, b, url) => {
    const g = guard(m, url)
    if (g instanceof Response) return g
    const { v, project } = g
    const nodes: unknown = b?.nodes
    if (!Array.isArray(nodes) || new Set(nodes).size !== nodes.length) return err(422, 'invalid', 'nodes must be distinct node IDs', 'nodes')
    const existing = clusterFor(project, mode())
    if (!existing && (v.enabled || v.service_id)) return err(409, 'conflict', 'Single-node storage is not converted to a cluster')
    if (existing?.op || existing?.repair?.running) return err(409, 'cluster_busy', 'Another cluster change is running')
    if (![3, 5].includes(nodes.length)) return err(422, 'invalid', 'A cluster has 3 or 5 members', 'nodes')
    const picked = nodes.map((id: string) => nodeOf(id))
    if (picked.some((n) => !n)) return err(422, 'invalid', 'Choose online worker nodes', 'nodes')
    const replicas = b.replicas ?? Math.min(nodes.length, 3)
    if (!Number.isInteger(replicas) || replicas < 2 || replicas > nodes.length) return err(422, 'invalid', `replicas must be between 2 and ${nodes.length}`, 'replicas')
    const stretch = !!b.allow_stretch
    if (new Set(picked.map((n) => n!.region)).size > 1 && !stretch) return err(422, 'invalid', 'The nodes are in different regions; allow stretch to span them', 'allow_stretch')
    if (!existing) {
      const members = picked.map((n, i) => member(n!.id, 'provisioning', { head: i === 0, joined_at: undefined }))
      clusters.set(project, { members, replicas, stretch, op: { kind: 'form', step: 'starting', started_at: now(), polls: 0 } })
      return finish(v, project)
    }
    const current = existing.members.map((x) => x.node_id)
    if (!current.every((id) => nodes.includes(id))) return err(422, 'invalid', 'nodes must include every current member', 'nodes')
    const added = nodes.filter((id: string) => !current.includes(id))
    if (added.length) {
      if (stateOf(existing).state !== 'ready') return err(409, 'quorum', 'Every member must be healthy before members are added')
      existing.members.push(...added.map((id: string) => member(id, 'provisioning', { joined_at: undefined })))
      existing.op = { kind: 'add', step: 'starting', started_at: now(), polls: 0 }
    } else if (replicas !== existing.replicas) existing.op = { kind: 'reconfigure', step: 'restarting', started_at: now(), polls: 0 }
    existing.replicas = replicas
    existing.stretch = stretch
    return finish(v, project)
  })

  // ---- migrating single-node storage into a cluster (owners) ----
  const owner = () => role() === 'owner'
  on('POST', `${base}/migrate`, (m, b, url) => {
    const g = guard(m, url)
    if (g instanceof Response) return g
    if (!owner()) return err(403, 'forbidden', 'Owners only')
    const { v, project } = g
    const existing = clusterFor(project, mode())
    if (existing?.migration) {
      // A failed migration retries; anything else is already running.
      if (!existing.migration.transfer.failed) return err(409, 'conflict', 'A migration of this storage is already running.')
      existing.migration.transfer.failed = false
      delete existing.migration.transfer.error
      existing.migration.polls = 0
      return finish(v, project)
    }
    if (!v.enabled || !v.service_id || existing) return err(409, 'conflict', 'This storage cannot be migrated.')
    if (archives.has(project)) return err(409, 'conflict', 'The previous storage is still kept. Delete it, or roll back to it, before another migration.')
    const nodes: unknown = b?.nodes
    if (!Array.isArray(nodes) || new Set(nodes).size !== nodes.length || ![3, 5].includes(nodes.length)) return err(422, 'invalid', 'A storage cluster has 3 or 5 members.', 'nodes')
    const picked = nodes.map((id: string) => nodeOf(id))
    if (picked.some((n) => !n)) return err(422, 'invalid', 'Choose online worker nodes that take new work.', 'nodes')
    const replicas = b.replicas ?? Math.min(nodes.length, 3)
    if (!Number.isInteger(replicas) || replicas < 2 || replicas > nodes.length) return err(422, 'invalid', `Choose between 2 and ${nodes.length} copies of each object.`, 'replicas')
    if (new Set(picked.map((n) => n!.region)).size > 1 && !b.allow_stretch) return err(422, 'invalid', 'These nodes are in different regions; allow stretch to span them.', 'allow_stretch')
    const members = picked.map((n) => member(n!.id, 'provisioning', { joined_at: undefined }))
    clusters.set(project, {
      project, members, replicas, stretch: !!b.allow_stretch, op: { kind: 'migrate', step: 'forming', started_at: now(), polls: 0 },
      migration: { transfer: transferOf(), polls: 0, failedOnce: false, fail: flag('migrate', 'ok') === 'fail' },
    })
    return finish(v, project)
  })

  on('POST', `${base}/migrate/cancel`, (m, _b, url) => {
    const g = guard(m, url)
    if (g instanceof Response) return g
    if (!owner()) return err(403, 'forbidden', 'Owners only')
    const c = clusterFor(g.project, mode())
    if (!c?.migration) return err(409, 'conflict', 'No migration of this storage is running.')
    clusters.delete(g.project)
    return finish(g.v, g.project)
  })

  const archiveBase = '/orgs/:org/projects/:project/storage/archive'
  const projectName = (id: string) => F.projects.find((p) => p.id === id)?.name ?? ''
  on('POST', `${archiveBase}/rollback`, (m, b, url) => {
    const g = guard(m, url)
    if (g instanceof Response) return g
    if (!owner()) return err(403, 'forbidden', 'Owners only')
    const a = archives.get(g.project)
    if (!a) return err(404, 'not_found', 'There is no previous storage.')
    if (b?.confirm !== projectName(g.project)) return err(422, 'confirm_required', 'Type the project name to confirm.', 'confirm')
    if (a.rollback?.failed) { a.rollback.failed = false; delete a.rollback.error; return finish(g.v, g.project) }
    if (a.rollback) return err(409, 'conflict', 'A rollback is already running.')
    if (a.status === 'finishing') return err(409, 'still_finishing', 'The switch is still finishing: keys are being revoked and applications restarted. Try again in a minute.')
    a.status = 'rolling_back'
    a.polls = 0
    a.rollback = transferOf({ step: 'copying' })
    return finish(g.v, g.project)
  })
  on('DELETE', archiveBase, (m, b, url) => {
    const g = guard(m, url)
    if (g instanceof Response) return g
    if (!owner()) return err(403, 'forbidden', 'Owners only')
    const a = archives.get(g.project)
    if (!a) return err(404, 'not_found', 'There is no previous storage.')
    if (b?.confirm !== projectName(g.project)) return err(422, 'confirm_required', 'Type the project name to confirm.', 'confirm')
    archives.delete(g.project)
    return finish(g.v, g.project)
  })

  on('POST', `${base}/members/:member/remove`, (m, _b, url) => {
    const g = guard(m, url)
    if (g instanceof Response) return g
    const c = clusterFor(g.project, mode())
    const target = c?.members.find((x) => x.service_id === decodeURIComponent(m[3]!))
    if (!c || !target) return err(404, 'not_found', 'Member not found')
    if (c.op || c.repair?.running) return err(409, 'cluster_busy', 'Another cluster change is running')
    const { live } = stateOf(c)
    if (c.members.length - 1 < 3) return err(409, 'quorum', 'Removing it would leave fewer than 3 members')
    if (c.members.length - 1 < c.replicas) return err(409, 'quorum', 'Removing it would leave fewer members than copies')
    if (live - (target.status === 'ready' ? 1 : 0) < majority(c.members.length - 1)) return err(409, 'quorum', 'A majority of the remaining members would not be live')
    c.op = { kind: 'remove', step: 'drain', target: target.service_id, started_at: now(), polls: 0 }
    target.status = 'leaving'
    return json(202)
  })

  on('POST', `${base}/members/:member/replace`, (m, b, url) => {
    const g = guard(m, url)
    if (g instanceof Response) return g
    const c = clusterFor(g.project, mode())
    const target = c?.members.find((x) => x.service_id === decodeURIComponent(m[3]!))
    if (!c || !target) return err(404, 'not_found', 'Member not found')
    if (c.op || c.repair?.running) return err(409, 'cluster_busy', 'Another cluster change is running')
    const node = b?.node_id ?? target.node_id
    if (!nodeOf(node) || (node !== target.node_id && c.members.some((x) => x.node_id === node))) return err(422, 'invalid', 'Choose an online worker without a member', 'node_id')
    const liveWithout = c.members.filter((x) => x.service_id !== target.service_id && x.status === 'ready').length
    if (liveWithout < majority(c.members.length)) return err(409, 'quorum', 'A majority of the current members must be live without it')
    c.op = { kind: 'replace', step: 'starting', target: target.service_id, started_at: now(), polls: 0, new_member: member(node, 'ready', { head: target.head }) }
    return json(202)
  })

  on('POST', `${base}/repair`, (m, _b, url) => {
    const g = guard(m, url)
    if (g instanceof Response) return g
    const c = clusterFor(g.project, mode())
    if (!c) return err(404, 'not_found', 'No cluster')
    if (c.op || c.repair?.running) return err(409, 'cluster_busy', 'Another cluster change is running')
    c.op = { kind: 'repair', step: 'repairing', started_at: now(), polls: 0 }
    c.repair = { ...(c.repair ?? { scanned: 0, repaired: 0, undecidable: 0, unrecoverable: 0, bytes_copied: 0 }), running: true }
    return json(202)
  })
}

/** Called by the view handler before it answers: one poll of progress. */
export function pollCluster(project: string, flag: string) {
  const c = clusterFor(project, flag)
  if (c) advance(c)
  pollArchive(project)
}

// ---------- Migrating single-node storage ----------

const archiveView = ({ polls: _polls, ...a }: MockArchive): StorageArchive => ({ ...a, ...(a.rollback ? { rollback: { ...a.rollback } } : {}) })

function transferOf(patch: Partial<StorageTransfer> = {}): StorageTransfer {
  return {
    step: 'forming', pass: 1, objects_copied: 0, bytes_copied: 0, pass_objects_copied: 0, pass_bytes_copied: 0, objects_scanned: 0, bytes_scanned: 0,
    last_pass_objects: 0, last_pass_bytes: 0, apps: 2, failed: false, started_at: now(), ...patch,
  }
}

/** One poll of the migration: the cluster forms, the first pass copies in four polls, two diff passes follow, then the switch. */
function advanceMigration(c: MockCluster) {
  const mig = c.migration!
  const t = mig.transfer
  if (t.failed) return
  mig.polls++
  if (t.step === 'forming') {
    for (const m of c.members) m.status = mig.polls === 1 ? 'provisioning' : mig.polls === 2 ? 'joining' : 'ready'
    if (mig.polls >= 3) { t.step = 'copying'; mig.polls = 0; t.objects_scanned = TOTAL_OBJECTS; t.bytes_scanned = TOTAL_BYTES }
    if (c.op) c.op.step = t.step
    return
  }
  if (t.step === 'copying') {
    t.pass_objects_copied = Math.round(TOTAL_OBJECTS * mig.polls / 4)
    t.pass_bytes_copied = Math.round(TOTAL_BYTES * mig.polls / 4)
    if (mig.fail && !mig.failedOnce && mig.polls === 2) {
      mig.failedOnce = true
      t.failed = true
      t.error = 'Copying objects failed several times. Check the old and the new storage, then retry or cancel. The storage in use was not changed.'
      return
    }
    if (mig.polls >= 4) endPass(c, TOTAL_OBJECTS, TOTAL_BYTES, 'diffing')
  } else {
    // Diff passes: 38 files, then 12 (little left), then the final pass finds 3.
    const sizes = [[38, 4_194_304], [12, 1_310_720], [3, 262_144]]
    const [objects, bytes] = sizes[Math.min(t.pass - 2, 2)]!
    t.pass_objects_copied = Math.round(objects! * mig.polls / 2)
    t.pass_bytes_copied = Math.round(bytes! * mig.polls / 2)
    t.objects_scanned = TOTAL_OBJECTS
    if (mig.polls >= 2) {
      if (t.step === 'final') { switchOver(c, objects!, bytes!); return }
      endPass(c, objects!, bytes!, t.pass >= 3 ? 'final' : 'diffing')
    }
  }
  if (c.op) c.op.step = t.step
}

function endPass(c: MockCluster, objects: number, bytes: number, next: StorageTransfer['step']) {
  const mig = c.migration!
  const t = mig.transfer
  t.objects_copied += objects
  t.bytes_copied += bytes
  t.last_pass_objects = objects
  t.last_pass_bytes = bytes
  t.pass_objects_copied = t.pass_bytes_copied = 0
  t.step = next
  t.pass++
  mig.polls = 0
  if (c.op) c.op.step = next
}

/** The switch: the cluster serves, the old storage becomes an archive that finishes revoking and restarting. */
function switchOver(c: MockCluster, objects: number, bytes: number) {
  const project = c.project!
  c.migration = undefined
  c.op = undefined
  for (const m of c.members) { m.status = 'ready'; m.joined_at = now() }
  c.members[0]!.head = true
  archives.set(project, {
    kind: 'single', status: 'finishing', since: now(), expires_at: new Date(Date.now() + 7 * 24 * 3_600_000).toISOString(), nodes: ['tokyo-1'], members: 0, standbys: 1, polls: 0,
  })
  void objects
  void bytes
}

/** One poll of the archive: the switch finishes, a rollback copies back and switches. */
export function pollArchive(project: string) {
  const a = archives.get(project)
  if (!a) return
  a.polls++
  if (a.status === 'finishing' && a.polls >= 2) { a.status = 'ready'; a.polls = 0; return }
  if (a.status !== 'rolling_back' || !a.rollback || a.rollback.failed) return
  const rb = a.rollback
  if (rb.step === 'copying') {
    rb.pass_objects_copied = 64 * a.polls
    rb.pass_bytes_copied = 5_000_000 * a.polls
    rb.objects_scanned = 192
    rb.bytes_scanned = 15_000_000
    if (a.polls >= 3) { rb.objects_copied = 192; rb.bytes_copied = 15_000_000; rb.pass_objects_copied = rb.pass_bytes_copied = 0; rb.last_pass_objects = 192; rb.last_pass_bytes = 15_000_000; rb.step = 'diffing'; rb.pass = 2; a.polls = 0 }
    return
  }
  if (a.polls >= 2) {
    // The old source serves again; the cluster is the archive now.
    clusters.delete(project)
    archives.set(project, { ...a, kind: 'cluster', members: 3, standbys: 0, nodes: ['hk-1', 'hk-2', 'hk-3'], status: 'finishing', rollback: undefined, since: now(), expires_at: new Date(Date.now() + 7 * 24 * 3_600_000).toISOString(), polls: 0 })
  }
}
