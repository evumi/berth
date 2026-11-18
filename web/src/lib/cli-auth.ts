import type { CliApproval, CliAuthView, CliGrant, CliHighRiskTtl, CliScope } from './types'

// The CLI consent page (/cli/authorize). Selection rules live here so they can be tested:
// what is pre-selected, what the presets keep, and what an approval sends.

/** Device codes are 8 characters shown as XXXX-XXXX; people type them in any case, with or without the dash. */
export function normalizeUserCode(raw: string): string {
  const v = raw.toUpperCase().replace(/[^A-Z0-9]/g, '').slice(0, 8)
  return v.length > 4 ? `${v.slice(0, 4)}-${v.slice(4)}` : v
}

export const userCodeComplete = (code: string) => /^[A-Z0-9]{4}-[A-Z0-9]{4}$/.test(code)

/** `?request=` (a base64url id) and `?code=` (normalized); anything else is dropped. */
export function cliAuthorizeSearch(s: Record<string, unknown>): { request?: string; code?: string } {
  const out: { request?: string; code?: string } = {}
  if (typeof s.request === 'string' && /^[\w-]{1,128}$/.test(s.request)) out.request = s.request
  // The provider's verification_uri_complete says ?user_code= (RFC 8628's name).
  const raw = typeof s.code === 'string' ? s.code : s.user_code
  const code = typeof raw === 'string' ? normalizeUserCode(raw) : ''
  if (code) out.code = code
  return out
}

export type ScopeGroup = 'account' | 'projects' | 'deploy' | 'variables' | 'capabilities' | 'tokens' | 'other'

const GROUP_OF: Record<string, ScopeGroup> = {
  'account:read': 'account', 'org:read': 'account', 'org:admin': 'account',
  'projects:read': 'projects', 'projects:write': 'projects', 'projects:delete': 'projects',
  'services:read': 'projects', 'services:write': 'projects',
  deploy: 'deploy', 'deploy:approve': 'deploy', 'logs:read': 'deploy', 'previews:access': 'deploy',
  'variables:read': 'variables', 'variables:write': 'variables',
  'capabilities:read': 'capabilities', 'capabilities:write': 'capabilities', 'capabilities:reset': 'capabilities',
  'api_tokens:write': 'tokens',
}
const GROUP_ORDER: ScopeGroup[] = ['account', 'projects', 'deploy', 'variables', 'capabilities', 'tokens', 'other']

/** Catalog scopes this user may grant: platform_admin scopes only for platform admins. */
export function visibleScopes(v: Pick<CliAuthView, 'scopes' | 'platform_admin'>): CliScope[] {
  return v.scopes.filter((s) => v.platform_admin || !s.platform_admin)
}

/** Ordinary scopes grouped for the list, in catalog order within each group. High-risk ones are listed separately. */
export function groupScopes(scopes: CliScope[]): { group: ScopeGroup; scopes: CliScope[] }[] {
  const by = new Map<ScopeGroup, CliScope[]>()
  for (const s of scopes) {
    if (s.high_risk) continue
    const g = GROUP_OF[s.name] ?? 'other'
    by.set(g, [...(by.get(g) ?? []), s])
  }
  return GROUP_ORDER.filter((g) => by.has(g)).map((group) => ({ group, scopes: by.get(group)! }))
}

/**
 * The default preset. For the Berth CLI it is the catalog defaults only: berth-cli is a public
 * client ID, so anyone can start a sign-in asking for more and phish the link; what it asks for
 * beyond the defaults is named on the page and granted only when the user checks it. A
 * third-party app opens on the full editor, which pre-selects what it asked for and names it.
 * High-risk scopes are never pre-selected, even when requested: each one is an explicit choice.
 */
export function defaultScopes(v: Pick<CliAuthView, 'scopes' | 'platform_admin' | 'request' | 'client'>): string[] {
  const asked = new Set(isThirdParty(v) ? v.request.scopes : [])
  return visibleScopes(v).filter((s) => !s.high_risk && (s.default || asked.has(s.name))).map((s) => s.name)
}

/** The read-only preset keeps only the read_only scopes of the default preset. */
export function readOnlyScopes(v: Pick<CliAuthView, 'scopes' | 'platform_admin' | 'request' | 'client'>): string[] {
  const ro = new Set(v.scopes.filter((s) => s.read_only && !s.high_risk).map((s) => s.name))
  return defaultScopes(v).filter((n) => ro.has(n))
}

export type ScopePreset = 'default' | 'read'

/** Which preset the selection matches, if any (a hand-edited selection matches none). */
export function presetOf(v: Pick<CliAuthView, 'scopes' | 'platform_admin' | 'request' | 'client'>, selected: ReadonlySet<string>): ScopePreset | undefined {
  const same = (names: string[]) => names.length === selected.size && names.every((n) => selected.has(n))
  if (same(defaultScopes(v))) return 'default'
  if (same(readOnlyScopes(v))) return 'read'
  return undefined
}

/**
 * The Berth CLI signing in through the browser on this machine (loopback callback) acts as the
 * user in every org they belong to, each capped by their role there, so all of them are
 * pre-selected and the review names them. A device sign-in may have been started by someone
 * else who sent the link, and a third-party app is someone else's code: both get only the
 * first org, and granting more is a choice the user makes.
 */
export const defaultOrgs = (v: Pick<CliAuthView, 'orgs' | 'client' | 'request'>) =>
  isThirdParty(v) || v.request.kind === 'device' ? (v.orgs[0] ? [v.orgs[0].id] : []) : v.orgs.map((o) => o.id)

/**
 * The Berth CLI's consent opens on a one-click review of the defaults; anything else
 * (an MCP app) opens on the full editor.
 */
export const quickConsent = (v: Pick<CliAuthView, 'client'>) => !isThirdParty(v)

/** Requested high-risk scopes the defaults leave out (each one is an explicit choice). */
export function skippedHighRisk(v: Pick<CliAuthView, 'scopes' | 'platform_admin' | 'request'>): CliScope[] {
  const asked = new Set(v.request.scopes)
  return visibleScopes(v).filter((s) => s.high_risk && asked.has(s.name))
}

/**
 * Scopes this device's current Berth CLI sign-in holds: `berth login --scopes` on a signed-in
 * CLI asks for them again, and the review marks them "you have this now" apart from new
 * requests. Display only; it never pre-checks anything.
 *
 * The device name is the requester's choice, so the match is kept narrow: only the loopback
 * browser flow (started on this machine; a device code may come from anyone using the
 * victim's hostname), only the newest matching grant (not an older one whose revoke failed,
 * or another machine with the same name), and only high-risk scopes that still work.
 */
export function heldScopes(
  v: Pick<CliAuthView, 'request' | 'client'>,
  grants: readonly Pick<CliGrant, 'client_id' | 'device_name' | 'scopes' | 'created_at' | 'high_risk_expires_at'>[],
  now = Date.now(),
): ReadonlySet<string> {
  const device = v.request.origin.device_name
  if (isThirdParty(v) || v.request.kind !== 'browser' || !device) return new Set()
  const newest = grants
    .filter((g) => g.client_id === v.client.id && g.device_name === device)
    .reduce<(typeof grants)[number] | undefined>((a, g) => (!a || Date.parse(g.created_at) > Date.parse(a.created_at) ? g : a), undefined)
  if (!newest) return new Set()
  const riskLive = highRiskState(newest, now) === 'active'
  return new Set(newest.scopes.filter((s) => riskLive || !HIGH_RISK_SCOPES.has(s)))
}

/** Requested ordinary scopes the defaults leave out: named on the review, granted only if checked. */
export function skippedExtras(v: Pick<CliAuthView, 'scopes' | 'platform_admin' | 'request' | 'client'>): CliScope[] {
  const asked = new Set(v.request.scopes), on = new Set(defaultScopes(v))
  return visibleScopes(v).filter((s) => !s.high_risk && asked.has(s.name) && !on.has(s.name))
}

export function defaultTtl(ttls: CliHighRiskTtl[]): CliHighRiskTtl {
  return ttls.includes('168h') ? '168h' : (ttls[ttls.length - 1] ?? '168h')
}

export interface Selection {
  orgs: ReadonlySet<string>
  scopes: ReadonlySet<string>
  ttl: CliHighRiskTtl
  password: string
}

/** Facts the page shows and gates Approve on. */
export function selectionState(v: Pick<CliAuthView, 'scopes' | 'platform_admin'>, sel: Selection) {
  const chosen = visibleScopes(v).filter((s) => sel.scopes.has(s.name))
  const highRisk = chosen.filter((s) => s.high_risk)
  const stepUp = chosen.some((s) => s.step_up)
  return {
    count: chosen.length,
    highRisk,
    stepUp,
    canApprove: sel.orgs.size > 0 && chosen.length > 0 && (!stepUp || sel.password !== ''),
  }
}

/** The approve body: catalog order, ttl only with high-risk scopes, password only for step-up. */
export function approvalBody(v: Pick<CliAuthView, 'scopes' | 'platform_admin' | 'orgs'>, sel: Selection): CliApproval {
  const { highRisk, stepUp } = selectionState(v, sel)
  return {
    orgs: v.orgs.filter((o) => sel.orgs.has(o.id)).map((o) => o.id),
    scopes: visibleScopes(v).filter((s) => sel.scopes.has(s.name)).map((s) => s.name),
    ...(highRisk.length ? { high_risk_ttl: sel.ttl } : {}),
    ...(stepUp ? { password: sel.password } : {}),
  }
}

/** High-risk names from the Go catalog (internal/panel/oauth/scopes.go); grants carry names only. */
export const HIGH_RISK_SCOPES: ReadonlySet<string> = new Set(['secrets:reveal', 'databases:read', 'databases:query', 'terminal', 'platform:admin'])

/** A grant's high-risk scopes stop working at high_risk_expires_at; the rest keep going. */
export function highRiskState(g: Pick<CliGrant, 'scopes' | 'high_risk_expires_at'>, now = Date.now()): 'none' | 'active' | 'expired' {
  if (!g.scopes.some((s) => HIGH_RISK_SCOPES.has(s))) return 'none'
  const exp = g.high_risk_expires_at ? Date.parse(g.high_risk_expires_at) : NaN
  return Number.isFinite(exp) && exp > now ? 'active' : 'expired'
}

/** Anything but the Berth CLI: an MCP client asking for remote access. */
export const isThirdParty = (v: Pick<CliAuthView, 'client'>) => v.client.kind !== 'cli'

/** A grant made to a third-party (MCP) client. */
export const isMcpGrant = (g: Pick<CliGrant, 'client_kind'>) => g.client_kind !== 'cli'

export type AgentClient = 'claude' | 'codex' | 'cursor'
export type AgentMode = 'remote' | 'local'

/** The panel's remote MCP endpoint. */
export const mcpUrl = (panel: string) => `${panel.replace(/\/+$/, '')}/mcp`

/**
 * Setup for an AI agent. Remote talks to /mcp and signs in through the browser (OAuth);
 * local runs `berth mcp`, which uses the CLI's own sign-in.
 */
export function agentSnippet(client: AgentClient, mode: AgentMode, panel: string): { code: string; language: 'bash' | 'toml' | 'json'; file?: string } {
  const origin = panel.replace(/\/+$/, '')
  const url = mcpUrl(origin)
  const args = ['mcp', '--panel', origin]
  switch (client) {
    case 'claude':
      return {
        language: 'bash',
        code: mode === 'remote' ? `claude mcp add --transport http berth ${url}` : `claude mcp add berth -- berth ${args.join(' ')}`,
      }
    case 'codex':
      return {
        language: 'toml',
        file: '~/.codex/config.toml',
        code: mode === 'remote'
          ? `[mcp_servers.berth]\nurl = ${JSON.stringify(url)}`
          : `[mcp_servers.berth]\ncommand = "berth"\nargs = [${args.map((a) => JSON.stringify(a)).join(', ')}]`,
      }
    case 'cursor':
      return {
        language: 'json',
        file: '~/.cursor/mcp.json',
        code: JSON.stringify({ mcpServers: { berth: mode === 'remote' ? { url } : { command: 'berth', args } } }, null, 2),
      }
  }
}
