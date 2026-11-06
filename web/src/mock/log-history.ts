// Mock for runtime log history (search, context, retention) and org log drains.
//   ?logsearch=ok (default) | empty (nothing stored) | off (history disabled, 503) | error (500) | slow
//   ?drains=default | empty | error
import type { BuildLogHit, LogDrain, LogDrainInput, LogMatch, RuntimeLogHit } from '@/lib/types'

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
interface Hooks {
  on: (method: string, pattern: string, h: Handler) => void
  json: (status: number, body: unknown) => Response
  err: (status: number, code: string, message: string, field?: string) => Response
  flag: (name: string, fallback: string) => string
  instances: () => { id: string; service_id: string; environment_id: string; deployment_id: string; node_id: string }[]
  deployments: () => { id: string; service_id: string; environment_id: string; created_at: string }[]
  projectIds: () => string[]
}

const RETENTION_DAYS = 7
const STEP_MS = 41_000 // one stored line every 41 s: about 14,700 lines over 7 days
// The server stops at 20,000 scanned lines; the mock stops sooner so a rare query over a day or
// more shows the "partial" state.
const SCAN_LIMIT = 5_000
const ANCHOR = Math.floor(Date.now() / 60_000) * 60_000

const TEMPLATES: [boolean, string][] = [
  [false, 'GET /api/products?page=2 200 18ms'],
  [false, 'GET /api/cart 200 7ms'],
  [false, 'POST /api/orders 201 64ms'],
  [false, '{"level":"info","msg":"cache hit ratio","ratio":0.94,"cache":"search:products"}'],
  [false, 'GET /healthz 200 1ms'],
  [true, 'WARN slow query: SELECT * FROM orders WHERE user_id=$1 took 812ms'],
  [false, 'GET /api/products/sku-4821 200 11ms'],
  [true, 'ERROR payment webhook signature mismatch (request id 7f3c2a)'],
  [false, 'POST /api/auth/refresh 200 9ms'],
  [false, 'worker: processed 42 jobs in 1.2s'],
  [true, 'ERROR db timeout after 30s (pool=primary, waiting=12)'],
  [false, 'level=info msg="订单已创建" order_id=ord_88231 total=¥129.00 user=张三'],
  [false, 'GET /api/search?q=caf%C3%A9 200 23ms — query "café" ✓'],
]

const decode = (c: string | null) => {
  const n = c ? Number(atob(c)) : 0
  return Number.isInteger(n) && n >= 0 ? n : -1
}
const encode = (n: number) => btoa(String(n))

function lineAt(ins: ReturnType<Hooks['instances']>, i: number, svc: string, env: string): RuntimeLogHit {
  const at = ANCHOR - i * STEP_MS - (i % 7) * 113
  const inst = ins[i % ins.length]!
  let stderr: boolean, line: string
  let system = false
  if (i % 997 === 500) {
    stderr = true
    system = true
    line = `[berth] ${120 + (i % 50)} log lines were dropped: this service exceeded the log rate limit of 256 KiB/s`
  } else if (i % 1499 === 7) {
    stderr = false
    line = 'DEBUG request dump ' + 'x'.repeat(16 * 1024 - 19)
  } else {
    ;[stderr, line] = TEMPLATES[i % TEMPLATES.length]!
  }
  return {
    id: 1_000_000 - i,
    at: new Date(at).toISOString(),
    service_id: svc,
    environment_id: env,
    deployment_id: inst.deployment_id,
    instance_id: inst.id,
    node_id: inst.node_id,
    stderr,
    stream: stderr ? 'stderr' : 'stdout',
    line,
    system,
  }
}

function matcher(q: string, regex: boolean): ((s: string) => LogMatch[] | null) | Error {
  if (!q) return () => []
  let re: RegExp
  try {
    re = regex ? new RegExp(q, 'giu') : new RegExp(q.replace(/[.*+?^${}()|[\]\\]/g, '\\$&'), 'giu')
  } catch (e) {
    return e as Error
  }
  return (s: string) => {
    const out: LogMatch[] = []
    re.lastIndex = 0
    for (let m = re.exec(s); m && out.length < 32; m = re.exec(s)) {
      if (m[0] === '') {
        re.lastIndex++
        continue
      }
      out.push([m.index, m.index + m[0].length])
    }
    return out.length ? out : null
  }
}

export function installLogHistoryMock({ on, json, err, flag, instances, deployments, projectIds }: Hooks) {
  const mode = () => flag('logsearch', 'ok')
  const slow = () => (mode() === 'slow' ? new Promise((r) => setTimeout(r, 1500)) : Promise.resolve())
  const envOf = (svc: string, url: URL) =>
    url.searchParams.get('environment') || instances().find((i) => i.service_id === svc)?.environment_id || ''
  const insOf = (svc: string, env: string) => {
    const all = instances().filter((i) => i.service_id === svc && i.environment_id === env)
    return all.length ? all : [{ id: `ins_${svc.slice(4)}old1`, service_id: svc, environment_id: env, deployment_id: 'dep_old', node_id: 'node_tokyo1' }]
  }
  const total = () => (mode() === 'empty' ? 0 : Math.floor((RETENTION_DAYS * 86_400_000) / STEP_MS))

  on('GET', '/orgs/:org/services/:s/logs/retention', () =>
    json(200, { enabled: mode() !== 'off', days: RETENTION_DAYS, service_max_bytes: 64 << 20, org_max_bytes: 512 << 20 }),
  )

  on('GET', '/orgs/:org/services/:s/logs/search', async (m, _b, url) => {
    await slow()
    if (mode() === 'off') return err(503, 'unavailable', 'log history is disabled')
    if (mode() === 'error') return err(500, 'internal', 'internal error')
    const p = url.searchParams
    const svc = m[2]!
    const env = envOf(svc, url)
    const now = Date.now()
    const to = p.get('to') ? Date.parse(p.get('to')!) : now
    let from = p.get('from') ? Date.parse(p.get('from')!) : to - 3_600_000
    if (Number.isNaN(from) || Number.isNaN(to) || from >= to) return err(422, 'invalid', 'from must be before to', 'from')
    from = Math.max(from, now - RETENTION_DAYS * 86_400_000)
    const q = p.get('q') ?? ''
    if (new TextEncoder().encode(q).length > 256) return err(422, 'invalid', 'query is longer than 256 bytes', 'q')
    const match = matcher(q, p.get('regex') === '1')
    if (match instanceof Error) return err(422, 'invalid', `invalid regular expression: ${match.message}`, 'q')
    const limit = Math.min(500, Math.max(1, Number(p.get('limit') ?? 100) || 100))
    const start = decode(p.get('cursor'))
    if (start < 0) return err(422, 'invalid', 'malformed cursor', 'cursor')

    if (p.get('source') === 'build') {
      if (p.get('stream') || p.get('instance') || p.get('node')) return err(422, 'invalid', 'runtime-only filter', 'stream')
      const deps = deployments()
        .filter((d) => d.service_id === svc && d.environment_id === env)
        .filter((d) => Date.parse(d.created_at) >= from && Date.parse(d.created_at) < to)
        .sort((a, b) => b.created_at.localeCompare(a.created_at))
      const items: BuildLogHit[] = []
      const lines = ['==> Build', 'Resolving dependencies', 'npm WARN deprecated inflight@1.0.6', 'npm ERR! missing script: build', 'Step 4/9 : RUN npm ci', 'Build finished in 41s']
      let k = start
      for (; k < deps.length && items.length < limit; k++) {
        lines.forEach((line, n) => {
          const mm = match(line)
          if (mm) items.push({ deployment_id: deps[k]!.id, line_no: n + 1, at: deps[k]!.created_at, line, ...(q ? { matches: mm } : {}) })
        })
      }
      return json(200, { items, next: k < deps.length ? encode(k) : '', scanned: k - start, partial: false, retention_days: RETENTION_DAYS })
    }

    const stream = p.get('stream')
    if (stream && stream !== 'stdout' && stream !== 'stderr') return err(422, 'invalid', 'stream must be stdout or stderr', 'stream')
    const ins = insOf(svc, env)
    const items: RuntimeLogHit[] = []
    const n = total()
    let i = start
    let scanned = 0
    for (; i < n && items.length < limit && scanned < SCAN_LIMIT; i++) {
      const l = lineAt(ins, i, svc, env)
      const at = Date.parse(l.at)
      if (at >= to) continue
      if (at < from) {
        i = n
        break
      }
      scanned++
      if (stream && l.stream !== stream) continue
      if (p.get('instance') && l.instance_id !== p.get('instance')) continue
      if (p.get('node') && l.node_id !== p.get('node')) continue
      const mm = match(l.line)
      if (!mm) continue
      items.push(q ? { ...l, matches: mm } : l)
    }
    const more = i < n
    return json(200, { items, next: more ? encode(i) : '', scanned, partial: more && items.length < limit, retention_days: RETENTION_DAYS })
  })

  on('GET', '/orgs/:org/services/:s/logs/context', async (m, _b, url) => {
    await slow()
    if (mode() === 'off') return err(503, 'unavailable', 'log history is disabled')
    const svc = m[2]!
    const env = envOf(svc, url)
    const id = Number(url.searchParams.get('id'))
    const idx = 1_000_000 - id
    if (!Number.isInteger(idx) || idx < 0 || idx >= total()) return err(404, 'not_found', 'log line not found')
    const clamp = (v: string | null) => Math.min(200, Math.max(0, Number(v ?? 25) || 0))
    const before = clamp(url.searchParams.get('before')), after = clamp(url.searchParams.get('after'))
    const ins = insOf(svc, env)
    const hit = lineAt(ins, idx, svc, env)
    // Same instance only: walk the global sequence and keep that instance's lines.
    const older: RuntimeLogHit[] = [], newer: RuntimeLogHit[] = []
    for (let k = idx + 1; k < total() && older.length < before; k++) {
      const l = lineAt(ins, k, svc, env)
      if (l.instance_id === hit.instance_id) older.push(l)
    }
    for (let k = idx - 1; k >= 0 && newer.length < after; k--) {
      const l = lineAt(ins, k, svc, env)
      if (l.instance_id === hit.instance_id) newer.push(l)
    }
    return json(200, { items: [...older.reverse(), hit, ...newer], anchor: id })
  })

  // ---------- drains ----------
  const ago = (min: number) => new Date(Date.now() - min * 60_000).toISOString()
  const ZERO = '0001-01-01T00:00:00Z'
  const drainMode = flag('drains', 'default')
  const values = new Map<string, Map<string, string>>()
  const drains: LogDrain[] =
    drainMode === 'empty'
      ? []
      : [
          {
            id: 'ldr_grafana', name: 'Grafana Cloud', protocol: 'http',
            endpoint: 'https://otlp-gateway-prod-eu-west-2.grafana.net/otlp/v1/logs',
            headers: [{ name: 'Authorization', last4: 'Zw==' }], project_ids: [], include_build_logs: true, enabled: true,
            created_by: 'usr_lin', created_at: ago(60 * 24 * 12), updated_at: ago(60 * 24 * 2),
            status: { last_success_at: ago(0.3), last_error_at: ago(60 * 26), last_error_class: 'timeout', sent: 182_344, dropped: 0, failed: 12, queued: 3 },
          },
          {
            id: 'ldr_collector', name: 'Self-hosted collector', protocol: 'grpc',
            endpoint: 'https://collector.example.net:4317',
            headers: [{ name: 'X-Scope-OrgID', last4: '' }, { name: 'Authorization', last4: 'k9Qa' }], project_ids: ['prj_shop'], include_build_logs: false, enabled: true,
            created_by: 'usr_lin', created_at: ago(60 * 24 * 3), updated_at: ago(60 * 5),
            status: { last_success_at: ago(60 * 7), last_error_at: ago(1.5), last_error_class: 'auth', sent: 4_210, dropped: 318, failed: 961, queued: 0 },
          },
          {
            id: 'ldr_paused', name: 'Archive (paused)', protocol: 'http',
            endpoint: 'https://logs.archive.example.org/v1/logs',
            headers: [], project_ids: ['prj_blog', 'prj_internal', 'prj_shop'], include_build_logs: false, enabled: false,
            created_by: 'usr_lin', created_at: ago(60 * 24 * 40), updated_at: ago(60 * 24 * 40),
            status: { last_success_at: ZERO, last_error_at: ZERO, last_error_class: '', sent: 0, dropped: 0, failed: 0, queued: 0 },
          },
        ]
  values.set('ldr_grafana', new Map([['authorization', 'Basic MTIzNDU2OmdsY19leUpvSWpvaU1USXpORFUySW4wPQ==Zw==']]))
  values.set('ldr_collector', new Map([['x-scope-orgid', 'tenant'], ['authorization', 'Bearer abcdefghij0123456789k9Qa']]))

  const RESERVED = /^(host|content-type|content-length|content-encoding|transfer-encoding|connection|user-agent|cookie|te|upgrade|grpc-.*|proxy-.*)$/i
  const last4 = (v: string) => (v.length >= 20 ? v.slice(-4) : v.length >= 12 ? v.slice(-2) : '')
  const host = (u: string) => {
    try {
      return new URL(u).host.toLowerCase()
    } catch {
      return ''
    }
  }

  function validate(b: LogDrainInput, existing?: LogDrain): Response | { endpoint: string; vals: Map<string, string> } {
    if (!b?.name?.trim() || b.name.length > 64) return err(422, 'invalid', 'name is required (1–64 characters)', 'name')
    if (drains.some((d) => d.id !== existing?.id && d.name.toLowerCase() === b.name.trim().toLowerCase())) return err(409, 'conflict', 'a log drain with this name already exists')
    if (!existing && drains.length >= 10) return err(422, 'invalid', 'an organization can have at most 10 log drains', 'name')
    const protocol = b.protocol ?? 'http'
    if (protocol !== 'http' && protocol !== 'grpc') return err(422, 'invalid', 'protocol must be http or grpc', 'protocol')
    let u: URL
    try {
      u = new URL(b.endpoint)
    } catch {
      return err(422, 'invalid', 'endpoint must be an https:// URL', 'endpoint')
    }
    if (u.protocol !== 'https:') return err(422, 'invalid', 'endpoint must be an https:// URL', 'endpoint')
    if (u.username || u.password || u.hash) return err(422, 'invalid', 'endpoint must not contain credentials or a fragment', 'endpoint')
    const h = u.hostname
    if (/^(localhost|127\.|10\.|192\.168\.|172\.(1[6-9]|2\d|3[01])\.|169\.254\.|100\.6[4-9]\.)/.test(h) || h.endsWith('.internal') || h.endsWith('.local'))
      return err(422, 'invalid', 'the endpoint resolves to a private, loopback, link-local or mesh address', 'endpoint')
    if (h.includes('nxdomain')) return err(422, 'invalid', `the endpoint host ${h} does not resolve`, 'endpoint')
    if (protocol === 'grpc' && u.pathname !== '/' && u.pathname !== '') return err(422, 'invalid', 'an OTLP/gRPC endpoint has no path', 'endpoint')
    const endpoint = protocol === 'http' && (u.pathname === '/' || u.pathname === '') ? `${u.origin}/v1/logs` : u.toString()
    const headers = b.headers ?? []
    if (headers.length > 16) return err(422, 'invalid', 'at most 16 headers', 'headers')
    const old = (existing && values.get(existing.id)) ?? new Map<string, string>()
    const moved = !!existing && (existing.protocol !== protocol || host(existing.endpoint) !== host(endpoint))
    const vals = new Map<string, string>()
    for (const [i, hd] of headers.entries()) {
      const name = (hd.name ?? '').trim()
      if (!/^[!#$%&'*+\-.^_`|~0-9A-Za-z]{1,128}$/.test(name)) return err(422, 'invalid', 'header names are HTTP tokens of at most 128 characters', `headers[${i}].name`)
      if (RESERVED.test(name)) return err(422, 'invalid', `${name} is set by Berth and cannot be overridden`, `headers[${i}].name`)
      if (vals.has(name.toLowerCase())) return err(422, 'invalid', 'header names must be unique', `headers[${i}].name`)
      if (hd.value === undefined || hd.value === null) {
        if (!existing || !old.has(name.toLowerCase())) return err(422, 'invalid', 'a value is required', `headers[${i}].value`)
        if (moved) return err(422, 'invalid', 're-enter header values when the endpoint host or protocol changes', `headers[${i}].value`)
        vals.set(name.toLowerCase(), old.get(name.toLowerCase())!)
      } else {
        if (!hd.value || hd.value.length > 4096 || /[\r\n\0]/.test(hd.value)) return err(422, 'invalid', 'values are 1–4096 characters without line breaks', `headers[${i}].value`)
        vals.set(name.toLowerCase(), hd.value)
      }
    }
    const known = new Set(projectIds())
    if ((b.project_ids ?? []).some((p) => !known.has(p))) return err(422, 'invalid', 'unknown project', 'project_ids')
    return { endpoint, vals }
  }

  const view = (d: LogDrain) => d
  on('GET', '/orgs/:org/log-drains', async () => {
    if (drainMode === 'error') return err(500, 'internal', 'internal error')
    return json(200, { items: drains.map(view), next: '' })
  })
  on('GET', '/orgs/:org/log-drains/:id', (m) => {
    const d = drains.find((x) => x.id === m[2])
    return d ? json(200, view(d)) : err(404, 'not_found', 'log drain not found')
  })
  on('POST', '/orgs/:org/log-drains', (_m, b: LogDrainInput) => {
    const v = validate(b)
    if (v instanceof Response) return v
    const now = new Date().toISOString()
    const d: LogDrain = {
      id: `ldr_${Math.random().toString(36).slice(2, 10)}`, name: b.name.trim(), protocol: b.protocol ?? 'http', endpoint: v.endpoint,
      headers: b.headers.map((h) => ({ name: h.name.trim(), last4: last4(v.vals.get(h.name.trim().toLowerCase()) ?? '') })),
      project_ids: b.project_ids ?? [], include_build_logs: !!b.include_build_logs, enabled: b.enabled ?? true,
      created_by: 'usr_lin', created_at: now, updated_at: now,
      status: { last_success_at: ZERO, last_error_at: ZERO, last_error_class: '', sent: 0, dropped: 0, failed: 0, queued: 0 },
    }
    values.set(d.id, v.vals)
    drains.push(d)
    return json(201, view(d))
  })
  on('PUT', '/orgs/:org/log-drains/:id', (m, b: LogDrainInput) => {
    const d = drains.find((x) => x.id === m[2])
    if (!d) return err(404, 'not_found', 'log drain not found')
    const v = validate(b, d)
    if (v instanceof Response) return v
    Object.assign(d, {
      name: b.name.trim(), protocol: b.protocol ?? 'http', endpoint: v.endpoint,
      headers: b.headers.map((h) => ({ name: h.name.trim(), last4: last4(v.vals.get(h.name.trim().toLowerCase()) ?? '') })),
      project_ids: b.project_ids ?? [], include_build_logs: !!b.include_build_logs, enabled: b.enabled ?? d.enabled, updated_at: new Date().toISOString(),
    })
    values.set(d.id, v.vals)
    return json(200, view(d))
  })
  on('DELETE', '/orgs/:org/log-drains/:id', (m) => {
    const i = drains.findIndex((x) => x.id === m[2])
    if (i < 0) return err(404, 'not_found', 'log drain not found')
    drains.splice(i, 1)
    values.delete(m[2]!)
    return new Response(null, { status: 204 })
  })
  on('POST', '/orgs/:org/log-drains/:id/test', async (m) => {
    const d = drains.find((x) => x.id === m[2])
    if (!d) return err(404, 'not_found', 'log drain not found')
    await new Promise((r) => setTimeout(r, 600))
    const now = new Date().toISOString()
    // The collector fixture keeps failing auth until its Authorization value is replaced.
    const badAuth = d.id === 'ldr_collector' && values.get(d.id)?.get('authorization') === 'Bearer abcdefghij0123456789k9Qa'
    if (badAuth || host(d.endpoint).includes('fail')) {
      d.status = { ...d.status, last_error_at: now, last_error_class: 'auth', failed: d.status.failed + 1 }
      return json(200, { ok: false, error_class: 'auth', status_code: 401 })
    }
    if (host(d.endpoint).includes('timeout')) {
      d.status = { ...d.status, last_error_at: now, last_error_class: 'timeout', failed: d.status.failed + 1 }
      return json(200, { ok: false, error_class: 'timeout' })
    }
    d.status = { ...d.status, last_success_at: now, sent: d.status.sent + 1 }
    return json(200, { ok: true })
  })
}
