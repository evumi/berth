import type { BerthNode, NodeMemory, NodeUsage } from '@/lib/types'

// Deterministic per-node memory: a slow wave on workloads, build bursts, a steady platform.
const PROFILES: Record<string, { workloads: number; builds: number; panel: number; old?: boolean }> = {
  node_tokyo1: { workloads: 6200, builds: 900, panel: 210 },
  node_tokyo2: { workloads: 3100, builds: 0, panel: 0 },
  node_home: { workloads: 9800, builds: 1400, panel: 0, old: true }, // agent 0.4.1: no breakdown
}

export function nodeMemoryAt(n: BerthNode, at: number, j: number): NodeMemory | null {
  const p = PROFILES[n.id]
  if (!p || n.status !== 'online') return null
  const wave = Math.sin(j / 9 + n.id.length) * 0.5 + 0.5
  const workloads = Math.round(p.workloads * (0.86 + 0.12 * wave))
  const buildkit = p.builds ? Math.round(p.builds * (j % 40 > 30 ? 1.6 : 0.35)) : 0
  const ingress = n.ingress ? 46 + (j % 5) : 0
  const m: NodeMemory = {
    at: new Date(at).toISOString(),
    detailed: !p.old,
    total_mb: p.old ? 0 : n.memory_mb,
    used_mb: 0,
    workloads_mb: p.old ? 0 : workloads,
    buildkit_mb: p.old ? 0 : buildkit,
    ingress_mb: p.old ? 0 : ingress,
    proxies_mb: p.old ? 0 : 18,
    registry_mb: p.old ? 0 : p.panel ? 34 : 0,
    agent_mb: p.old ? 0 : 58,
    panel_mb: p.panel ? p.panel + (j % 7) * 3 : 0,
    headscale_mb: p.panel ? 31 : null, // the mesh runs next to the panel
    other_mb: 0,
  }
  const system = Math.round(n.memory_mb * 0.07)
  m.used_mb = workloads + buildkit + ingress + 18 + (p.panel ? 34 : 0) + (m.headscale_mb ?? 0) + 58 + m.panel_mb + system
  m.other_mb = p.old ? m.used_mb - m.panel_mb : system
  return m
}

export function nodeMemorySeries(n: BerthNode, since: number): NodeMemory[] {
  const now = Math.floor(Date.now() / 60e3) * 60e3
  const span = now - since
  const step = Math.max(60e3, Math.round(span / 120 / 60e3) * 60e3)
  const out: NodeMemory[] = []
  for (let at = now - Math.floor(span / step) * step, j = 0; at <= now; at += step, j++) {
    const m = nodeMemoryAt(n, at, Math.round(at / step))
    if (m) out.push(m)
  }
  return out
}

// Live CPU and disk per node (GET /nodes `usage`): tokyo-1 busy, tokyo-2 calm, home-nas near a
// full disk, so every threshold colour shows.
const USAGE: Record<string, { cpu: number; diskTotal: number; diskUsed: number }> = {
  node_tokyo1: { cpu: 0.62, diskTotal: 160_000, diskUsed: 0.58 },
  node_tokyo2: { cpu: 0.18, diskTotal: 80_000, diskUsed: 0.34 },
  node_home: { cpu: 0.78, diskTotal: 1_900_000, diskUsed: 0.93 },
}

/** A heartbeat every 15 s whose CPU wobbles, so the page's rolling trend has something to draw. */
export function nodeUsageAt(n: BerthNode, now: number): NodeUsage | null {
  const p = USAGE[n.id]
  if (!p || n.status !== 'online') return null
  const beat = Math.floor(now / 15e3)
  const wobble = Math.sin(beat / 2 + n.id.length) * 0.12 + Math.sin(beat * 1.7) * 0.05
  const cpu = Math.min(0.99, Math.max(0.02, p.cpu + wobble))
  const used = p.diskUsed + (beat % 40) * 0.0004
  return {
    at: new Date(beat * 15e3).toISOString(),
    cpu_used_milli: Math.round(n.cpu_milli * cpu),
    disk_total_mb: p.diskTotal,
    disk_free_mb: Math.round(p.diskTotal * (1 - used)),
  }
}
