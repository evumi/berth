import type { EdgeOverview, EdgeOverviewNode } from '@/lib/edge-overview'
import { nodes } from './fixtures'

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>

// GET /platform/edge/overview (docs/EDGE-OVERVIEW.md) from the node fixtures: tokyo-1 is a
// current agent with everything reported, singapore-1 is offline, and osaka-1 (only here) is
// a connected older agent that reports none of the newer fields, so the page shows "unknown".
export function installEdgeOverviewMock(on: (method: string, path: string, h: Handler) => void, admin: () => boolean) {
  const json = (status: number, body: unknown) =>
    new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })
  const err = (status: number, code: string, message: string) => json(status, { error: { code, message } })
  const settings = { enabled: true, memory_mb: 256, disk_mb: 2048, max_object_mb: 8 }
  const view = (): EdgeOverview => {
    const rows: EdgeOverviewNode[] = nodes
      .filter((n) => n.ingress)
      .map((n) => {
        const online = n.status === 'online'
        return {
          node: n.id,
          name: n.name,
          version: n.version,
          connected: online,
          ingress: true,
          edge: online ? { running: true, port: 8090 } : null,
          control: online ? (n.control ?? null) : null,
          http3: online ? 'on' : 'unknown',
          compression: online ? 'on' : 'unknown',
          cache: online ? (n.edge_cache ?? null) : null,
          waf: online
            ? { state: 'running', version: n.version, blocked: 1312, blocked_24h: 37, profiles: 4, dropped_profiles: 0 }
            : { state: 'offline', version: '', blocked: 0, blocked_24h: null, profiles: null, dropped_profiles: 0 },
          geo: online
            ? { state: 'ready', version: 'dbip-country-lite-2026-11', revision: 'r7', bytes: 4_194_304, loaded_at: new Date(Date.now() - 26 * 3600e3).toISOString(), age_seconds: 26 * 3600 }
            : { state: 'offline', version: '', revision: '', bytes: 0, loaded_at: null, age_seconds: null },
          http: online ? { requests_per_second: 12.4, at: new Date().toISOString() } : null,
        }
      })
    rows.push({
      node: 'node_osaka1',
      name: 'osaka-1',
      version: '0.3.9',
      connected: true,
      ingress: true,
      edge: { running: false, port: 8090, error: 'port busy' },
      control: { path: 'public', remote_addr: '198.51.100.31:50122' },
      http3: 'unknown',
      compression: 'on',
      cache: null,
      waf: { state: 'running', version: '0.3.9', blocked: 5, blocked_24h: null, profiles: null, dropped_profiles: 0 },
      geo: { state: 'ready', version: 'dbip-country-lite-2026-11', revision: 'r7', bytes: 4_194_304, loaded_at: null, age_seconds: null },
      http: null,
    })
    const reporting = rows.filter((r) => r.cache)
    return {
      totals: { ingress: rows.length, activating: 0, failed: 0, connected: rows.filter((r) => r.connected).length },
      cache: {
        settings,
        nodes: reporting.length,
        entries: reporting.reduce((a, r) => a + r.cache!.entries, 0),
        memory_bytes: reporting.reduce((a, r) => a + r.cache!.memory_bytes, 0),
        disk_bytes: reporting.reduce((a, r) => a + r.cache!.disk_bytes, 0),
        memory_limit_bytes: settings.memory_mb * 1048576 * reporting.length,
        disk_limit_bytes: settings.disk_mb * 1048576 * reporting.length,
      },
      waf: { enabled: true },
      geo: { enabled: true, state: 'active', database_version: 'dbip-country-lite-2026-11' },
      nodes: rows,
    }
  }
  on('GET', '/platform/edge/overview', () => (admin() ? json(200, view()) : err(403, 'forbidden', 'platform admin required')))
}
