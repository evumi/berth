// IP blocks (docs/WAF.md "IP blocks"): types as the API sends them and the pure helpers of the
// block list. Bounds mirror internal/core/waf_ip_blocks.go.
import { request } from './api'
import type { WAFDetectionNode } from './waf-detection'

export type WAFBlockScope = 'environment' | 'project' | 'organization'

export type WAFIPBlock = {
  id: string
  project_id?: string
  environment_id?: string
  scope: WAFBlockScope | 'platform'
  /** An address, or a range in CIDR notation. */
  address: string
  reason: string
  created_by?: string
  created_at: string
  /** Absent: permanent. */
  expires_at?: string
  removed_at?: string
  removed_by?: string
  blocked: number
  last_hit_at?: string
  /** Answers of a create or a lift only. */
  pending_nodes?: string[]
  unsupported_nodes?: string[]
  unverified_nodes?: string[]
  /** Every ingress node confirmed the list and the routes. */
  in_effect?: boolean
}

export type WAFIPBlockPage = { items: WAFIPBlock[]; next_before?: string; nodes: WAFDetectionNode[] }

export type WAFIPBlockInput = {
  address: string
  scope?: WAFBlockScope
  environment_id?: string
  duration_minutes?: number
  permanent?: boolean
  reason: string
  confirm?: boolean
}

/** Whose list: a project of an organization, or (null) the platform's own. */
export type WAFBlockOwner = { org: string; project: string } | null

export const WAF_MAX_BLOCK_MINUTES = 366 * 24 * 60
export const WAF_MAX_BLOCK_REASON = 200

const root = (o: WAFBlockOwner) => o ? `/orgs/${encodeURIComponent(o.org)}/projects/${encodeURIComponent(o.project)}/waf/ip-blocks` : '/platform/waf/ip-blocks'

export const wafBlocksAPI = {
  list: (o: WAFBlockOwner, opts: { active?: boolean; before?: string; limit?: number } = {}) => {
    const q = new URLSearchParams()
    if (opts.active) q.set('active', '1')
    if (opts.before) q.set('before', opts.before)
    q.set('limit', String(opts.limit ?? 200))
    return request<WAFIPBlockPage>(`${root(o)}?${q}`)
  },
  create: (o: WAFBlockOwner, body: WAFIPBlockInput) => request<WAFIPBlock>(root(o), { method: 'POST', body }),
  remove: (o: WAFBlockOwner, id: string) => request<WAFIPBlock>(`${root(o)}/${encodeURIComponent(id)}`, { method: 'DELETE' }),
}

const ACTIVE_PAGES = 5

/** The entries in force, over a bounded number of pages; next_before stays set when there are more. */
export async function listActiveBlocks(owner: WAFBlockOwner): Promise<WAFIPBlockPage> {
  let page = await wafBlocksAPI.list(owner, { active: true })
  const items = [...page.items]
  for (let n = 1; n < ACTIVE_PAGES && page.next_before; n++) {
    page = await wafBlocksAPI.list(owner, { active: true, before: page.next_before })
    items.push(...page.items)
  }
  return { ...page, items }
}

/** In force now: the same rule as core.WAFIPBlock.Active. */
export function blockActive(b: Pick<WAFIPBlock, 'removed_at' | 'expires_at'>, now: number): boolean {
  return !b.removed_at && (!b.expires_at || Date.parse(b.expires_at) > now)
}

/** The /64 a single IPv6 address is in, or null for anything else: one person usually has all of it. */
export function ipv6Prefix64(value: string): string | null {
  const address = value.trim().replace(/\/128$/, '')
  if (!address.includes(':') || address.includes('/') || address.includes('.')) return null
  const halves = address.split('::')
  if (halves.length > 2) return null
  const groups = (s: string) => s ? s.split(':') : []
  const head = groups(halves[0]!), tail = groups(halves[1] ?? '')
  const missing = 8 - head.length - tail.length
  if (halves.length === 2 ? missing < 1 : missing !== 0) return null
  const all = [...head, ...Array<string>(halves.length === 2 ? missing : 0).fill('0'), ...tail]
  if (!all.every((g) => /^[0-9a-fA-F]{1,4}$/.test(g))) return null
  const prefix = all.slice(0, 4).map((g) => parseInt(g, 16).toString(16))
  while (prefix.length && prefix[prefix.length - 1] === '0') prefix.pop()
  return `${prefix.join(':')}::/64`
}

/** A reason cut to what the server takes, which counts bytes. */
export function blockReason(text: string): string {
  const bytes = new TextEncoder()
  let out = ''
  for (const ch of text) {
    if (bytes.encode(out + ch).length > WAF_MAX_BLOCK_REASON) break
    out += ch
  }
  return out
}
