// Queues page helpers: form checks that mirror docs/API.md "Queues and alarms", message
// bodies, and the usage snippets (SDK calls follow Cloudflare's Queues / alarms shapes).
import { base64ToUtf8, isBase64 } from './capabilities'
import type { ContentType, DeliveryResult, Queue, QueueInput, QueueMode } from './types'

export const QUEUE_NAME_RE = /^[a-z0-9][a-z0-9_-]{0,62}$/
export const ALARM_KEY_RE = /^[A-Za-z0-9._:@-]{1,200}$/

export const QUEUE_DEFAULTS = {
  max_batch_size: 10,
  max_batch_timeout: 5,
  concurrency: 10,
  max_attempts: 5,
  timeout_seconds: 30,
  retention_seconds: 604800,
} as const

export const QUEUE_LIMITS = {
  max_batch_size: [1, 100],
  max_batch_timeout: [0, 60],
  concurrency: [1, 100],
  max_attempts: [1, 20],
  timeout_seconds: [1, 900],
} as const satisfies Record<string, readonly [number, number]>

export type QueueNumberField = keyof typeof QUEUE_LIMITS
export const QUEUE_NUMBER_FIELDS = Object.keys(QUEUE_LIMITS) as QueueNumberField[]

/** Retention choices, 1 h to 7 d (the API takes 3600–604800 seconds). */
export const RETENTION_OPTIONS = [3600, 6 * 3600, 12 * 3600, 86400, 3 * 86400, 7 * 86400] as const

export const MAX_DELAY_SECONDS = 7 * 86400
export const MAX_BODY_BYTES = 256 * 1024

export type QueueForm = {
  binding_service_ids?: string[]
  name: string
  mode: QueueMode
  consumer_service_id: string
  path: string
  retention_seconds: number
  route_to_consumers: boolean
} & Record<QueueNumberField, string>

export type QueueFormField = 'name' | 'consumer_service_id' | 'path' | QueueNumberField
export type QueueFormError = 'nameRequired' | 'nameFormat' | 'consumerRequired' | 'pathFormat' | 'range'

/** Whole number within [lo, hi], else undefined. */
export function intIn(s: string, lo: number, hi: number): number | undefined {
  const v = s.trim()
  if (!/^\d+$/.test(v)) return undefined
  const n = Number(v)
  return n >= lo && n <= hi ? n : undefined
}

/** A consumer path: starts with /, no spaces, at most 512 bytes (a query is fine). */
export function validPath(p: string): boolean {
  const v = p.trim()
  return v.startsWith('/') && !/\s/.test(v) && new TextEncoder().encode(v).length <= 512
}

/** The first problem with the form, or undefined. `isNew` checks the name too. */
export function checkQueueForm(f: QueueForm, isNew: boolean): { field: QueueFormField; error: QueueFormError } | undefined {
  if (isNew) {
    if (!f.name.trim()) return { field: 'name', error: 'nameRequired' }
    if (!QUEUE_NAME_RE.test(f.name.trim())) return { field: 'name', error: 'nameFormat' }
  }
  if (f.mode === 'push') {
    if (!f.consumer_service_id) return { field: 'consumer_service_id', error: 'consumerRequired' }
    if (!validPath(f.path)) return { field: 'path', error: 'pathFormat' }
  }
  for (const k of QUEUE_NUMBER_FIELDS) {
    const [lo, hi] = QUEUE_LIMITS[k]
    if (intIn(f[k], lo, hi) === undefined) return { field: k, error: 'range' }
  }
  return undefined
}

/** The request body: everything for a new queue, only what changed for an edit. */
export function queueBody(f: QueueForm, prev?: Queue): QueueInput {
  const full: QueueInput = {
    ...(f.binding_service_ids !== undefined ? { binding_service_ids: f.binding_service_ids } : {}),
    mode: f.mode,
    ...(f.mode === 'push' ? { consumer_service_id: f.consumer_service_id, path: f.path.trim() } : {}),
    max_batch_size: Number(f.max_batch_size),
    max_batch_timeout: Number(f.max_batch_timeout),
    concurrency: Number(f.concurrency),
    max_attempts: Number(f.max_attempts),
    timeout_seconds: Number(f.timeout_seconds),
    retention_seconds: f.retention_seconds,
    // Only sent once it matters: older panels know no such field.
    ...(f.route_to_consumers || prev?.route_to_consumers ? { route_to_consumers: f.route_to_consumers } : {}),
  }
  if (!prev) return { name: f.name.trim(), ...full }
  const out: Record<string, unknown> = {}
  for (const [k, v] of Object.entries(full)) {
    if (k === 'binding_service_ids') {
      if (JSON.stringify([...(v as string[])].sort()) !== JSON.stringify([...(prev.binding_service_ids ?? [])].sort())) out[k] = v
    } else if ((prev as unknown as Record<string, unknown>)[k] !== v) out[k] = v
  }
  return out as QueueInput
}

/** '' → no delay; whole seconds; or "30s", "5m", "1h30m". Seconds, at most 7 days. */
export function parseDelay(s: string): { ok: true; seconds?: number } | { ok: false } {
  const v = s.trim()
  if (!v) return { ok: true }
  let secs: number
  if (/^\d+$/.test(v)) secs = Number(v)
  else {
    const m = /^(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?$/.exec(v)
    if (!m || !(m[1] || m[2] || m[3])) return { ok: false }
    secs = Number(m[1] ?? 0) * 3600 + Number(m[2] ?? 0) * 60 + Number(m[3] ?? 0)
  }
  return secs <= MAX_DELAY_SECONDS ? { ok: true, seconds: secs } : { ok: false }
}

/** The `body` to send for a content type: parsed JSON, the text itself, or base64 (checked). */
export function buildBody(ct: ContentType, text: string): { ok: true; body: unknown } | { ok: false; error: 'json' | 'base64' | 'tooLarge' } {
  if (ct === 'json') {
    let v: unknown
    try {
      v = JSON.parse(text)
    } catch {
      return { ok: false, error: 'json' }
    }
    if (new TextEncoder().encode(text).length > MAX_BODY_BYTES) return { ok: false, error: 'tooLarge' }
    return { ok: true, body: v }
  }
  if (ct === 'bytes') {
    const b = text.replace(/\s+/g, '')
    if (!isBase64(b)) return { ok: false, error: 'base64' }
    if (Math.floor((b.replace(/=+$/, '').length * 3) / 4) > MAX_BODY_BYTES) return { ok: false, error: 'tooLarge' }
    return { ok: true, body: b }
  }
  if (new TextEncoder().encode(text).length > MAX_BODY_BYTES) return { ok: false, error: 'tooLarge' }
  return { ok: true, body: text }
}

/** A message body for display: pretty JSON, the text, or bytes (as text when they are UTF-8). */
export function showBody(body: unknown, contentType?: string): { text: string; kind: 'json' | 'text' | 'bytes' | 'bytesText' } {
  if (contentType === 'bytes' && typeof body === 'string') {
    const t = base64ToUtf8(body)
    return t !== undefined && !/[\x00-\x08\x0e-\x1f]/.test(t) ? { text: t, kind: 'bytesText' } : { text: body, kind: 'bytes' }
  }
  if (contentType === 'text' && typeof body === 'string') return { text: body, kind: 'text' }
  return { text: JSON.stringify(body, null, 2) ?? 'null', kind: 'json' }
}

export type ResultTone = 'ok' | 'danger' | 'warn' | 'neutral'
export function resultTone(r: DeliveryResult): ResultTone {
  return r === 'ok' || r === 'ack' ? 'ok' : r === 'failed' || r === 'dead' ? 'danger' : r === 'retry' ? 'warn' : 'neutral'
}

/** Retention as hours or days. */
export function retentionParts(s: number): { n: number; unit: 'h' | 'd' } {
  return s % 86400 === 0 ? { n: s / 86400, unit: 'd' } : { n: Math.round(s / 3600), unit: 'h' }
}

// ---------- Usage snippets ----------

export type QueueTopic = 'publish' | 'consume' | 'pull'
export type AlarmTopic = 'set' | 'receive'
export interface Snippet {
  id: string
  label: string
  /** For the highlighter (components/code-block.tsx). */
  lang: 'javascript' | 'go' | 'bash' | 'python'
  code: string
}

const cleanPath = (path: string | undefined, fallback: string) => (path && path.startsWith('/') ? path.split('?')[0]! : fallback)

/** Python: verify Berth-Signature by hand (~10 lines). Shared by queue and alarm receivers. */
const PY_VERIFY = `import hashlib, hmac, json, os, time
from flask import Flask, request

app = Flask(__name__)
SECRET = os.environ["BERTH_SIGNING_SECRET"].encode()

def verify(header: str, body: bytes, tolerance: int = 300) -> bool:
    """Berth-Signature: t=<unix>,v1=<hex HMAC-SHA256(secret, t + "." + raw body)>"""
    parts = [p.strip().split("=", 1) for p in (header or "").split(",") if "=" in p]
    t = next((v for k, v in parts if k == "t"), "")
    if not t.isdigit() or abs(time.time() - int(t)) > tolerance:
        return False
    want = hmac.new(SECRET, t.encode() + b"." + body, hashlib.sha256).hexdigest()
    return any(hmac.compare_digest(v.lower(), want) for k, v in parts if k == "v1")`

/** A JS identifier for a queue name: "webhooks-out" → "webhooksOut". */
export function jsName(q: string): string {
  const v = q.replace(/[^a-zA-Z0-9]+(.)?/g, (_, c: string | undefined) => (c ? c.toUpperCase() : ''))
  return /^[a-zA-Z_]/.test(v) ? v : `q${v}`
}

/** Snippets for a queue (`path`: its push consumer's path, or a sample). */
export function queueSnippets(queue: string, path?: string): Record<QueueTopic, Snippet[]> {
  const q = queue || 'emails'
  const p = cleanPath(path, '/jobs/emails')
  const v = jsName(q)
  return {
    publish: [
      {
        id: 'sdk',
        label: '@evumi/berth',
        lang: 'javascript',
        code: `import { queue } from '@evumi/berth'

// Reads BERTH_CONFIG_URL and BERTH_CONFIG_TOKEN from the environment.
const ${v} = queue('${q}')

await ${v}.send({ to: 'lin@example.com', template: 'welcome' })
await ${v}.send({ to: 'chen@example.com', template: 'reminder' }, { delaySeconds: 3600 })
await ${v}.sendBatch([{ body: { to: 'a@example.com' } }, { body: { to: 'b@example.com' } }])`,
      },
      {
        id: 'fetch',
        label: 'fetch',
        lang: 'javascript',
        code: `const res = await fetch(\`\${process.env.BERTH_CONFIG_URL}/v1/queues/${q}/messages\`, {
  method: 'POST',
  headers: {
    Authorization: \`Bearer \${process.env.BERTH_CONFIG_TOKEN}\`,
    'Content-Type': 'application/json',
  },
  body: JSON.stringify({
    body: { to: 'lin@example.com', template: 'welcome' },
    delay_seconds: 30, // optional
    dedup_id: 'welcome:usr_8812', // optional: the same id within 24 h is stored once
  }),
})
if (!res.ok) throw new Error(\`send failed: \${res.status}\`)
const { id } = await res.json()`,
      },
      {
        id: 'go',
        label: 'Go',
        lang: 'go',
        code: `import "github.com/evumi/berth/sdk/go/berth"

// Reads BERTH_CONFIG_URL and BERTH_CONFIG_TOKEN from the environment.
err := berth.Queue("${q}").Send(ctx, map[string]any{
	"to":       "lin@example.com",
	"template": "welcome",
}, nil)`,
      },
      {
        id: 'curl',
        label: 'curl',
        lang: 'bash',
        code: `curl -X POST "$BERTH_CONFIG_URL/v1/queues/${q}/messages" \\
  -H "Authorization: Bearer $BERTH_CONFIG_TOKEN" \\
  -H 'Content-Type: application/json' \\
  -d '{"body": {"to": "lin@example.com", "template": "welcome"}, "delay_seconds": 30}'`,
      },
    ],
    consume: [
      {
        id: 'node',
        label: 'Node',
        lang: 'javascript',
        code: `import express from 'express'
import { createHandler, toNodeHandler } from '@evumi/berth'

// Checks Berth-Signature with BERTH_SIGNING_SECRET before your code runs.
const handler = createHandler({
  async queue(batch) {
    for (const m of batch.messages) {
      try {
        // At least once: m.id can arrive twice. Make this idempotent.
        await handle(m.id, m.body)
        m.ack()
      } catch {
        m.retry({ delaySeconds: 60 })
      }
    }
  },
})

const app = express()
app.post('${p}', toNodeHandler(handler)) // before any body parser
app.listen(3000)

// Next.js route handlers, Hono and Bun take the Fetch handler as is:
// export const POST = handler`,
      },
      {
        id: 'go',
        label: 'Go',
        lang: 'go',
        code: `import (
	"context"
	"net/http"

	"github.com/evumi/berth/sdk/go/berth"
)

func main() {
	// Checks Berth-Signature with BERTH_SIGNING_SECRET; a bad one gets 401.
	http.Handle("POST ${p}", berth.Handler(berth.Handlers{
		Queue: func(ctx context.Context, batch *berth.MessageBatch) error {
			for _, m := range batch.Messages {
				// At least once: m.ID can arrive twice. Make this idempotent.
				if err := handle(ctx, m.ID, m.Body); err != nil {
					m.Retry(berth.RetryOptions{DelaySeconds: 60})
					continue
				}
				m.Ack()
			}
			return nil // an error retries the whole batch
		},
	}))
	http.ListenAndServe(":8080", nil)
}`,
      },
      {
        id: 'python',
        label: 'Python',
        lang: 'python',
        code: `${PY_VERIFY}

@app.post("${p}")
def consume():
    raw = request.get_data()  # the exact bytes received
    if not verify(request.headers.get("Berth-Signature", ""), raw):
        return "", 401
    retries = []
    for m in json.loads(raw)["messages"]:  # {id, timestamp, body, attempts, contentType}
        try:
            handle(m["id"], m["body"])  # idempotent: the same id can come twice
        except Exception:
            retries.append({"id": m["id"], "delaySeconds": 60})
    # A 2xx acknowledges every message not listed in "retries".
    return {"retries": retries}, 200`,
      },
    ],
    pull: [
      {
        id: 'sdk',
        label: '@evumi/berth',
        lang: 'javascript',
        code: `import { queue } from '@evumi/berth'

const ${v} = queue('${q}')

for (;;) {
  // A message not acknowledged within the visibility timeout comes back with a new lease.
  const messages = await ${v}.pull({ batchSize: 10, visibilityTimeoutMs: 60_000 })
  if (messages.length === 0) {
    await new Promise((r) => setTimeout(r, 1000))
    continue
  }
  const acks = []
  const retries = []
  for (const m of messages) {
    try {
      await handle(m.body) // idempotent: m.id can come back
      acks.push(m.leaseId)
    } catch {
      retries.push({ leaseId: m.leaseId, delaySeconds: 30 })
    }
  }
  await ${v}.ack({ acks, retries })
}`,
      },
      {
        id: 'curl',
        label: 'curl',
        lang: 'bash',
        code: `# Take up to 10 messages for 60 s
curl -X POST "$BERTH_CONFIG_URL/v1/queues/${q}/messages/pull" \\
  -H "Authorization: Bearer $BERTH_CONFIG_TOKEN" \\
  -H 'Content-Type: application/json' \\
  -d '{"batch_size": 10, "visibility_timeout_ms": 60000}'

# Settle them by lease_id
curl -X POST "$BERTH_CONFIG_URL/v1/queues/${q}/messages/ack" \\
  -H "Authorization: Bearer $BERTH_CONFIG_TOKEN" \\
  -H 'Content-Type: application/json' \\
  -d '{"acks": [{"lease_id": "..."}], "retries": [{"lease_id": "...", "delay_seconds": 30}]}'`,
      },
    ],
  }
}

/** Snippets for alarms (`path`: the alarm target's path, or a sample). */
export function alarmSnippets(path?: string): Record<AlarmTopic, Snippet[]> {
  const p = cleanPath(path, '/alarms')
  return {
    set: [
      {
        id: 'sdk',
        label: '@evumi/berth',
        lang: 'javascript',
        code: `import { alarm } from '@evumi/berth'

// One alarm per key: setting it again moves it.
await alarm('order:5521').setAlarm(Date.now() + 30 * 60_000, {
  data: { order: 5521, action: 'close-unpaid' },
})

const pending = await alarm('order:5521').getAlarm() // null once it fired
await alarm('order:5521').deleteAlarm() // paid in time: cancel it`,
      },
      {
        id: 'go',
        label: 'Go',
        lang: 'go',
        code: `import "github.com/evumi/berth/sdk/go/berth"

a := berth.Alarm("order:5521")
err := a.Set(ctx, time.Now().Add(30*time.Minute), map[string]any{"order": 5521})
// paid in time: cancel it
err = a.Delete(ctx)`,
      },
      {
        id: 'curl',
        label: 'curl',
        lang: 'bash',
        code: `curl -X PUT "$BERTH_CONFIG_URL/v1/alarms/order:5521" \\
  -H "Authorization: Bearer $BERTH_CONFIG_TOKEN" \\
  -H 'Content-Type: application/json' \\
  -d '{"scheduled_time": "2026-11-01T09:00:00Z", "data": {"order": 5521}}'

curl -X DELETE "$BERTH_CONFIG_URL/v1/alarms/order:5521" \\
  -H "Authorization: Bearer $BERTH_CONFIG_TOKEN"`,
      },
    ],
    receive: [
      {
        id: 'node',
        label: 'Node',
        lang: 'javascript',
        code: `import express from 'express'
import { createHandler, toNodeHandler } from '@evumi/berth'

// Checks Berth-Signature with BERTH_SIGNING_SECRET before your code runs.
const handler = createHandler({
  async alarm(info) {
    // info.key, info.data, info.retryCount, info.isRetry; a throw retries it
    await closeIfUnpaid(info.key, info.data)
  },
})

const app = express()
app.post('${p}', toNodeHandler(handler))
app.listen(3000)`,
      },
      {
        id: 'go',
        label: 'Go',
        lang: 'go',
        code: `http.Handle("POST ${p}", berth.Handler(berth.Handlers{
	Alarm: func(ctx context.Context, a *berth.AlarmInfo) error {
		// a.Key, a.Data, a.RetryCount, a.IsRetry; an error retries it
		return closeIfUnpaid(ctx, a.Key, a.Data)
	},
}))`,
      },
      {
        id: 'python',
        label: 'Python',
        lang: 'python',
        code: `${PY_VERIFY}

@app.post("${p}")
def alarm():
    raw = request.get_data()
    if not verify(request.headers.get("Berth-Signature", ""), raw):
        return "", 401
    a = json.loads(raw)  # {key, scheduledTime, data, retryCount, isRetry}
    close_if_unpaid(a["key"], a["data"])  # idempotent: it can fire twice
    return "", 204`,
      },
    ],
  }
}
