import * as F from './fixtures'

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
type Hooks = {
  on: (method: string, pattern: string, handler: Handler) => void
  json: (status: number, body: unknown) => Response
  err: (status: number, code: string, message: string) => Response
}

const dimensions: Record<string, [string, number][]> = {
  page: [['/', 1820], ['/products', 940], ['/pricing', 618], ['/about', 331]],
  entry_page: [['/', 1490], ['/products', 820], ['/pricing', 510], ['/about', 270]],
  exit_page: [['/', 980], ['/products', 760], ['/pricing', 630], ['/about', 250]],
  channel: [['Organic Search', 1430], ['Direct', 1120], ['Social', 714], ['Referral', 445]],
  source: [['Direct / None', 1120], ['google.com', 890], ['bing.com', 340], ['example.com', 220]],
  country: [['United States', 1280], ['Japan', 820], ['Germany', 495], ['United Kingdom', 392]],
  browser: [['Chrome', 2030], ['Safari', 1010], ['Firefox', 502], ['Edge', 290]],
}

export function installAnalyticsMock({ on, json, err }: Hooks) {
  const base = '/orgs/:org/services/:service/analytics'
  const register = (method: string, suffix: string, handler: Handler) => on(method, base + suffix, (match, body, url) => {
    const service = F.services.find((item) => item.id === match[2] && item.org_id === match[1])
    if (!service) return err(404, 'not_found', 'Service not found')
    return handler(match, body, url)
  })
  const site = { id: 'site_mock', domain: 'shop.example.com', timezone: 'UTC' }
  // Binding never starts collection; the user opts in to Edge injection or adds the script.
  let collection = { mode: 'off', state: 'idle', problem: null }
  let bound = true
  const state = () => ({
    contract: 1, status: bound ? 'ready' : 'needs_site', dataDomain: site.domain,
    providers: [{ id: 'provider_mock', name: 'Evumi', url: 'https://analytics.example.com', kind: 'managed', trusted: true, recommended: true }],
    connection: { id: 'connection_mock', providerId: 'provider_mock', team: { id: 'team_mock', name: 'Harbor' }, scopes: ['reports:read'], status: 'active' },
    binding: bound ? { site } : null, sites: [{ ...site, match: 'exact', dataStatus: 'empty' }],
    discovery: { status: 'receiving', candidates: [], checkedAt: null },
    capabilities: { customProvider: false, manage: true, discover: false, enableCollection: true },
    collection, problem: null,
  })
  register('GET', '', () => json(200, state()))
  register('DELETE', '', () => { bound = false; collection = { mode: 'off', state: 'idle', problem: null }; return json(200, state()) })
  register('POST', '/bind', () => { bound = true; return json(200, state()) })
  register('POST', '/collection', (_match, body) => {
    if (typeof body?.enabled !== 'boolean') return err(400, 'invalid', 'enabled is required')
    collection = body.enabled ? { mode: 'host', state: 'active', problem: null } : { mode: 'off', state: 'idle', problem: null }
    return json(200, state())
  })
  register('GET', '/site', () => json(200, { ...site, goals: [], features: {} }))
  register('POST', '/reports/overview', (_match, body) => {
    const end = Number.isFinite(body?.end) ? body.end : Date.now()
    const start = Number.isFinite(body?.start) && body.start < end ? body.start : end - 7 * 86400_000
    const count = Math.min(30, Math.max(2, Math.ceil((end - start) / 86400_000)))
    const series = Array.from({ length: count }, (_, index) => {
      const visitors = [92, 96, 102, 110, 105, 99, 113, 120, 116, 124, 129, 118, 112, 125, 135, 143, 137, 130, 145, 151, 146, 140, 155, 162, 150, 158, 168, 160, 154, 165][index]!
      return { date: new Date(start + (end - start) * index / count).toISOString(), visitors, visits: visitors + 24, pageviews: visitors * 2, viewsPerVisit: 1.8, bounceRate: 36, visitDuration: 125 }
    })
    return json(200, { visitors: 3820, visits: 4310, pageviews: 7640, events: 8300, bounceRate: 36, visitDuration: 125, rawOnly: true, series, firstEvent: end - 365 * 86400_000, watermark: end })
  })
  register('POST', '/reports/breakdown/:dimension', (match) => {
    const dimension = match[3]!
    const data = dimensions[dimension]
    if (!data) return err(404, 'not_found', 'Report not found')
    return json(200, { dimension, rows: data.map(([name, visitors]) => ({ name, visitors, pageviews: visitors * 2, events: visitors * 2 + 20 })), totalVisitors: 3820, hasMore: false })
  })
}
