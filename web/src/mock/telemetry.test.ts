import { describe, expect, it } from 'vitest'
import { telemetryText } from '@/i18n/telemetry'
import { installTelemetryMock } from './telemetry'

function setup(opts: { admin?: boolean; role?: string } = {}) {
  type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
  const routes: { method: string; re: RegExp; handler: Handler }[] = []
  const json = (status: number, body: unknown) =>
    new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })
  const err = (status: number, code: string, message: string, field?: string) =>
    json(status, { error: { code, message, field } })
  installTelemetryMock({
    on: (method, pattern, handler) =>
      routes.push({ method, re: new RegExp(`^${pattern.replace(/:\w+/g, '([^/]+)')}$`), handler }),
    json,
    err,
    admin: () => opts.admin ?? true,
    role: () => opts.role ?? 'owner',
  })

  const raw = async (method: string, path: string, body?: unknown) => {
    const url = new URL(path, 'https://panel.test')
    const route = routes.find((r) => r.method === method && r.re.test(url.pathname))
    if (!route) throw new Error(`no route ${method} ${path}`)
    return route.handler(url.pathname.match(route.re)!, body, url)
  }

  const call = async (method: string, path: string, body?: unknown) => {
    const res = await raw(method, path, body)
    const text = await res.text()
    return { status: res.status, body: text ? JSON.parse(text) : undefined }
  }

  return { call, raw }
}

describe('telemetry mock contract', () => {
  it('enforces admin RBAC and bounds on /platform/telemetry', async () => {
    const nonAdmin = setup({ admin: false })
    expect((await nonAdmin.call('GET', '/platform/telemetry')).status).toBe(403)
    expect((await nonAdmin.call('PUT', '/platform/telemetry', {})).status).toBe(403)

    const { call } = setup({ admin: true })
    const initial = await call('GET', '/platform/telemetry')
    expect(initial.status).toBe(200)
    expect(initial.body.settings.edge_hot_days).toBe(30)
    expect(initial.body.settings.cold_archive.retention_days).toBe(365)

    // Invalid bounds mirror internal/core/telemetry.go
    const badHot = await call('PUT', '/platform/telemetry', {
      ...initial.body.settings,
      edge_hot_days: 3,
    })
    expect(badHot.status).toBe(422)

    const badCold = await call('PUT', '/platform/telemetry', {
      ...initial.body.settings,
      cold_archive: { ...initial.body.settings.cold_archive, retention_days: 30 },
    })
    expect(badCold.status).toBe(422)

    // S3 mode requires endpoint, bucket, and credentials; saves last4 only
    const missingCreds = await call('PUT', '/platform/telemetry', {
      ...initial.body.settings,
      cold_archive: {
        ...initial.body.settings.cold_archive,
        mode: 's3',
        s3: { ...initial.body.settings.cold_archive.s3, endpoint: 'https://r2.example.com', bucket: 'berth-cold' },
      },
    })
    expect(missingCreds.status).toBe(422)

    const saved = await call('PUT', '/platform/telemetry', {
      ...initial.body.settings,
      cold_archive: {
        ...initial.body.settings.cold_archive,
        mode: 's3',
        s3: { ...initial.body.settings.cold_archive.s3, endpoint: 'https://r2.example.com', bucket: 'berth-cold' },
      },
      s3_access_key: 'AKIAEXAMPLE123459988',
      s3_secret_key: 'super-secret-value',
    })
    expect(saved.status).toBe(200)
    expect(saved.body.settings.cold_archive.s3.credentials_configured).toBe(true)
    expect(saved.body.settings.cold_archive.s3.access_key_last4).toBe('9988')
    expect(JSON.stringify(saved.body)).not.toContain('super-secret-value')

    // Changing bucket without re-entering credentials is also rejected.
    const bucketBypass = await call('PUT', '/platform/telemetry', {
      ...saved.body.settings,
      cold_archive: {
        ...saved.body.settings.cold_archive,
        s3: { ...saved.body.settings.cold_archive.s3, bucket: 'other-bucket' },
      },
    })
    expect(bucketBypass.status).toBe(422)

    // Invalid S3 region/prefix characters are rejected.
    const badRegion = await call('PUT', '/platform/telemetry', {
      ...saved.body.settings,
      cold_archive: {
        ...saved.body.settings.cold_archive,
        s3: { ...saved.body.settings.cold_archive.s3, region: 'us/east-1' },
      },
    })
    expect(badRegion.status).toBe(422)

    const badPrefix = await call('PUT', '/platform/telemetry', {
      ...saved.body.settings,
      cold_archive: {
        ...saved.body.settings.cold_archive,
        s3: { ...saved.body.settings.cold_archive.s3, prefix: '../escape' },
      },
    })
    expect(badPrefix.status).toBe(422)

    // Changing endpoint (even via a two-PUT pause -> repoint) requires re-entering credentials.
    const paused = await call('PUT', '/platform/telemetry', {
      ...saved.body.settings,
      cold_archive: {
        ...saved.body.settings.cold_archive,
        mode: 'local',
        s3: { ...saved.body.settings.cold_archive.s3, endpoint: '', bucket: '' },
      },
    })
    expect(paused.status).toBe(200)
    const bypass = await call('PUT', '/platform/telemetry', {
      ...paused.body.settings,
      cold_archive: {
        ...paused.body.settings.cold_archive,
        mode: 's3',
        s3: { ...paused.body.settings.cold_archive.s3, endpoint: 'https://attacker.example.com', bucket: 'berth-cold' },
      },
    })
    expect(bypass.status).toBe(422)
  })

  it('lists archives, handles lookup JSON and Parquet downloads, and enforces export RBAC', async () => {
    const { call, raw } = setup({ role: 'owner' })
    const list = await call('GET', '/orgs/org_harbor/telemetry/archives?dataset=otel-traces')
    expect(list.status).toBe(200)
    expect(list.body.items.length).toBeGreaterThan(0)
    const day = list.body.items[0].day_utc as string

    const lookup = await call('POST', '/orgs/org_harbor/telemetry/archives/export', {
      dataset: 'otel-traces',
      day_utc: day,
      trace_id: '4bf92f3577b34da6a3ce929d0e0e4736',
    })
    expect(lookup.status).toBe(200)
    expect(lookup.body.items[0].trace_id).toBe('4bf92f3577b34da6a3ce929d0e0e4736')
    expect(lookup.body.items[0].started_at_ns).toBeGreaterThan(0)

    const badWafLookup = await call('POST', '/orgs/org_harbor/telemetry/archives/export', {
      dataset: 'waf-events',
      day_utc: day,
      trace_id: '4bf92f3577b34da6a3ce929d0e0e4736',
    })
    expect(badWafLookup.status).toBe(422)

    const badPart = await call('POST', '/orgs/org_harbor/telemetry/archives/export', {
      dataset: 'otel-traces',
      day_utc: day,
      part: 'part-9999.parquet.berth',
    })
    expect(badPart.status).toBe(404)

    const dl = await raw('POST', '/orgs/org_harbor/telemetry/archives/export', {
      dataset: 'otel-traces',
      day_utc: day,
    })
    expect(dl.status).toBe(200)
    expect(dl.headers.get('Content-Type')).toBe('application/vnd.apache.parquet')
    expect(await dl.text()).toContain('PAR1')

    const viewer = setup({ role: 'viewer' })
    const denied = await viewer.call('POST', '/orgs/org_harbor/telemetry/archives/export', {
      dataset: 'otel-traces',
      day_utc: day,
    })
    expect(denied.status).toBe(403)
  })

  it('serves 7d..3y WAF daily trend rollups and rejects invalid ranges', async () => {
    const { call } = setup()
    const res = await call('GET', '/orgs/org_harbor/projects/prj_shop/waf/trend?range=3y')
    expect(res.status).toBe(200)
    expect(res.body.range).toBe('3y')
    expect(res.body.items.length).toBe(1095 * 2)

    const bad = await call('GET', '/orgs/org_harbor/projects/prj_shop/waf/trend?range=5y')
    expect(bad.status).toBe(422)
  })

  it('keeps identical translation keys across all 4 languages', () => {
    const baseKeys = Object.keys(telemetryText.en).sort()
    for (const lang of ['zh', 'ja', 'es'] as const) {
      expect(Object.keys(telemetryText[lang]).sort()).toEqual(baseKeys)
    }
  })

  it('round-trips HLL precision, raw_ingest, duckdb_query, install, compact, and DuckDB queries', async () => {
    const { call } = setup({ admin: true, role: 'owner' })

    const initial = await call('GET', '/platform/telemetry')
    expect(initial.status).toBe(200)
    expect(initial.body.settings.edge_hll_precision).toBe(14)
    expect(initial.body.settings.raw_ingest.enabled).toBe(true)
    expect(initial.body.settings.duckdb_query.enabled).toBe(true)
    expect(initial.body.duckdb.version).toBe('v2.0.1')

    const inst = await call('POST', '/platform/telemetry/duckdb/install')
    expect(inst.status).toBe(200)
    expect(inst.body.installed).toBe(true)

    const archives = await call('GET', '/orgs/org_harbor/telemetry/archives?dataset=edge-events')
    expect(archives.status).toBe(200)
    expect(archives.body.items.length).toBeGreaterThanOrEqual(3)

    const compact = await call('POST', '/orgs/org_harbor/telemetry/compact')
    expect(compact.status).toBe(200)
    expect(compact.body.groups_compacted).toBe(1)
    expect(compact.body.source_parts_merged).toBe(2)

    const qSummary = await call('POST', '/orgs/org_harbor/telemetry/query', {
      dataset: 'edge-events',
      mode: 'summary',
    })
    expect(qSummary.status).toBe(200)
    expect(qSummary.body.rows[0].unique_visitors).toBeGreaterThan(1_000_000)

    const qBreak = await call('POST', '/orgs/org_harbor/telemetry/query', {
      dataset: 'edge-events',
      mode: 'breakdown',
      group_by: 'route_key',
    })
    expect(qBreak.status).toBe(200)
    expect(qBreak.body.rows.length).toBeGreaterThan(0)
    expect(qBreak.body.rows[0].group_key).toBe('/')
  })
})
