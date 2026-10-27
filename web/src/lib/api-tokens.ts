import type { ApiToken, ApiTokenPermission } from './types'
import type { Snippet } from './queues'

// Project API tokens (docs/API.md "Cloudflare Queues compatibility"): scoped to one environment,
// used with Cloudflare's Queues REST API and SDK against <panel>/client/v4.

export const API_TOKEN_PERMISSIONS: readonly ApiTokenPermission[] = ['queues:send', 'queues:consume']

/** Lifetimes offered when creating a token, in days; null never expires. */
export const API_TOKEN_EXPIRY: readonly (number | null)[] = [30, 90, 365, null]

export const API_TOKEN_NAME_MAX = 64

export type ApiTokenState = 'active' | 'expired'

export function apiTokenState(tk: Pick<ApiToken, 'expires_at'>, now = Date.now()): ApiTokenState {
  if (!tk.expires_at) return 'active'
  const exp = Date.parse(tk.expires_at)
  return Number.isNaN(exp) || exp <= now ? 'expired' : 'active'
}

/** The form's own checks, before the API's: a name of 1..64 characters and a permission. */
export function checkApiTokenForm(f: { name: string; permissions: readonly string[]; environment_id: string }): 'name' | 'permissions' | 'environment_id' | undefined {
  const n = f.name.trim()
  if (!n || n.length > API_TOKEN_NAME_MAX) return 'name'
  if (!f.environment_id) return 'environment_id'
  if (f.permissions.length === 0) return 'permissions'
  return undefined
}

/**
 * Snippets for the Cloudflare Queues REST compatibility API: the official `cloudflare` SDK and
 * curl against the panel (`origin`, with a project API token), and the SDK from an app inside
 * Berth (node-local, BERTH_CONFIG_URL and BERTH_CONFIG_TOKEN). `account_id` is the project id,
 * `queue_id` the queue name.
 */
export function cloudflareSnippets(origin: string, projectId: string, queue: string): Snippet[] {
  const q = queue || 'emails'
  const base = `${origin.replace(/\/+$/, '')}/client/v4`
  const flow = `const account_id = '${projectId}' // the Berth project id
const QUEUE = '${q}'                            // the queue name

await cf.queues.messages.push(QUEUE, { account_id, body: { to: 'a@example.com' } })
await cf.queues.messages.bulkPush(QUEUE, { account_id, messages: [{ body: 1 }, { body: 'hi', content_type: 'text' }] })

const { messages = [] } = await cf.queues.messages.pull(QUEUE, { account_id, batch_size: 10, visibility_timeout_ms: 30_000 })
for (const m of messages) {
  // Like Cloudflare: json and bytes bodies arrive base64-encoded, text as a plain string.
  const type = m.metadata?.['CF-Content-Type']
  const raw = type === 'text' ? m.body : Buffer.from(m.body, 'base64')
  const body = type === 'json' ? JSON.parse(raw.toString()) : raw
  console.log(m.id, body)
}
await cf.queues.messages.ack(QUEUE, { account_id, acks: messages.map((m) => ({ lease_id: m.lease_id })) })`
  return [
    {
      id: 'sdk',
      label: 'cloudflare (SDK)',
      lang: 'javascript',
      code: `import Cloudflare from 'cloudflare'

// An API token from Project settings → API tokens (queues:send / queues:consume).
const cf = new Cloudflare({ apiToken: process.env.BERTH_API_TOKEN, baseURL: '${base}' })

${flow}`,
    },
    {
      id: 'local',
      label: 'cloudflare (in Berth)',
      lang: 'javascript',
      code: `import Cloudflare from 'cloudflare'

// Inside a Berth service: the node-local API, authenticated as this environment.
const cf = new Cloudflare({
  apiToken: process.env.BERTH_CONFIG_TOKEN,
  baseURL: \`\${process.env.BERTH_CONFIG_URL}/client/v4\`,
})

${flow}`,
    },
    {
      id: 'curl',
      label: 'curl',
      lang: 'bash',
      code: `BASE=${base}/accounts/${projectId}/queues/${q}

curl -X POST "$BASE/messages" -H "Authorization: Bearer $BERTH_API_TOKEN" \\
  -H 'Content-Type: application/json' --data '{"body": {"greeting": "hello"}}'

curl -X POST "$BASE/messages/pull" -H "Authorization: Bearer $BERTH_API_TOKEN" \\
  -H 'Content-Type: application/json' --data '{"batch_size": 10, "visibility_timeout_ms": 30000}'

curl -X POST "$BASE/messages/ack" -H "Authorization: Bearer $BERTH_API_TOKEN" \\
  -H 'Content-Type: application/json' --data '{"acks": [{"lease_id": "<lease_id>"}], "retries": []}'`,
    },
  ]
}
