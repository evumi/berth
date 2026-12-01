import { VALKEY_CAPABILITIES, type CapabilityName, type ProjectCapabilities } from './types'

/** The project tabs a capability adds, in tab order. Queues also stands for alarms. */
export type CapabilityTab = 'cron' | 'kv' | 'queues' | 'storage' | 'd2' | 'analytics' | 'otel'

export function capabilityTabs(c: ProjectCapabilities | undefined): CapabilityTab[] {
  if (!c) return []
  const out: CapabilityTab[] = []
  if (c.cron?.enabled) out.push('cron')
  if (c.kv?.enabled) out.push('kv')
  if (c.queues?.enabled || c.alarms?.enabled) out.push('queues')
  if (c.storage?.enabled) out.push('storage')
  if (c.d2?.enabled) out.push('d2')
  if (c.analytics?.enabled) out.push('analytics')
  if (c.otel?.enabled) out.push('otel')
  return out
}

/** Whether the page of a tab has something to show (else it shows how to turn it on). */
export function tabEnabled(c: ProjectCapabilities | undefined, tab: CapabilityTab): boolean {
  return capabilityTabs(c).includes(tab)
}

/** Turning `name` off would leave no Valkey-backed capability on: the instance and its data go. */
export function disablesValkey(c: ProjectCapabilities, name: CapabilityName): boolean {
  if (!VALKEY_CAPABILITIES.includes(name) || !c[name]?.enabled) return false
  return VALKEY_CAPABILITIES.every((n) => n === name || !c[n]?.enabled)
}

/** The capabilities as they will be after the switch flips (for an optimistic update). */
export function withCapability(c: ProjectCapabilities, name: CapabilityName, enabled: boolean): ProjectCapabilities {
  return { ...c, [name]: { enabled } }
}

const B64 = /^(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$/

export function isBase64(s: string): boolean {
  return B64.test(s.replace(/\s+/g, ''))
}

/** '' or 0 → 0 (no expiry); a positive whole number of seconds; anything else → undefined (invalid). */
export function parseTtl(s: string): number | undefined {
  const v = s.trim()
  if (v === '') return 0
  if (!/^\d+$/.test(v)) return undefined
  const n = Number(v)
  return Number.isSafeInteger(n) ? n : undefined
}

/** Whether a TTL from the API means "expires" (absent, 0 and negatives do not). */
export function expires(ttl: number | null | undefined): ttl is number {
  return typeof ttl === 'number' && ttl > 0
}

export function utf8ToBase64(s: string): string {
  let bin = ''
  for (const b of new TextEncoder().encode(s)) bin += String.fromCharCode(b)
  return btoa(bin)
}

/** The text a base64 value holds, or undefined when it is not base64 or not UTF-8. */
export function base64ToUtf8(s: string): string | undefined {
  try {
    const bin = atob(s.replace(/\s+/g, ''))
    return new TextDecoder('utf-8', { fatal: true }).decode(Uint8Array.from(bin, (c) => c.charCodeAt(0)))
  } catch {
    return undefined
  }
}

/** Connection snippets for the KV page; every key goes under BERTH_KV_PREFIX. */
export const KV_SNIPPETS = [
  {
    id: 'node-redis',
    label: 'node-redis',
    lang: 'javascript',
    code: `import { createClient } from 'redis'

const kv = createClient({ url: process.env.BERTH_KV_URL })
await kv.connect()
const key = (k) => process.env.BERTH_KV_PREFIX + k

await kv.set(key('greeting'), 'hello', { EX: 60 })
console.log(await kv.get(key('greeting')))`,
  },
  {
    id: 'ioredis',
    label: 'ioredis',
    lang: 'javascript',
    code: `import Redis from 'ioredis'

// keyPrefix adds BERTH_KV_PREFIX to every command's keys.
const kv = new Redis(process.env.BERTH_KV_URL, { keyPrefix: process.env.BERTH_KV_PREFIX })

await kv.set('greeting', 'hello', 'EX', 60)
console.log(await kv.get('greeting'))`,
  },
  {
    id: 'go-redis',
    label: 'go-redis',
    lang: 'go',
    code: `opt, err := redis.ParseURL(os.Getenv("BERTH_KV_URL"))
if err != nil {
	log.Fatal(err)
}
kv := redis.NewClient(opt)
prefix := os.Getenv("BERTH_KV_PREFIX")

ctx := context.Background()
kv.Set(ctx, prefix+"greeting", "hello", time.Minute)
v, _ := kv.Get(ctx, prefix+"greeting").Result()
fmt.Println(v)`,
  },
  {
    id: 'python',
    label: 'Python',
    lang: 'python',
    code: `import os
import redis

kv = redis.from_url(os.environ["BERTH_KV_URL"], decode_responses=True)
prefix = os.environ["BERTH_KV_PREFIX"]

kv.set(prefix + "greeting", "hello", ex=60)
print(kv.get(prefix + "greeting"))`,
  },
] as const

export type KvSnippetId = (typeof KV_SNIPPETS)[number]['id']
