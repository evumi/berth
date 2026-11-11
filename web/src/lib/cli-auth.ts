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
  deploy: 'deploy', 'logs:read': 'deploy', 'previews:access': 'deploy',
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
 * The default preset: catalog defaults plus whatever the CLI asked for. High-risk scopes are
 * never pre-selected, even when requested: each one is an explicit choice.
 */
export function defaultScopes(v: Pick<CliAuthView, 'scopes' | 'platform_admin' | 'request'>): string[] {
  const asked = new Set(v.request.scopes)
  return visibleScopes(v).filter((s) => !s.high_risk && (s.default || asked.has(s.name))).map((s) => s.name)
}

/** The read-only preset keeps only the read_only scopes of the default preset. */
export function readOnlyScopes(v: Pick<CliAuthView, 'scopes' | 'platform_admin' | 'request'>): string[] {
  const ro = new Set(v.scopes.filter((s) => s.read_only && !s.high_risk).map((s) => s.name))
  return defaultScopes(v).filter((n) => ro.has(n))
}

export type ScopePreset = 'default' | 'read'

/** Which preset the selection matches, if any (a hand-edited selection matches none). */
export function presetOf(v: Pick<CliAuthView, 'scopes' | 'platform_admin' | 'request'>, selected: ReadonlySet<string>): ScopePreset | undefined {
  const same = (names: string[]) => names.length === selected.size && names.every((n) => selected.has(n))
  if (same(defaultScopes(v))) return 'default'
  if (same(readOnlyScopes(v))) return 'read'
  return undefined
}

/** The first org is pre-selected: granting every org is a choice the user makes. */
export const defaultOrgs = (v: Pick<CliAuthView, 'orgs'>) => (v.orgs[0] ? [v.orgs[0].id] : [])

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
