import type { EdgeCacheSettings, EdgeCacheView, ServiceEdgeCache } from '@/lib/edge-cache'
import { nodes, services } from './fixtures'

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>

export function installEdgeCacheMock(on: (method: string, path: string, h: Handler) => void, admin: () => boolean) {
  const json = (status: number, body: unknown) =>
    new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })
  const err = (status: number, code: string, message: string, field?: string) =>
    json(status, { error: { code, message, field } })
  let settings: EdgeCacheSettings = { enabled: true, memory_mb: 256, disk_mb: 2048, max_object_mb: 8 }
  const perService = new Map<string, ServiceEdgeCache>()
  const purges: { service: string; prefix: string }[] = []
  const view = (): EdgeCacheView => ({
    settings,
    nodes: nodes
      .filter((n) => n.ingress && n.edge_cache && n.status === 'online')
      .map((n) => ({ node: n.id, name: n.name, ...n.edge_cache!, enabled: settings.enabled && n.edge_cache!.enabled })),
  })
  on('GET', '/platform/edge-cache', () => (admin() ? json(200, view()) : err(403, 'forbidden', 'platform admin required')))
  on('PUT', '/platform/edge-cache', (_m, b) => {
    if (!admin()) return err(403, 'forbidden', 'platform admin required')
    const v = b as EdgeCacheSettings
    if (v.memory_mb < 16 || v.memory_mb > 65536 || v.disk_mb < 0 || v.max_object_mb < 1 || v.max_object_mb > 256)
      return err(422, 'invalid', 'invalid edge cache limits', 'settings')
    settings = { ...v }
    return json(200, view())
  })
  const svc = (m: RegExpMatchArray) => services.find((s) => s.id === m[2] && s.org_id === m[1])
  on('GET', '/orgs/:org/services/:service/cache', (m) => {
    if (!svc(m)) return err(404, 'not_found', 'service not found')
    return json(200, { settings: perService.get(m[2]!) ?? { off: false }, platform_enabled: settings.enabled })
  })
  on('PUT', '/orgs/:org/services/:service/cache', (m, b) => {
    if (!svc(m)) return err(404, 'not_found', 'service not found')
    perService.set(m[2]!, { off: !!b.off })
    return json(200, { settings: perService.get(m[2]!), platform_enabled: settings.enabled })
  })
  on('POST', '/orgs/:org/services/:service/cache/purge', (m, b) => {
    if (!svc(m)) return err(404, 'not_found', 'service not found')
    const prefix = (b?.prefix as string | undefined) ?? ''
    if (prefix !== '' && (!prefix.startsWith('/') || /[?#]/.test(prefix)))
      return err(422, 'invalid', 'purge prefix must start with /', 'prefix')
    purges.push({ service: m[2]!, prefix })
    // svc_web has two hostnames in the fixtures; other services one.
    return json(202, { accepted: true, hosts: m[2] === 'svc_web' ? 2 : 1 })
  })
}
