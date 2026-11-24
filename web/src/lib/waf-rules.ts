import type { WAFCondition, WAFConditionField, WAFConditionOp, WAFPreset, WAFPresetCategory, WAFPresetParam, WAFRule, WAFRuleInput } from './waf'

// Mirrors internal/core/wafrules.go so a bad value is flagged before the round trip. The server
// stays the authority; nothing here parses a regular expression because rules take none.
export const WAF_LIMITS = { rules: 50, conditions: 10, values: 100, valueBytes: 128, nameBytes: 100, rateRequests: 10000, rateWindow: 3600 } as const
export const WAF_METHODS = ['GET', 'HEAD', 'POST', 'PUT', 'PATCH', 'DELETE', 'OPTIONS', 'TRACE', 'CONNECT'] as const
export const WAF_FIELDS: WAFConditionField[] = ['path', 'method', 'user_agent', 'client_ip', 'country']
export const FIELD_OPS: Record<WAFConditionField, WAFConditionOp[]> = {
  path: ['equals', 'under', 'prefix', 'suffix', 'contains'],
  method: ['in'],
  user_agent: ['contains', 'empty'],
  client_ip: ['in'],
  country: ['in'],
}
export const PRESET_CATEGORIES: WAFPresetCategory[] = ['compat', 'probes', 'bots', 'rate', 'access', 'geo']
export const WAF_RULE_CODE_MIN = 970000
export const WAF_RULE_CODE_MAX = 979999

/** A CRS or Berth-internal match ID is not a custom rule; custom codes live in this range. */
export const isCustomRuleCode = (id: number) => id >= WAF_RULE_CODE_MIN && id <= WAF_RULE_CODE_MAX

const bytes = (s: string) => new TextEncoder().encode(s).length
const hasControl = (s: string) => /[\u0000-\u001f\u007f]/.test(s)

/** Split free text into values: one per line or comma, trimmed, empties dropped, duplicates removed. */
export function parseValues(text: string): string[] {
  const out: string[] = []
  for (const part of text.split(/[\n,]/)) {
    const v = part.trim()
    if (v && !out.includes(v)) out.push(v)
  }
  return out
}

export const normalizeValue = (field: WAFConditionField, v: string) => (field === 'country' ? v.toUpperCase() : v)

const V4 = /^(25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)(\.(25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)){3}$/
function validAddress(a: string): boolean {
  if (V4.test(a)) return true
  if (!a.includes(':') || !/^[0-9a-fA-F:.]+$/.test(a)) return false
  const compressed = a.split('::')
  if (compressed.length > 2) return false
  let groups = 0
  for (const side of compressed) {
    if (side === '') continue
    const parts = side.split(':')
    for (let i = 0; i < parts.length; i++) {
      const g = parts[i]!
      if (g.includes('.')) { if (i !== parts.length - 1 || !V4.test(g)) return false; groups += 2 } else if (/^[0-9a-fA-F]{1,4}$/.test(g)) groups++
      else return false
    }
  }
  return compressed.length === 2 ? groups < 8 : groups === 8
}
/** An address, or an address with a prefix length (`10.0.0.0/8`). */
export function validIPValue(v: string): boolean {
  const [addr, bits, extra] = v.split('/')
  if (extra !== undefined || !addr || !validAddress(addr)) return false
  if (bits === undefined) return true
  if (!/^\d{1,3}$/.test(bits)) return false
  return Number(bits) <= (addr.includes(':') ? 128 : 32)
}

export type ValueError = 'empty' | 'long' | 'path' | 'method' | 'ip' | 'country'
export function valueError(field: WAFConditionField, v: string): ValueError | null {
  if (v === '' || hasControl(v)) return 'empty'
  if (bytes(v) > WAF_LIMITS.valueBytes) return 'long'
  switch (field) {
    case 'path': return v.startsWith('/') ? null : 'path'
    case 'method': return (WAF_METHODS as readonly string[]).includes(v) ? null : 'method'
    case 'client_ip': return validIPValue(v) ? null : 'ip'
    case 'country': return /^[A-Z]{2}$/.test(v) ? null : 'country'
    default: return null
  }
}

export type ConditionError = ValueError | 'values' | 'many' | 'operator'
export function conditionError(c: WAFCondition): ConditionError | null {
  if (!FIELD_OPS[c.field]?.includes(c.op)) return 'operator'
  const values = c.values ?? []
  if (c.op === 'empty') return values.length ? 'values' : null
  if (values.length === 0) return 'values'
  if (values.length > WAF_LIMITS.values) return 'many'
  for (const v of values) { const e = valueError(c.field, v); if (e) return e }
  return null
}

export type RuleErrors = { name?: 'name' | 'long'; conditions?: 'none' | 'many'; perCondition: (ConditionError | null)[]; rate?: 'rate' }
export function ruleErrors(r: WAFRuleInput): RuleErrors {
  const out: RuleErrors = { perCondition: r.conditions.map(conditionError) }
  const name = r.name.trim()
  if (!name || hasControl(name)) out.name = 'name'
  else if (bytes(r.name) > WAF_LIMITS.nameBytes) out.name = 'long'
  if (r.conditions.length === 0) out.conditions = 'none'
  else if (r.conditions.length > WAF_LIMITS.conditions) out.conditions = 'many'
  const rate = r.rate
  if (rate && !(Number.isInteger(rate.requests) && rate.requests >= 1 && rate.requests <= WAF_LIMITS.rateRequests && Number.isInteger(rate.window_seconds) && rate.window_seconds >= 1 && rate.window_seconds <= WAF_LIMITS.rateWindow)) out.rate = 'rate'
  return out
}
export const ruleValid = (e: RuleErrors) => !e.name && !e.conditions && !e.rate && e.perCondition.every(x => x === null)

/** What the field's ops are when a field is picked: the first op, empty values. */
export function blankCondition(field: WAFConditionField = 'path'): WAFCondition {
  return { field, op: FIELD_OPS[field][0]!, values: [], not: false }
}
export const blankRule = (): WAFRuleInput => ({ name: '', action: 'log', scope: 'all', enabled: true, conditions: [blankCondition()] })
export const ruleToInput = (r: WAFRule): WAFRuleInput => ({ name: r.name, action: r.action, scope: r.scope, enabled: r.enabled, conditions: r.conditions.map(c => ({ ...c, values: [...(c.values ?? [])], not: !!c.not })), rate: r.rate ?? null })

/** Request body: no empty values for `empty`, countries upper-cased, `not` only when set. */
export function cleanInput(r: WAFRuleInput): WAFRuleInput {
  return {
    ...r, name: r.name.trim(),
    conditions: r.conditions.map(c => {
      const out: WAFCondition = { field: c.field, op: c.op }
      if (c.op !== 'empty') out.values = (c.values ?? []).map(v => normalizeValue(c.field, v.trim()))
      if (c.not) out.not = true
      return out
    }),
  }
}

export type SummaryLabels = { field: Record<WAFConditionField, string>; op: Record<WAFConditionOp, string>; opNot: Record<WAFConditionOp, string>; more: (n: number) => string }
/** "Path under /wp-admin, /wp-login.php +3"; long value lists stay one short line. */
export function summarizeCondition(c: WAFCondition, L: SummaryLabels, show = 3): string {
  const vs = c.values ?? [], head = vs.slice(0, show).join(', '), rest = vs.length - show
  const value = c.op === 'empty' ? '' : ` ${head}${rest > 0 ? ` ${L.more(rest)}` : ''}`
  return `${L.field[c.field]} ${(c.not ? L.opNot : L.op)[c.op]}${value}`
}

/** Whether the project's rule is behind the catalogue version it was copied from. */
export const ruleUpdate = (r: WAFRule, updates?: Record<string, number>): number | undefined => {
  const v = updates?.[r.id]
  return v && r.preset && v > r.preset.version ? v : undefined
}

export const defaultParams = (p: WAFPreset): Record<string, string[]> => Object.fromEntries(p.params.map(x => [x.name, x.default ?? []]))

export type ParamError = 'required' | ValueError | 'many'
/** Per-parameter problems for the values typed into a preset's form. */
export function paramErrors(p: WAFPreset, values: Record<string, string[]>): Record<string, ParamError> {
  const out: Record<string, ParamError> = {}
  for (const d of p.params) {
    const vs = (values[d.name] ?? []).map(v => normalizeValue(paramField(d), v))
    if (vs.length === 0) { if (d.required) out[d.name] = 'required'; continue }
    if (vs.length > WAF_LIMITS.values) { out[d.name] = 'many'; continue }
    for (const v of vs) { const e = valueError(paramField(d), v); if (e) { out[d.name] = e; break } }
  }
  return out
}
export const paramField = (d: WAFPresetParam): WAFConditionField => (d.kind === 'paths' ? 'path' : d.kind === 'cidrs' ? 'client_ip' : 'country')

/** The request body for applying a preset: cleaned values, only the parameters that have any. */
export function applyBody(p: WAFPreset, values: Record<string, string[]>, action?: 'log' | 'block') {
  const params: Record<string, string[]> = {}
  for (const d of p.params) {
    const vs = (values[d.name] ?? []).map(v => normalizeValue(paramField(d), v.trim())).filter(Boolean)
    if (vs.length) params[d.name] = vs
  }
  return { ...(Object.keys(params).length ? { params } : {}), ...(action && action !== p.action ? { action } : {}) }
}

export type Unavailable = 'rate_limit' | 'api_compat' | 'geo' | 'other'
/** Why a preset cannot be added now, or null. Geo is data on the nodes: the server marks the preset available but says so through geo_available. */
export function unavailable(p: WAFPreset, geoAvailable: boolean | undefined): Unavailable | null {
  if (!p.available) {
    const r = p.requires ?? []
    return r.includes('rate_limit') ? 'rate_limit' : r.includes('api_compat') ? 'api_compat' : 'other'
  }
  if (p.requires?.includes('geo') && geoAvailable === false) return 'geo'
  return null
}

export function groupPresets(items: WAFPreset[]): { category: WAFPresetCategory; items: WAFPreset[] }[] {
  return PRESET_CATEGORIES.map(category => ({ category, items: items.filter(p => p.category === category) })).filter(g => g.items.length > 0)
}

export const presetApplied = (p: WAFPreset, rules: WAFRule[], apiCompat: boolean) => p.kind === 'setting' ? apiCompat : rules.some(r => r.preset?.id === p.id)

/** What "Add recommended" adds: recommended, available, needs no typed parameter, not already there. */
export function recommendedToAdd(items: WAFPreset[], rules: WAFRule[], apiCompat: boolean, geoAvailable: boolean | undefined): WAFPreset[] {
  return items.filter(p => p.recommended && !unavailable(p, geoAvailable) && !presetApplied(p, rules, apiCompat) && p.params.every(d => !d.required || (d.default?.length ?? 0) > 0))
}
