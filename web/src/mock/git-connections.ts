import type { GitConnection, GitRepo } from '@/lib/types'
import { services } from './fixtures'

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>

const DAY = 86_400_000
const at = (days: number) => new Date(Date.now() + days * DAY).toISOString()

const repo = (id: number, full: string, host: string, branch: string, priv: boolean, canAdmin = true): GitRepo => ({
  id,
  full_name: full,
  clone_url: `https://${host}/${full}.git`,
  web_url: `https://${host}/${full}`,
  default_branch: branch,
  private: priv,
  can_admin: canAdmin,
})

// Repositories each seeded connection's token can reach.
const reposOf: Record<string, GitRepo[]> = {
  gcn_gitlab: [
    repo(101, 'harbor/storefront', 'gitlab.com', 'main', true),
    repo(102, 'harbor/checkout-api', 'gitlab.com', 'main', true),
    repo(103, 'harbor/docs', 'gitlab.com', 'master', false),
    repo(104, 'partners/shared-widgets', 'gitlab.com', 'main', false, false),
  ],
  gcn_selfhosted: [repo(201, 'platform/billing', 'git.harbor.dev', 'develop', true), repo(202, 'platform/ledger', 'git.harbor.dev', 'main', true)],
  gcn_gitea: [repo(301, 'bot/status-page', 'forgejo.harbor.dev', 'main', false), repo(302, 'bot/cron-jobs', 'forgejo.harbor.dev', 'main', true)],
}

const seed = (): GitConnection[] => [
  { id: 'gcn_gitlab', org_id: 'org_harbor', provider: 'gitlab', base_url: 'https://gitlab.com', name: 'gitlab.com', account: 'project_4182_bot', token_last4: 'a1b2', token_expires_at: at(120), status: 'ok', created_by: 'usr_lin', created_at: at(-30), webhook_url: 'https://berth.example.com/api/v1/git/webhook/gcn_gitlab', services: 0 },
  { id: 'gcn_selfhosted', org_id: 'org_harbor', provider: 'gitlab', base_url: 'https://git.harbor.dev', name: 'Harbor GitLab', account: 'group_77_bot', token_last4: 'x9k2', token_expires_at: at(9), status: 'ok', created_by: 'usr_lin', created_at: at(-12), webhook_url: 'https://berth.example.com/api/v1/git/webhook/gcn_selfhosted', services: 0 },
  { id: 'gcn_gitea', org_id: 'org_harbor', provider: 'gitea', base_url: 'https://forgejo.harbor.dev', name: 'forgejo.harbor.dev', account: 'berth-bot', token_last4: 'q7m4', status: 'error', problem: 'the Git instance refused the access token', created_by: 'usr_lin', created_at: at(-5), webhook_url: 'https://berth.example.com/api/v1/git/webhook/gcn_gitea', services: 0 },
]

/**
 * GitLab / Gitea connections (docs: the git API contract). ?git=none starts with no connection,
 * ?git=ok keeps every seeded one healthy. Tokens: "bad" is refused, "noscope" lacks the api scope.
 */
export function installGitConnectionsMock({ on, json, err, flag, admin, role }: {
  on: (method: string, path: string, h: Handler) => void
  json: (status: number, body: unknown) => Response
  err: (status: number, code: string, message: string, field?: string) => Response
  flag: (name: string, fallback: string) => string
  admin: () => boolean
  role: () => string
}) {
  // Seeded with the default fixture world; the GitHub-less states (?gh=none, ?gh=off) start empty too.
  const mode = flag('git', flag('gh', 'connected') === 'connected' ? 'seed' : 'none')
  let connections: GitConnection[] = mode === 'none' ? [] : seed()
  if (mode === 'ok') connections = connections.map((c) => ({ ...c, status: 'ok', problem: undefined, token_expires_at: at(200) }))
  let trusted = ['git.harbor.dev']
  let seq = 0
  const view = (c: GitConnection): GitConnection => ({ ...c, services: services.filter((s) => s.source.git_connection_id === c.id).length })
  const find = (m: RegExpMatchArray) => (m[1] === 'org_harbor' ? connections.find((c) => c.id === m[2]) : undefined)
  const needOwner = () => (role() === 'owner' ? null : err(403, 'forbidden', 'owner role required'))

  on('GET', '/orgs/:org/git/connections', (m) => json(200, { connections: m[1] === 'org_harbor' ? connections.map(view) : [] }))
  on('POST', '/orgs/:org/git/connections', async (m, b) => {
    const denied = needOwner()
    if (denied) return denied
    if (b.provider !== 'gitlab' && b.provider !== 'gitea') return err(422, 'invalid', 'provider must be gitlab or gitea', 'provider')
    let url: URL | null = null
    try {
      url = new URL(String(b.base_url))
    } catch {
      /* invalid below */
    }
    if (!url || url.protocol !== 'https:' || (url.pathname !== '/' && url.pathname !== '') || url.search) return err(422, 'invalid', 'the instance URL must be https and have no path or query', 'base_url')
    const privateHost = /^(git\.internal|10\.|192\.168\.|localhost)/.test(url.host)
    if (privateHost && !trusted.includes(url.host)) return err(422, 'invalid', 'this host resolves to a private address: ask a platform admin to trust this host', 'base_url')
    if (!b.token) return err(422, 'invalid', 'the access token is required', 'token')
    if (b.token === 'bad') return err(422, 'invalid', 'the Git instance refused the access token', 'token')
    if (b.token === 'noscope') return err(422, 'invalid', 'the token is missing scope: api', 'token')
    const name = String(b.name || '').trim() || url.host
    if (connections.some((c) => c.name === name)) return err(409, 'conflict', `a connection named "${name}" already exists`, 'name')
    const id = `gcn_new${++seq}`
    const c: GitConnection = { id, org_id: m[1]!, provider: b.provider, base_url: url.origin, name, account: b.provider === 'gitlab' ? 'project_900_bot' : 'berth-bot', token_last4: String(b.token).slice(-4), status: 'ok', created_by: 'usr_lin', created_at: new Date().toISOString(), webhook_url: `https://berth.example.com/api/v1/git/webhook/${id}`, services: 0 }
    connections.push(c)
    reposOf[id] = [repo(900 + seq, 'team/app', url.host, 'main', true), repo(950 + seq, 'team/site', url.host, 'main', false)]
    return json(201, view(c))
  })
  on('PATCH', '/orgs/:org/git/connections/:id', (m, b) => {
    const denied = needOwner()
    if (denied) return denied
    const c = find(m)
    if (!c) return err(404, 'not_found', 'connection not found')
    if (typeof b.name === 'string') {
      const name = b.name.trim()
      if (!name) return err(422, 'invalid', 'the name must not be empty', 'name')
      if (connections.some((x) => x.id !== c.id && x.name === name)) return err(409, 'conflict', `a connection named "${name}" already exists`, 'name')
      c.name = name
    }
    if (typeof b.token === 'string') {
      if (b.token === 'bad') return err(422, 'invalid', 'the Git instance refused the access token', 'token')
      if (b.token === 'noscope') return err(422, 'invalid', 'the token is missing scope: api', 'token')
      Object.assign(c, { token_last4: b.token.slice(-4), status: 'ok', problem: undefined, token_expires_at: at(365) })
    }
    return json(200, view(c))
  })
  on('DELETE', '/orgs/:org/git/connections/:id', (m) => {
    const denied = needOwner()
    if (denied) return denied
    const c = find(m)
    if (!c) return err(404, 'not_found', 'connection not found')
    connections = connections.filter((x) => x !== c)
    for (const s of services) if (s.source.git_connection_id === c.id) delete s.source.git_connection_id, delete s.source.git_repo_id
    return json(204, undefined)
  })
  on('GET', '/orgs/:org/git/connections/:id/repos', (m) => {
    const c = find(m)
    if (!c) return err(404, 'not_found', 'connection not found')
    if (c.status === 'error') return err(502, 'upstream', 'the Git instance refused the access token')
    return json(200, { repos: reposOf[c.id] ?? [] })
  })
  on('GET', '/platform/git-trusted-hosts', () => (admin() ? json(200, { hosts: trusted }) : err(403, 'forbidden', 'platform admin only')))
  on('PUT', '/platform/git-trusted-hosts', (_m, b) => {
    if (!admin()) return err(403, 'forbidden', 'platform admin only')
    if (!Array.isArray(b.hosts) || b.hosts.length > 100 || b.hosts.some((h: unknown) => typeof h !== 'string' || !/^[a-z0-9.-]+(:\d+)?$/.test(h))) return err(422, 'invalid', 'hosts must be lowercase host or host:port', 'hosts')
    trusted = [...b.hosts]
    return json(200, { hosts: trusted })
  })

  return {
    /** Resolves a service's git source, like the API does when it creates the service. */
    resolve(org: string, connection: string, repoId: number) {
      const c = org === 'org_harbor' ? connections.find((x) => x.id === connection) : undefined
      if (!c) return { error: 'connection' as const }
      const r = (reposOf[c.id] ?? []).find((x) => x.id === repoId)
      return r ? { repo: r } : { error: 'repo' as const }
    },
  }
}
