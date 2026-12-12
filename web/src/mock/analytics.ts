import * as F from './fixtures'
import { calendarDate, hourBuckets, shiftDate } from '../lib/analytics-client'

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
type Hooks = {
  on: (method: string, pattern: string, handler: Handler) => void
  json: (status: number, body: unknown) => Response
  err: (status: number, code: string, message: string) => Response
  flag: (name: string, fallback: string) => string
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

// The analytics capability per project and the services it tracks; prj_shop tracks web.
const enabled = new Set(['prj_shop'])
const tracked = new Set(['svc_web'])

export const analyticsEnabled = (project: string) => enabled.has(project)

/** Like the panel: turning analytics off while a service is tracked is refused. */
export function setAnalytics(project: string, on: boolean): 'analytics_in_use' | undefined {
  if (!on && F.services.some((s) => s.project_id === project && tracked.has(s.id))) return 'analytics_in_use'
  if (on) enabled.add(project)
  else enabled.delete(project)
}

// Each tracked service has its own site and binding: web starts bound, others pick their own-domain site.
type Per = { site: { id: string; domain: string; timezone: string }; bound: boolean; collection: { mode: string; state: string; problem: null } }
const perService = new Map<string, Per>()
const per = (service: string): Per => {
  let s = perService.get(service)
  if (!s) {
    const slug = F.services.find((x) => x.id === service)?.slug ?? service
    const web = service === 'svc_web'
    // Binding never starts collection; the user opts in to Edge injection or adds the script.
    s = { site: { id: web ? 'site_mock' : `site_${slug}`, domain: web ? 'shop.example.com' : `${slug}.shop.example.com`, timezone: 'UTC' }, bound: web, collection: { mode: 'off', state: 'idle', problem: null } }
    perService.set(service, s)
  }
  return s
}
const dataStatus = (s: Per) => (s.collection.mode === 'off' ? 'empty' : 'receiving')
// ?analytics=reauth: the Evumi connection expired or was revoked; connecting again clears it.
let reauth = false
const state = (s: Per) => reauth ? { ...ready(s), status: 'reauth_required', connection: { ...ready(s).connection, status: 'reauth_required' } } : ready(s)
const ready = (s: Per) => ({
  contract: 1, status: s.bound ? 'ready' : 'needs_site', dataDomain: s.site.domain,
  providers: [{ id: 'provider_mock', name: 'Evumi', url: 'https://analytics.example.com', kind: 'managed', trusted: true, recommended: true }],
  connection: { id: 'connection_mock', providerId: 'provider_mock', team: { id: 'team_mock', name: 'Harbor' }, scopes: ['reports:read'], status: 'active' },
  binding: s.bound ? { site: s.site } : null, sites: [{ ...s.site, match: 'exact', dataStatus: dataStatus(s) }],
  capabilities: { customProvider: false, manage: true, enableCollection: true },
  collection: s.collection, problem: null,
})

// Mirrors core.Service.IsWeb: a public, port-serving app that is not a database or worker (the web client has no platform field).
const isWeb = (s: (typeof F.services)[number]) =>
  s.source.type !== 'database' && s.source.type !== 'worker' && (s.port > 0 || s.kind === 'static') && s.public

export function artifactEvumi(service: string) {
  const site = per(service)
  return { tracked: tracked.has(service), bound: site.bound, collecting: site.collection.mode !== 'off' }
}

export function installAnalyticsMock({ on, json, err, flag }: Hooks) {
  reauth = flag('analytics', 'default') === 'reauth'
  const project = (m: RegExpMatchArray) => F.projects.find((p) => p.org_id === m[1] && p.id === m[2])
  const pbase = '/orgs/:org/projects/:project/analytics'
  const inProject = (p: string) => F.services.filter((s) => s.project_id === p && isWeb(s))
  on('GET', pbase + '/services', (m) => {
    const p = project(m)
    if (!p) return err(404, 'not_found', 'Project not found')
    const items = !enabled.has(p.id) ? [] : inProject(p.id).filter((s) => tracked.has(s.id)).map((s) => {
      const st = per(s.id)
      return {
        service_id: s.id, service_name: s.name, data_domain: st.site.domain,
        site_id: st.bound ? st.site.id : '', site_domain: st.bound ? st.site.domain : '',
        connection_status: 'active', data_status: st.bound ? dataStatus(st) : '',
      }
    })
    return json(200, { items })
  })
  on('GET', pbase + '/candidates', (m) => {
    const p = project(m)
    if (!p) return err(404, 'not_found', 'Project not found')
    const items = !enabled.has(p.id) ? [] : inProject(p.id).filter((s) => !tracked.has(s.id)).map((s) => ({ service_id: s.id, service_name: s.name }))
    return json(200, { items })
  })
  on('POST', pbase + '/services', (m, body) => {
    const p = project(m)
    const s = p && enabled.has(p.id) && inProject(p.id).find((x) => x.id === body?.service_id)
    if (!s) return err(404, 'not_found', 'Service not found')
    tracked.add(s.id)
    return new Response(null, { status: 204 })
  })
  on('DELETE', pbase + '/services/:service', (m) => {
    const p = project(m)
    const s = p && inProject(p.id).find((x) => x.id === m[3] && tracked.has(x.id))
    if (!s) return err(404, 'not_found', 'Service not found')
    tracked.delete(s.id)
    return new Response(null, { status: 204 })
  })

  const base = '/orgs/:org/services/:service/analytics'
  const register = (method: string, suffix: string, handler: (s: Per, match: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>) =>
    on(method, base + suffix, (match, body, url) => {
      const service = F.services.find((item) => item.id === match[2] && item.org_id === match[1])
      // An untracked service has no analytics at all, as in the panel.
      if (!service || !tracked.has(service.id) || !enabled.has(service.project_id)) return err(404, 'not_found', 'Service not found')
      return handler(per(service.id), match, body, url)
    })
  register('GET', '', (s) => json(200, state(s)))
  // The real panel answers with Evumi's consent page; the mock comes straight back, connected.
  register('POST', '/connect', (_s, _match, body) => {
    reauth = false
    if (typeof sessionStorage !== 'undefined') sessionStorage.setItem('berth_mock_analytics', 'default')
    return json(200, { authorizeUrl: typeof body?.returnTo === 'string' ? body.returnTo.split('?')[0] : '/' })
  })
  register('DELETE', '', (s) => { s.bound = false; s.collection = { mode: 'off', state: 'idle', problem: null }; return json(200, state(s)) })
  register('POST', '/bind', (s, _match, body) => {
    if (body?.siteId !== s.site.id) return err(404, 'not_found', 'Site not found')
    s.bound = true
    return json(200, state(s))
  })
  register('POST', '/collection', (s, _match, body) => {
    if (typeof body?.enabled !== 'boolean') return err(400, 'invalid', 'enabled is required')
    s.collection = body.enabled ? { mode: 'host', state: 'active', problem: null } : { mode: 'off', state: 'idle', problem: null }
    return json(200, state(s))
  })
  register('GET', '/site', (s) => json(200, { ...s.site, goals: [], features: {} }))
  register('POST', '/reports/overview', (s, _match, body) => {
    const end = Number.isFinite(body?.end) ? body.end : Date.now()
    const start = Number.isFinite(body?.start) && body.start < end ? body.start : end - 7 * 86400_000
    // Mirrors Evumi's Report API v1: interval defaults to day (or month >366d) unless explicitly requested.
    const interval = body?.interval ?? (end - start > 366 * 86400_000 ? 'month' : 'day')
    const tz = s.site.timezone || 'UTC'
    const counts = [92, 96, 102, 110, 105, 99, 113, 120, 116, 124, 129, 118, 112, 125, 135, 143, 137, 130, 145, 151, 146, 140, 155, 162, 150, 158, 168, 160, 154, 165]
    let dates: string[]
    if (interval === 'hour') {
      dates = hourBuckets(start, end, tz, 120).map(String)
    } else if (interval === 'minute') {
      dates = []
      for (let at = Math.floor(start / 60_000) * 60_000; at < end && dates.length < 120; at += 60_000) {
        dates.push(String(at))
      }
    } else {
      dates = []
      let cur = calendarDate(start, tz)
      let last = calendarDate(end - 1, tz)
      if (interval === 'month') {
        cur = `${cur.slice(0, 7)}-01`
        last = `${last.slice(0, 7)}-01`
      }
      while (cur <= last && dates.length < 120) {
        dates.push(cur)
        if (interval === 'month') {
          const [y, m] = cur.split('-').map(Number)
          cur = new Date(Date.UTC(y!, m!, 1)).toISOString().slice(0, 10)
        } else {
          cur = shiftDate(cur, 1)
        }
      }
    }
    const series = dates.map((date, index) => {
      const visitors = counts[index % counts.length]!
      return { date, visitors, visits: visitors + 24, pageviews: visitors * 2, viewsPerVisit: 1.8, bounceRate: 36, visitDuration: 125 }
    })
    return json(200, { visitors: 3820, visits: 4310, pageviews: 7640, events: 8300, bounceRate: 36, visitDuration: 125, rawOnly: true, series, firstEvent: end - 365 * 86400_000, watermark: end })
  })
  register('POST', '/reports/breakdown/:dimension', (_s, match) => {
    const dimension = match[3]!
    const data = dimensions[dimension]
    if (!data) return err(404, 'not_found', 'Report not found')
    return json(200, { dimension, rows: data.map(([name, visitors]) => ({ name, visitors, pageviews: visitors * 2, events: visitors * 2 + 20 })), totalVisitors: 3820, hasMore: false })
  })
}
