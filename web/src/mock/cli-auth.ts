import type { CliAuthRequest, CliClientInfo, CliGrant, CliHighRiskTtl, CliScope } from '@/lib/types'
import * as F from './fixtures'

// CLI sign-in (/cli/authorize). Seeded requests, single-use like the panel's:
//   /cli/authorize?code=BCDF-GHJK     device flow (or type the code on /cli/authorize)
//   /cli/authorize?request=req_browser browser flow; approving "returns to the CLI" (the account page here)
//   /cli/authorize?request=req_mcp     an MCP client that registered itself (unverified)
//   /cli/authorize?request=req_cimd    an MCP client named by its metadata document URL
//   code ZZZZ-ZZZZ answers 429; any other code 404. Step-up takes the mock login password.
type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
const CATALOG: CliScope[] = (
  [
    ['account:read', 'dr'], ['org:read', 'dr'], ['org:admin', ''], ['projects:read', 'dr'], ['projects:write', 'd'],
    ['projects:delete', ''], ['services:read', 'dr'], ['services:write', 'd'], ['deploy', 'd'], ['deploy:approve', ''], ['logs:read', 'dr'],
    ['previews:access', 'dr'], ['variables:read', 'dr'], ['variables:write', 'd'], ['capabilities:read', 'dr'],
    ['capabilities:write', ''], ['capabilities:reset', ''], ['api_tokens:write', ''], ['secrets:reveal', 'h'],
    ['databases:read', 'h'], ['databases:query', 'hs'], ['terminal', 'hs'], ['platform:admin', 'hp'],
  ] as const
).map(([name, f]) => ({
  name, default: f.includes('d'), read_only: f.includes('r'), high_risk: f.includes('h'), step_up: f.includes('s'), platform_admin: f.includes('p'),
}))
const TTLS = { '1h': 3_600_000, '24h': 86_400_000, '168h': 604_800_000 } as const

// Third-party clients follow internal/panel/oauth/scopes.go: no terminal or platform:admin,
// every high-risk scope needs the password, at most a day of high-risk access.
const MCP_DEFAULTS = new Set(['projects:write', 'services:write', 'deploy', 'variables:write'])
const MCP_CATALOG: CliScope[] = CATALOG.filter((s) => s.name !== 'terminal' && !s.platform_admin)
  .map((s) => ({ ...s, step_up: s.step_up || s.high_risk, default: s.read_only || MCP_DEFAULTS.has(s.name) }))
const CLIENTS: Record<string, CliClientInfo> = {
  'berth-cli': { id: 'berth-cli', name: 'Berth CLI', kind: 'cli', verified: true },
  bdc_q2m7RkV1xYc9: { id: 'bdc_q2m7RkV1xYc9', name: 'Claude Code', kind: 'registered', verified: false },
  'https://agent.example.com/oauth/client.json': {
    id: 'https://agent.example.com/oauth/client.json', name: 'Example Agent', kind: 'metadata', verified: true, host: 'agent.example.com', uri: 'https://agent.example.com',
  },
}
const clientOf = (id: string) => CLIENTS[id] ?? { id, name: id, kind: 'registered' as const, verified: false }
const thirdParty = (id: string) => clientOf(id).kind !== 'cli'

export function installCliAuthMock(on: (method: string, path: string, handler: Handler) => void, admin: boolean, me: string) {
  const json = (status: number, body: unknown, headers: Record<string, string> = {}) =>
    new Response(body === undefined ? null : JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json', ...headers } })
  const err = (status: number, code: string, message: string, field?: string) => json(status, { error: { code, message, field } })
  const at = (ms: number) => new Date(Date.now() + ms).toISOString()
  const origin = { ip: '203.0.113.24', user_agent: 'berth/0.4.0 (darwin; arm64) go1.26', device_name: 'lin-mbp' }
  const pending: CliAuthRequest[] = [
    { id: 'req_device', kind: 'device', client_id: 'berth-cli', scopes: ['account:read', 'projects:write', 'deploy', 'logs:read'], user_code: 'BCDF-GHJK', origin, created_at: at(-12_000), expires_at: at(588_000) },
    { id: 'req_browser', kind: 'browser', client_id: 'berth-cli', scopes: ['account:read', 'api_tokens:write', 'terminal'], origin, created_at: at(-3_000), expires_at: at(597_000) },
    {
      id: 'req_mcp', kind: 'browser', client_id: 'bdc_q2m7RkV1xYc9', resource: `${location.origin}/mcp`, redirect_uri: 'http://127.0.0.1:33418/callback',
      scopes: ['account:read', 'projects:read', 'deploy', 'logs:read', 'secrets:reveal'], origin: { ...origin, user_agent: 'node', device_name: '' }, created_at: at(-2_000), expires_at: at(598_000),
    },
    {
      id: 'req_cimd', kind: 'browser', client_id: 'https://agent.example.com/oauth/client.json', resource: `${location.origin}/mcp`, redirect_uri: 'https://agent.example.com/oauth/callback',
      scopes: ['account:read', 'projects:read', 'logs:read'], origin: { ...origin, user_agent: 'ExampleAgent/2.1', device_name: '' }, created_at: at(-2_000), expires_at: at(598_000),
    },
  ]
  const grants: CliGrant[] = [
    { id: 'grt_ci', client_id: 'berth-cli', client_name: 'Berth CLI', client_kind: 'cli', client_verified: true, resource: '', device_name: 'ci-runner-02', scopes: ['account:read', 'org:read', 'projects:read', 'deploy', 'logs:read'], org_ids: ['org_harbor'], high_risk_expires_at: null, created_at: at(-86_400_000 * 12), last_used_at: at(-3_600_000) },
    { id: 'grt_agent', client_id: 'bdc_7HcP0aWnLq3s', client_name: 'Cursor', client_kind: 'registered', client_verified: false, resource: 'mcp', device_name: 'Cursor', scopes: ['account:read', 'org:read', 'projects:read', 'services:read', 'deploy', 'logs:read'], org_ids: ['org_harbor'], high_risk_expires_at: null, created_at: at(-86_400_000 * 2), last_used_at: at(-600_000) },
    { id: 'grt_desk', client_id: 'berth-cli', client_name: 'Berth CLI', client_kind: 'cli', client_verified: true, resource: '', device_name: 'lin-desktop', scopes: ['account:read', 'org:read', 'projects:read', 'projects:write', 'services:read', 'services:write', 'deploy', 'logs:read', 'terminal'], org_ids: ['org_harbor', 'org_side'], high_risk_expires_at: at(86_400_000 * 2), created_at: at(-86_400_000 * 5), last_used_at: null },
  ]
  const myOrgs = () =>
    F.memberships.filter((m) => m.user_id === me).map((m) => {
      const o = F.orgs.find((x) => x.id === m.org_id)!
      return { id: o.id, slug: o.slug, name: o.name, role: m.role }
    })
  const catalogFor = (clientID: string) => (thirdParty(clientID) ? MCP_CATALOG : CATALOG)
  const ttlsFor = (clientID: string): CliHighRiskTtl[] => (thirdParty(clientID) ? ['1h', '24h'] : ['1h', '24h', '168h'])
  const view = (r: CliAuthRequest) => {
    const client = clientOf(r.client_id)
    return json(200, {
      request: r, client_name: client.name, client, ...(r.redirect_uri ? { redirect_host: new URL(r.redirect_uri).host } : {}),
      scopes: catalogFor(r.client_id), high_risk_ttls: ttlsFor(r.client_id), platform_admin: admin, orgs: myOrgs(),
    })
  }
  const find = (id: string) => pending.find((r) => r.id === id && Date.parse(r.expires_at) > Date.now())
  const gone = () => err(404, 'not_found', 'sign-in request not found')
  const take = (id: string) => pending.splice(pending.findIndex((r) => r.id === id), 1)[0]!

  on('GET', '/oauth/device', (_m, _b, url) => {
    const code = (url.searchParams.get('user_code') ?? '').toUpperCase().replace(/[-\s]/g, '')
    if (code === 'ZZZZZZZZ') return err(429, 'rate_limited', 'too many code lookups; try again in a few minutes')
    const r = pending.find((p) => p.user_code?.replace('-', '') === code)
    return r && find(r.id) ? view(r) : err(404, 'not_found', 'code not found')
  })
  on('GET', '/oauth/requests/:id', (m) => {
    const r = find(m[1]!)
    return r ? view(r) : gone()
  })
  on('POST', '/oauth/requests/:id/approve', (m, b) => {
    const r = find(m[1]!)
    if (!r) return gone()
    const scopes: string[] = b?.scopes ?? []
    const orgIds: string[] = b?.orgs ?? []
    const catalog = catalogFor(r.client_id)
    if (scopes.some((s) => !catalog.some((c) => c.name === s))) return err(422, 'invalid', 'this client cannot be granted one of the chosen scopes', 'scopes')
    if (!scopes.length) return err(422, 'invalid', 'choose at least one permission', 'scopes')
    if (!orgIds.length) return err(422, 'invalid', 'choose at least one organization', 'orgs')
    if (orgIds.some((id) => !myOrgs().some((o) => o.id === id))) return err(422, 'invalid', 'you are not a member of one of the chosen organizations', 'orgs')
    const chosen = catalog.filter((c) => scopes.includes(c.name))
    if (chosen.some((c) => c.platform_admin) && !admin) return err(403, 'forbidden', 'only platform admins can grant platform:admin')
    const ttl = (b?.high_risk_ttl ?? '168h') as keyof typeof TTLS
    if (!ttlsFor(r.client_id).includes(ttl)) return err(422, 'invalid', `must be ${ttlsFor(r.client_id).join(', ')}`, 'high_risk_ttl')
    if (chosen.some((c) => c.step_up)) {
      if (!b?.password) return err(422, 'invalid', 'enter your password to grant these high-risk permissions', 'password')
      if (b.password !== 'berth1234' && b.password !== 'password') return err(422, 'invalid', 'wrong password', 'password')
    }
    take(r.id)
    const client = clientOf(r.client_id)
    const g: CliGrant = {
      id: `grt_${crypto.randomUUID().slice(0, 8)}`, client_id: r.client_id, client_name: client.name, client_kind: client.kind, client_verified: client.verified,
      resource: thirdParty(r.client_id) ? 'mcp' : '', device_name: thirdParty(r.client_id) ? client.name : b?.device_name || r.origin.device_name, scopes: chosen.map((c) => c.name), org_ids: orgIds,
      high_risk_expires_at: chosen.some((c) => c.high_risk) ? at(TTLS[ttl]) : null, created_at: at(0), last_used_at: null,
    }
    grants.unshift(g)
    return json(200, { grant: g, redirect: r.kind === 'browser' ? `/o/${orgIds[0]}/account?tab=access` : '' })
  })
  on('POST', '/oauth/requests/:id/deny', (m) => {
    const r = find(m[1]!)
    if (!r) return gone()
    take(r.id)
    return json(200, { redirect: '' })
  })
  on('GET', '/oauth/grants', () => json(200, { items: grants }))
  on('DELETE', '/oauth/grants/:id', (m) => {
    const i = grants.findIndex((g) => g.id === m[1])
    if (i < 0) return err(404, 'not_found', 'grant not found')
    grants.splice(i, 1)
    return json(204, undefined)
  })
}
