import type { GeoSettings, GeoView, ServiceGeo } from '@/lib/geo'
import { nodes, services } from './fixtures'
type Handler = (
  m: RegExpMatchArray,
  body: any,
  url: URL,
) => Response | Promise<Response>
export function installGeoMock(
  on: (method: string, path: string, h: Handler) => void,
  flag: (name: string, fallback: string) => string = () => 'ok',
) {
  const json = (body: unknown) =>
    new Response(JSON.stringify(body), {
      headers: { 'Content-Type': 'application/json' },
    })
  let settings: GeoSettings = { enabled: false, default_node: '', rules: [], city: false },
    since = 0
  const policies = new Map<string, ServiceGeo>()
  // ?geo=failed → the first ingress node's download/verify fails; ?geo=agent_too_old → it
  // cannot apply geo routing at all; ?geo=error → routes are not yet confirmed fleet-wide.
  const failMode = flag('geo', 'ok')
  const view = (): GeoView => {
    // Nodes load a database for geographic routing or for the city headers.
    const wantsDatabase = settings.enabled || settings.city
    const preparing = settings.enabled && Date.now() - since < 1500
    const loading = wantsDatabase && Date.now() - since < 1500
    const broken = settings.enabled && !preparing && (failMode === 'failed' || failMode === 'agent_too_old')
    const ingress = nodes.filter((n) => n.ingress)
    return {
      settings,
      state: settings.enabled ? (preparing ? 'preparing' : broken ? 'failed' : 'active') : 'disabled',
      database_version: 'dbip-country-lite-2026-11',
      error:
        settings.enabled && !preparing && failMode === 'error'
          ? 'Some ingress nodes have not confirmed the routing configuration'
          : undefined,
      nodes: ingress.map((n, i) => {
        const nodeBroken = broken && i === 0
        return {
          node: n.id,
          name: n.name,
          region: n.region ?? '',
          state: nodeBroken
            ? failMode
            : wantsDatabase
              ? loading
                ? 'downloading'
                : 'ready'
              : 'disabled',
          version: wantsDatabase ? 'dbip-country-lite-2026-11' : '',
          // City Lite is about 130 MB unpacked; the country database about 8 MB.
          bytes: wantsDatabase && !loading && !nodeBroken ? (settings.city ? 136314880 : 8515063) : 0,
          database: wantsDatabase && !loading && !nodeBroken ? (settings.city ? 'dbip-city-lite-2026-12' : 'dbip-country-lite-2026-12') : undefined,
          city: wantsDatabase && !loading && !nodeBroken ? settings.city : undefined,
          error:
            nodeBroken && failMode === 'failed'
              ? 'Agent could not apply GeoIP settings; check its version, connectivity and data directory permissions'
              : undefined,
        }
      }),
    }
  }
  on('GET', '/platform/geo', () => json(view()))
  on('PUT', '/platform/geo', (_m, b) => {
    // Like the server: an empty default node is auto-picked (the control node), any node
    // sent is explicit; default_node_auto is server-owned.
    const auto = !b.default_node
    settings = {
      ...b,
      city: b.city === true,
      default_node: auto && b.enabled ? (nodes.find((n) => n.ingress)?.id ?? '') : b.default_node,
      default_node_auto: auto,
    }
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
