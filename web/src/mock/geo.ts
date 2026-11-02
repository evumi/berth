import type { GeoSettings, GeoView, ServiceGeo } from '@/lib/geo'
import { nodes, services } from './fixtures'
type Handler = (
  m: RegExpMatchArray,
  body: any,
  url: URL,
) => Response | Promise<Response>
export function installGeoMock(
  on: (method: string, path: string, h: Handler) => void,
) {
  const json = (body: unknown) =>
    new Response(JSON.stringify(body), {
      headers: { 'Content-Type': 'application/json' },
    })
  let settings: GeoSettings = { enabled: false, default_node: '', rules: [] },
    since = 0
  const policies = new Map<string, ServiceGeo>()
  const view = (): GeoView => {
    const preparing = settings.enabled && Date.now() - since < 1500
    return {
      settings,
      state: settings.enabled
        ? preparing
          ? 'preparing'
          : 'active'
        : 'disabled',
      database_version: 'dbip-country-lite-2026-11',
      nodes: nodes
        .filter((n) => n.ingress)
        .map((n) => ({
          node: n.id,
          name: n.name,
          region: n.region ?? '',
          state: settings.enabled
            ? preparing
              ? 'downloading'
              : 'ready'
            : 'disabled',
          version: settings.enabled ? 'dbip-country-lite-2026-11' : '',
          bytes: settings.enabled && !preparing ? 8515063 : 0,
        })),
    }
  }
  on('GET', '/platform/geo', () => json(view()))
  on('PUT', '/platform/geo', (_m, b) => {
    settings = b
    since = Date.now()
    return json(view())
  })
  on('GET', '/orgs/:org/services/:service/geo', (m) => {
    if (!services.some((s) => s.id === m[2] && s.org_id === m[1]))
      return new Response('', { status: 404 })
    return json({
      settings: policies.get(m[2]!) ?? { production: false, previews: false },
      platform_state: view().state,
    })
  })
  on('PUT', '/orgs/:org/services/:service/geo', (m, b) => {
    policies.set(m[2]!, b)
    return json({ settings: b, platform_state: view().state })
  })
}
