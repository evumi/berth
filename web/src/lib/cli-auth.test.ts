import { describe, expect, it } from 'vitest'
import {
  agentSnippet,
  approvalBody,
  cliAuthorizeSearch,
  defaultOrgs,
  defaultScopes,
  defaultTtl,
  groupScopes,
  heldScopes,
  highRiskState,
  isMcpGrant,
  isThirdParty,
  mcpUrl,
  normalizeUserCode,
  presetOf,
  quickConsent,
  readOnlyScopes,
  selectionState,
  skippedExtras,
  skippedHighRisk,
  userCodeComplete,
  visibleScopes,
  type Selection,
} from './cli-auth'
import type { CliAuthView, CliScope } from './types'

const sc = (name: string, f: Partial<CliScope> = {}): CliScope => ({
  name, high_risk: false, step_up: false, platform_admin: false, default: false, read_only: false, ...f,
})

const view = (over: Partial<CliAuthView> = {}, requested: string[] = []): CliAuthView => ({
  request: {
    id: 'req_1', kind: 'device', client_id: 'berth-cli', scopes: requested, user_code: 'BCDF-GHJK',
    origin: { ip: '203.0.113.24', user_agent: 'berth/0.4.0 (darwin)', device_name: 'mbp' },
    created_at: '2026-10-30T00:00:00Z', expires_at: '2026-10-30T00:10:00Z',
  },
  client_name: 'Berth CLI',
  client: { id: 'berth-cli', name: 'Berth CLI', kind: 'cli', verified: true },
  scopes: [
    sc('account:read', { default: true, read_only: true }),
    sc('org:admin'),
    sc('projects:read', { default: true, read_only: true }),
    sc('projects:write', { default: true }),
    sc('deploy', { default: true }),
    sc('api_tokens:write'),
    sc('secrets:reveal', { high_risk: true }),
    sc('terminal', { high_risk: true, step_up: true }),
    sc('platform:admin', { high_risk: true, platform_admin: true }),
  ],
  high_risk_ttls: ['1h', '24h', '168h'],
  platform_admin: false,
  orgs: [{ id: 'org_a', slug: 'aaaaa', name: 'A', role: 'owner' }, { id: 'org_b', slug: 'bbbbb', name: 'B', role: 'member' }],
  ...over,
})

const sel = (scopes: string[], over: Partial<Selection> = {}): Selection => ({
  orgs: new Set(['org_a']), scopes: new Set(scopes), ttl: '168h', password: '', ...over,
})

describe('normalizeUserCode', () => {
  it.each([
    ['bcdfghjk', 'BCDF-GHJK'],
    ['BCDF-GHJK', 'BCDF-GHJK'],
    [' bcdf ghjk ', 'BCDF-GHJK'],
    ['bcd', 'BCD'],
    ['bcdf', 'BCDF'],
    ['bcdfg', 'BCDF-G'],
    ['bcdf-ghjk-extra', 'BCDF-GHJK'],
    ['', ''],
  ])('%j → %j', (raw, want) => expect(normalizeUserCode(raw)).toBe(want))
  it('knows when a code is complete', () => {
    expect(userCodeComplete('BCDF-GHJK')).toBe(true)
    expect(userCodeComplete('BCDF-GHJ')).toBe(false)
  })
})

describe('cliAuthorizeSearch', () => {
  it('keeps a well-formed request id and normalizes the code', () => {
    expect(cliAuthorizeSearch({ request: 'aB3_-x', code: 'bcdfghjk' })).toEqual({ request: 'aB3_-x', code: 'BCDF-GHJK' })
  })
  it('reads verification_uri_complete’s user_code', () => {
    expect(cliAuthorizeSearch({ user_code: 'BCDFGHJK' })).toEqual({ code: 'BCDF-GHJK' })
  })
  it('drops junk', () => {
    expect(cliAuthorizeSearch({ request: '../x', code: '---' })).toEqual({})
    expect(cliAuthorizeSearch({ request: 7 })).toEqual({})
  })
})

describe('scopes', () => {
  it('hides platform_admin scopes from non-admins', () => {
    expect(visibleScopes(view()).map((s) => s.name)).not.toContain('platform:admin')
    expect(visibleScopes(view({ platform_admin: true })).map((s) => s.name)).toContain('platform:admin')
  })
  it('groups ordinary scopes and leaves high-risk ones out', () => {
    expect(groupScopes(visibleScopes(view())).map((g) => [g.group, g.scopes.map((s) => s.name)])).toEqual([
      ['account', ['account:read', 'org:admin']],
      ['projects', ['projects:read', 'projects:write']],
      ['deploy', ['deploy']],
      ['tokens', ['api_tokens:write']],
    ])
  })
  it('puts unknown scopes in "other"', () => {
    expect(groupScopes([sc('future:thing')])).toEqual([{ group: 'other', scopes: [sc('future:thing')] }])
  })
  const app = { id: 'bdc_x', name: 'Agent', kind: 'registered', verified: false } as const
  it('pre-selects only catalog defaults for the Berth CLI and names what it asked for beyond them', () => {
    // berth-cli is a public client ID: a phished request must not get extras by one click.
    const v = view({}, ['api_tokens:write', 'org:admin', 'terminal'])
    expect(defaultScopes(v)).toEqual(['account:read', 'projects:read', 'projects:write', 'deploy'])
    expect(skippedExtras(v).map((s) => s.name)).toEqual(['org:admin', 'api_tokens:write'])
    expect(skippedExtras(view({}, ['deploy']))).toEqual([])
  })
  it('pre-selects defaults plus requested scopes for a third-party app, never high-risk ones', () => {
    const v = view({ client: app }, ['api_tokens:write', 'terminal'])
    expect(defaultScopes(v)).toEqual(['account:read', 'projects:read', 'projects:write', 'deploy', 'api_tokens:write'])
    expect(skippedExtras(v)).toEqual([])
  })
  it('read only keeps the read_only defaults', () => {
    expect(readOnlyScopes(view())).toEqual(['account:read', 'projects:read'])
  })
  it('recognizes presets', () => {
    const v = view()
    expect(presetOf(v, new Set(defaultScopes(v)))).toBe('default')
    expect(presetOf(v, new Set(readOnlyScopes(v)))).toBe('read')
    expect(presetOf(v, new Set([...readOnlyScopes(v), 'secrets:reveal']))).toBeUndefined()
    expect(presetOf(v, new Set(['deploy']))).toBeUndefined()
  })
  it.each([
    ['the Berth CLI in the browser gets every org', 'browser', undefined, ['org_a', 'org_b'], true],
    ['the Berth CLI on a device code gets the first org only', 'device', undefined, ['org_a'], true],
    ['a third-party app gets the first org only', 'browser', app, ['org_a'], false],
  ] as const)('%s and its consent mode', (_name, kind, client, orgs, quick) => {
    const base = view()
    const v = (over: Partial<CliAuthView> = {}) => view({ request: { ...base.request, kind }, ...(client ? { client } : {}), ...over })
    expect(defaultOrgs(v())).toEqual(orgs)
    expect(defaultOrgs(v({ orgs: [] }))).toEqual([])
    expect(quickConsent(v())).toBe(quick)
  })
  it('knows what this device\'s newest CLI sign-in holds, only for the loopback browser flow', () => {
    const now = Date.parse('2026-10-30T00:00:00Z')
    const g = (over: object) => ({ client_id: 'berth-cli', device_name: 'mbp', scopes: ['deploy'], created_at: '2026-10-01T00:00:00Z', high_risk_expires_at: null, ...over })
    const base = view()
    const browser = (over: Partial<CliAuthView['request']> = {}) => view({ request: { ...base.request, kind: 'browser', ...over } })
    const grants = [
      g({ scopes: ['deploy', 'projects:delete'] }), // older one whose revoke failed
      g({ scopes: ['deploy', 'org:admin', 'terminal'], created_at: '2026-10-20T00:00:00Z', high_risk_expires_at: '2026-10-31T00:00:00Z' }),
      g({ device_name: 'other', scopes: ['capabilities:write'], created_at: '2026-10-25T00:00:00Z' }),
      g({ client_id: 'bdc_x', scopes: ['api_tokens:write'], created_at: '2026-10-26T00:00:00Z' }),
    ]
    expect([...heldScopes(browser(), grants, now)]).toEqual(['deploy', 'org:admin', 'terminal'])
    // Expired high-risk scopes no longer work, so they are not "held".
    expect([...heldScopes(browser(), grants, Date.parse('2026-11-01T00:00:00Z'))]).toEqual(['deploy', 'org:admin'])
    // A device code may come from anyone naming the victim's host: nothing is marked.
    expect(heldScopes(view(), grants, now).size).toBe(0)
    expect(heldScopes(view({ client: app, request: { ...base.request, kind: 'browser' } }), grants, now).size).toBe(0)
    expect(heldScopes(browser({ origin: { ...base.request.origin, device_name: '' } }), grants, now).size).toBe(0)
    expect(heldScopes(browser(), [], now).size).toBe(0)
  })
  it('names requested high-risk scopes the one-click review leaves out, only the visible ones', () => {
    expect(skippedHighRisk(view({}, ['deploy', 'terminal', 'platform:admin'])).map((s) => s.name)).toEqual(['terminal'])
    expect(skippedHighRisk(view({ platform_admin: true }, ['platform:admin'])).map((s) => s.name)).toEqual(['platform:admin'])
    expect(skippedHighRisk(view({}, ['deploy']))).toEqual([])
  })
  it('pre-selects the longest ttl', () => {
    expect(defaultTtl(['1h', '24h', '168h'])).toBe('168h')
    expect(defaultTtl(['1h', '24h'])).toBe('24h')
  })
})

describe('selectionState', () => {
  it('needs an org and a scope', () => {
    expect(selectionState(view(), sel(['deploy'])).canApprove).toBe(true)
    expect(selectionState(view(), sel(['deploy'], { orgs: new Set() })).canApprove).toBe(false)
    expect(selectionState(view(), sel([])).canApprove).toBe(false)
  })
  it('needs the password for step-up scopes', () => {
    const s = selectionState(view(), sel(['deploy', 'terminal']))
    expect(s.stepUp).toBe(true)
    expect(s.highRisk.map((x) => x.name)).toEqual(['terminal'])
    expect(s.canApprove).toBe(false)
    expect(selectionState(view(), sel(['deploy', 'terminal'], { password: 'pw' })).canApprove).toBe(true)
  })
  it('ignores scopes the user cannot see', () => {
    expect(selectionState(view(), sel(['platform:admin'])).count).toBe(0)
  })
})

describe('approvalBody', () => {
  it('sends catalog order and nothing extra without high-risk scopes', () => {
    expect(approvalBody(view(), sel(['deploy', 'account:read'], { password: 'left over' }))).toEqual({
      orgs: ['org_a'], scopes: ['account:read', 'deploy'],
    })
  })
  it('adds the ttl for high-risk scopes and the password for step-up', () => {
    expect(approvalBody(view(), sel(['secrets:reveal'], { ttl: '1h', password: 'pw' }))).toEqual({
      orgs: ['org_a'], scopes: ['secrets:reveal'], high_risk_ttl: '1h',
    })
    expect(approvalBody(view(), sel(['terminal'], { ttl: '24h', password: 'pw', orgs: new Set(['org_b', 'org_a']) }))).toEqual({
      orgs: ['org_a', 'org_b'], scopes: ['terminal'], high_risk_ttl: '24h', password: 'pw',
    })
  })
})

describe('highRiskState', () => {
  const now = Date.parse('2026-10-30T00:00:00Z')
  it('is none without high-risk scopes', () => {
    expect(highRiskState({ scopes: ['deploy'], high_risk_expires_at: null }, now)).toBe('none')
  })
  it('compares the expiry with now', () => {
    expect(highRiskState({ scopes: ['terminal'], high_risk_expires_at: '2026-10-30T01:00:00Z' }, now)).toBe('active')
    expect(highRiskState({ scopes: ['terminal'], high_risk_expires_at: '2026-10-29T23:00:00Z' }, now)).toBe('expired')
    expect(highRiskState({ scopes: ['terminal'], high_risk_expires_at: null }, now)).toBe('expired')
  })
})

describe('third-party clients', () => {
  it('tells the Berth CLI from MCP clients', () => {
    expect(isThirdParty(view())).toBe(false)
    expect(isThirdParty(view({ client: { id: 'bdc_x', name: 'Agent', kind: 'registered', verified: false } }))).toBe(true)
    expect(isThirdParty(view({ client: { id: 'https://a.example/c.json', name: 'A', kind: 'metadata', verified: true, host: 'a.example' } }))).toBe(true)
    expect(isMcpGrant({ client_kind: 'cli' })).toBe(false)
    expect(isMcpGrant({ client_kind: 'metadata' })).toBe(true)
  })
})

describe('agent setup', () => {
  const panel = 'https://berth.example.com/'
  it('names the /mcp URL without a doubled slash', () => {
    expect(mcpUrl(panel)).toBe('https://berth.example.com/mcp')
  })
  it.each([
    ['claude', 'remote', 'claude mcp add --transport http berth https://berth.example.com/mcp'],
    ['claude', 'local', 'claude mcp add berth -- berth mcp --panel https://berth.example.com'],
    ['codex', 'remote', '[mcp_servers.berth]\nurl = "https://berth.example.com/mcp"'],
    ['codex', 'local', '[mcp_servers.berth]\ncommand = "berth"\nargs = ["mcp", "--panel", "https://berth.example.com"]'],
  ] as const)('%s %s', (client, mode, code) => {
    expect(agentSnippet(client, mode, panel).code).toBe(code)
  })
  it('writes valid Cursor JSON', () => {
    expect(JSON.parse(agentSnippet('cursor', 'remote', panel).code)).toEqual({ mcpServers: { berth: { url: 'https://berth.example.com/mcp' } } })
    expect(JSON.parse(agentSnippet('cursor', 'local', panel).code)).toEqual({
      mcpServers: { berth: { command: 'berth', args: ['mcp', '--panel', 'https://berth.example.com'] } },
    })
  })
})
