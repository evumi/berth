import { describe, expect, it } from 'vitest'
import { otelStrings } from '@/i18n/otel'
import { capabilityTabs, disablesValkey } from '@/lib/capabilities'
import {
  bearerHeaderValue,
  buildErrorTrendBars,
  buildSpanTree,
  detectOTelProvider,
  EMPTY_OTEL_PROVIDER_AUTH,
  encodeBase64Utf8,
  fmtDurationMs,
  fmtErrorRate,
  getOTelProviderPreset,
  isOtelConfigurableService,
  otelDestBody,
  otelDestBodyWithPreset,
  otelDestFormFrom,
  otelDestOriginChanged,
  otelDestRowsNeedingValue,
  otelRangeWindow,
  serviceOtelActive,
  shortCommitSha,
  unresolvedErrorCount,
  validTraceUrlTemplate,
  type OTelDestination,
  type OTelSpan,
} from '@/lib/otel'
import type { ProjectCapabilities } from '@/lib/types'
import { installOTelMock } from './otel'

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>

function createHarness() {
  const routes: [string, RegExp, Handler][] = []
  const on = (method: string, pattern: string, h: Handler) => {
    routes.push([method, new RegExp('^' + pattern.replace(/:(\w+)/g, '([^/]+)') + '$'), h])
  }
  const json = (status: number, body: unknown) =>
    new Response(body === undefined ? null : JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json' },
    })
  const err = (status: number, code: string, message: string, field?: string) =>
    json(status, { error: { code, message, field } })

  installOTelMock({ on, json, err, flag: (_name, fallback) => fallback })

  async function call(method: string, pathAndQuery: string, body?: unknown) {
    const url = new URL(`https://panel.test${pathAndQuery}`)
    for (const [m, re, h] of routes) {
      if (m !== method) continue
      const match = re.exec(url.pathname)
      if (!match) continue
      const res = await h(match, body, url)
      const text = await res.text()
      return { status: res.status, body: text ? JSON.parse(text) : undefined }
    }
    throw new Error(`No route matched ${method} ${pathAndQuery}`)
  }
  return { call }
}

function deepKeys(o: unknown, p = ''): string[] {
  if (!o || typeof o !== 'object') return [p]
  return Object.entries(o as Record<string, unknown>).flatMap(([k, v]) =>
    typeof v === 'function' ? [`${p}.${k}()`] : deepKeys(v, `${p}.${k}`),
  )
}

function emptyStrings(o: unknown, p = ''): string[] {
  if (typeof o === 'string') return o.trim() ? [] : [p]
  if (!o || typeof o !== 'object') return []
  return Object.entries(o as Record<string, unknown>).flatMap(([k, v]) => emptyStrings(v, `${p}.${k}`))
}

describe('i18n/otel parity', () => {
  it('en, zh, ja, and es have identical keys and no empty strings', () => {
    const enKeys = new Set(deepKeys(otelStrings.en))
    for (const lang of ['zh', 'ja', 'es'] as const) {
      const cur = new Set(deepKeys(otelStrings[lang]))
      expect([...enKeys].filter((k) => !cur.has(k)), `missing in ${lang}`).toEqual([])
      expect([...cur].filter((k) => !enKeys.has(k)), `extra in ${lang}`).toEqual([])
    }
    for (const lang of ['en', 'zh', 'ja', 'es'] as const) {
      expect(emptyStrings(otelStrings[lang]), `empty in ${lang}`).toEqual([])
    }
  })
})

describe('OTel pure helpers', () => {
  it('buildSpanTree computes hierarchy, timing offsets, self time, and critical path', () => {
    const t0 = 1_700_000_000_000_000_000
    const spans: OTelSpan[] = [
      { trace_id: 't1', span_id: 's_child_fast', parent_span_id: 's_root', service_id: 'svc_api', service_name: 'api', environment_id: 'env_1', name: 'db.select', kind: 'client', start_unix_ns: t0 + 10e6, duration_ms: 40, status: 'ok' },
      { trace_id: 't1', span_id: 's_root', service_id: 'svc_web', service_name: 'web', environment_id: 'env_1', name: 'POST /checkout', kind: 'server', start_unix_ns: t0, duration_ms: 500, status: 'error' },
      { trace_id: 't1', span_id: 's_child_slow', parent_span_id: 's_root', service_id: 'svc_worker', service_name: 'worker', environment_id: 'env_1', name: 'stripe.charge', kind: 'client', start_unix_ns: t0 + 60e6, duration_ms: 420, status: 'error' },
    ]
    const model = buildSpanTree(spans)
    expect(model.rows.map((r) => r.span.span_id)).toEqual(['s_root', 's_child_fast', 's_child_slow'])
    expect(model.rows.map((r) => r.depth)).toEqual([0, 1, 1])
    expect(model.rows[0]!.critical).toBe(true)
    expect(model.rows[1]!.critical).toBe(false)
    expect(model.rows[2]!.critical).toBe(true)
    expect(Math.round(model.rows[0]!.selfMs)).toBe(40)
    expect(model.serviceColors.size).toBe(3)
  })

  it('serviceOtelActive enforces plugin, eligibility, mode, and preview opt-in', () => {
    const app = { source: { type: 'git' as const } }
    const integration = { source: { type: 'image' as const }, integration: 'evumi' as const }
    const db = { source: { type: 'database' as const } }
    expect(isOtelConfigurableService(app)).toBe(true)
    expect(isOtelConfigurableService(integration)).toBe(true)
    expect(isOtelConfigurableService(db)).toBe(false)
    expect(serviceOtelActive(app, false, true)).toBe(false)
    expect(serviceOtelActive(db, true, true)).toBe(false)
    expect(serviceOtelActive(app, true, true)).toBe(true)
    expect(serviceOtelActive(app, true, false)).toBe(false)
    expect(serviceOtelActive({ ...app, otel: { mode: 'on' } }, true, false)).toBe(true)
    expect(serviceOtelActive({ ...app, otel: { mode: 'off' } }, true, true)).toBe(false)
    expect(serviceOtelActive(app, true, true, 'preview')).toBe(false)
    expect(serviceOtelActive({ ...app, otel: { mode: 'on' } }, true, true, 'preview')).toBe(false)
    expect(serviceOtelActive({ ...app, otel: { mode: 'auto', include_previews: true } }, true, true, 'preview')).toBe(true)
  })

  it('validTraceUrlTemplate accepts only https:// templates (or blank)', () => {
    expect(validTraceUrlTemplate('')).toBe(true)
    expect(validTraceUrlTemplate('https://app.axiom.co/traces/{trace_id}')).toBe(true)
    expect(validTraceUrlTemplate('http://insecure.example/traces/{trace_id}')).toBe(false)
    expect(validTraceUrlTemplate('javascript:alert(1)')).toBe(false)
    expect(validTraceUrlTemplate('data:text/html,<script>')).toBe(false)
  })

  it('otelDestOriginChanged requires header re-entry when host or protocol changes', () => {
    const saved: OTelDestination = {
      id: 'otd_1',
      name: 'Axiom',
      target_type: 'external',
      protocol: 'http',
      endpoint: 'https://api.axiom.co/v1',
      headers: [{ name: 'Authorization', last4: '1234' }],
      signals: ['traces'],
      project_ids: [],
      include_previews: false,
      enabled: true,
      created_at: '2026-01-01T00:00:00Z',
      updated_at: '2026-01-01T00:00:00Z',
      status: { traces_sent: 10, metrics_sent: 0, logs_sent: 0, dropped: 0, failed: 0, queued: 0 },
    }
    const form = otelDestFormFrom(saved)
    expect(otelDestOriginChanged(saved, form)).toBe(false)
    expect(otelDestRowsNeedingValue(saved, form)).toEqual([])
    expect(otelDestBody(form).headers).toEqual([{ name: 'Authorization' }])

    const moved = { ...form, endpoint: 'https://evil.example.com/v1' }
    expect(otelDestOriginChanged(saved, moved)).toBe(true)
    expect(otelDestRowsNeedingValue(saved, moved)).toEqual([0])
  })

  it('assembles vendor preset auth headers, deduplicates Bearer, and preserves saved credentials on edit', () => {
    expect(bearerHeaderValue('xaat-abc')).toBe('Bearer xaat-abc')
    expect(bearerHeaderValue('Bearer xaat-abc')).toBe('Bearer xaat-abc')
    expect(bearerHeaderValue('  bearer   xaat-abc ')).toBe('Bearer xaat-abc')
    expect(encodeBase64Utf8('123456:glc_secret')).toBe('MTIzNDU2OmdsY19zZWNyZXQ=')

    const base = otelDestFormFrom(undefined)

    // Grafana Cloud: encodes instanceId:token into Basic Auth and requires both together
    const grafanaMissing = otelDestBodyWithPreset(
      { ...base, name: 'Grafana Cloud', endpoint: 'https://otlp-gateway-prod-us-east-0.grafana.net/otlp' },
      'grafana',
      { instanceId: '123456', token: '', dataset: '' },
    )
    expect(grafanaMissing.authErrors).toEqual({ token: 'pair_required' })

    const grafanaOk = otelDestBodyWithPreset(
      { ...base, name: 'Grafana Cloud', endpoint: 'https://otlp-gateway-prod-us-east-0.grafana.net/otlp' },
      'grafana',
      { instanceId: '123456', token: 'glc_secret', dataset: '' },
    )
    expect(grafanaOk.authErrors).toEqual({})
    expect(grafanaOk.body.headers).toEqual([
      { name: 'Authorization', value: 'Basic MTIzNDU2OmdsY19zZWNyZXQ=' },
    ])

    // Axiom: strips duplicate Bearer prefix + adds X-Axiom-Dataset + keeps extra headers without duplicating managed ones
    const axiomOk = otelDestBodyWithPreset(
      {
        ...base,
        name: 'Axiom',
        endpoint: 'https://api.axiom.co',
        headers: [
          { key: '1', name: 'Authorization', value: 'stale', replacing: false },
          { key: '2', name: 'X-Axiom-Metrics-Dataset', value: 'metrics-ds', replacing: false },
        ],
      },
      'axiom',
      { instanceId: '', token: 'Bearer xaat-token', dataset: 'berth-traces' },
    )
    expect(axiomOk.authErrors).toEqual({})
    expect(axiomOk.managedCount).toBe(2)
    expect(axiomOk.body.headers).toEqual([
      { name: 'Authorization', value: 'Bearer xaat-token' },
      { name: 'X-Axiom-Dataset', value: 'berth-traces' },
      { name: 'X-Axiom-Metrics-Dataset', value: 'metrics-ds' },
    ])

    // Datadog / Honeycomb / Better Stack / New Relic / SigNoz
    expect(
      otelDestBodyWithPreset(
        { ...base, name: 'Datadog', endpoint: 'https://otlp.datadoghq.eu' },
        'datadog',
        { ...EMPTY_OTEL_PROVIDER_AUTH, token: 'dd-secret' },
      ).body.headers,
    ).toEqual([{ name: 'dd-api-key', value: 'dd-secret' }])

    expect(
      otelDestBodyWithPreset(
        { ...base, name: 'Honeycomb', endpoint: 'https://api.honeycomb.io' },
        'honeycomb',
        { ...EMPTY_OTEL_PROVIDER_AUTH, token: 'hc-key' },
      ).body.headers,
    ).toEqual([{ name: 'x-honeycomb-team', value: 'hc-key' }])

    expect(
      otelDestBodyWithPreset(
        { ...base, name: 'Honeycomb', endpoint: 'https://api.honeycomb.io' },
        'honeycomb',
        { instanceId: '', token: 'hc-key', dataset: 'prod' },
      ).body.headers,
    ).toEqual([
      { name: 'x-honeycomb-team', value: 'hc-key' },
      { name: 'x-honeycomb-dataset', value: 'prod' },
    ])

    expect(
      otelDestBodyWithPreset(
        { ...base, name: 'Better Stack', endpoint: 'https://in-otel.betterstack.com' },
        'betterstack',
        { ...EMPTY_OTEL_PROVIDER_AUTH, token: 'bs-src-tok' },
      ).body.headers,
    ).toEqual([{ name: 'Authorization', value: 'Bearer bs-src-tok' }])

    expect(
      otelDestBodyWithPreset(
        { ...base, name: 'New Relic', endpoint: 'https://otlp.nr-data.net' },
        'newrelic',
        { ...EMPTY_OTEL_PROVIDER_AUTH, token: 'nr-license' },
      ).body.headers,
    ).toEqual([{ name: 'api-key', value: 'nr-license' }])

    expect(
      otelDestBodyWithPreset(
        { ...base, name: 'SigNoz', endpoint: 'https://ingest.us.signoz.cloud:443' },
        'signoz',
        { ...EMPTY_OTEL_PROVIDER_AUTH, token: 'sz-key' },
      ).body.headers,
    ).toEqual([{ name: 'signoz-ingestion-key', value: 'sz-key' }])

    // Edit mode preserves saved header when auth input is left blank and origin unchanged,
    // and requires re-entry when endpoint host changes.
    const savedDatadog: OTelDestination = {
      id: 'otd_dd',
      name: 'Datadog',
      target_type: 'external',
      protocol: 'http',
      endpoint: 'https://otlp.datadoghq.com',
      headers: [{ name: 'dd-api-key', last4: '9f2a' }],
      signals: ['traces'],
      project_ids: [],
      include_previews: false,
      enabled: true,
      created_at: '2026-01-01T00:00:00Z',
      updated_at: '2026-01-01T00:00:00Z',
      status: { traces_sent: 0, metrics_sent: 0, logs_sent: 0, dropped: 0, failed: 0, queued: 0 },
    }
    expect(detectOTelProvider(savedDatadog)).toBe('datadog')
    expect(detectOTelProvider({ target_type: 'external', endpoint: 'https://otlp-gateway-prod-eu-west-0.grafana.net/otlp', headers: [] })).toBe('grafana')
    expect(detectOTelProvider({ target_type: 'external', endpoint: 'https://api.eu.axiom.co', headers: [] })).toBe('axiom')
    expect(detectOTelProvider({ target_type: 'external', endpoint: 'https://api.eu1.honeycomb.io', headers: [] })).toBe('honeycomb')
    expect(detectOTelProvider({ target_type: 'external', endpoint: 'https://s123.eu-nbg-2.betterstackdata.com', headers: [] })).toBe('betterstack')
    expect(detectOTelProvider({ target_type: 'external', endpoint: 'https://otlp.eu.nr-data.net', headers: [] })).toBe('newrelic')
    expect(detectOTelProvider({ target_type: 'external', endpoint: 'https://ingest.eu.signoz.cloud:443', headers: [] })).toBe('signoz')
    expect(detectOTelProvider({ target_type: 'external', endpoint: 'https://collector.example.com', headers: [] })).toBe('custom')
    expect(detectOTelProvider({ target_type: 'external', endpoint: 'https://collector.example.com', headers: [{ name: 'api-key', last4: '1234' }] })).toBe('custom')
    expect(detectOTelProvider({ target_type: 'service', endpoint: '', headers: [] })).toBe('custom')

    expect(getOTelProviderPreset('axiom').defaultScope).toBe('project')
    expect(getOTelProviderPreset('betterstack').defaultScope).toBe('project')
    expect(getOTelProviderPreset('datadog').defaultScope).toBe('all')
    expect(getOTelProviderPreset('grafana').defaultScope).toBe('all')
    const scopedForm = otelDestFormFrom(undefined, 'prj_alpha')
    expect(scopedForm.allProjects).toBe(false)
    expect(scopedForm.projectIds).toEqual(['prj_alpha'])

    const ddForm = otelDestFormFrom(savedDatadog)
    const keepEdit = otelDestBodyWithPreset(ddForm, 'datadog', EMPTY_OTEL_PROVIDER_AUTH, savedDatadog)
    expect(keepEdit.authErrors).toEqual({})
    expect(keepEdit.body.headers).toEqual([{ name: 'dd-api-key' }])

    const movedRegion = otelDestBodyWithPreset(
      { ...ddForm, endpoint: 'https://otlp.datadoghq.eu' },
      'datadog',
      EMPTY_OTEL_PROVIDER_AUTH,
      savedDatadog,
    )
    expect(movedRegion.authErrors).toEqual({ token: 'reenter' })
  })

  it('formats durations, error rates, ranges, and otel capability tab', () => {
    expect(fmtDurationMs(0.45)).toBe('0.45 ms')
    expect(fmtDurationMs(42.3)).toBe('42.3 ms')
    expect(fmtDurationMs(1450)).toBe('1.45 s')
    expect(fmtErrorRate(0)).toBe('0%')
    expect(fmtErrorRate(0.025)).toBe('2.50%')
    const win = otelRangeWindow('1h', Date.parse('2026-12-01T12:00:00Z'))
    expect(win.from).toBe('2026-12-01T11:00:00.000Z')
    expect(win.to).toBe('2026-12-01T12:00:00.000Z')
    const mid = otelRangeWindow('1h', Date.parse('2026-12-01T12:00:15Z'))
    expect(mid.from).toBe('2026-12-01T11:01:00.000Z')
    expect(mid.to).toBe('2026-12-01T12:01:00.000Z')

    const caps: ProjectCapabilities = {
      cron: { enabled: false },
      kv: { enabled: false },
      queues: { enabled: false },
      alarms: { enabled: false },
      otel: { enabled: true },
      valkey: { status: 'none', memory_limit_mb: 64, used_bytes: 0, members: 1, member_status: [] },
    }
    expect(capabilityTabs(caps)).toEqual(['otel'])
    expect(disablesValkey(caps, 'otel')).toBe(false)
  })
})

describe('OTel mock API contract', () => {
  it('serves platform, project overview, service map, red, env-preview, and traces', async () => {
    const { call } = createHarness()

    const plat = await call('GET', '/plugins/otel')
    expect(plat.status).toBe(200)
    expect(plat.body.settings.enabled).toBe(true)
    expect(plat.body.org_storage.length).toBeGreaterThan(0)

    const ov = await call('GET', '/orgs/org_harbor/projects/prj_shop/otel/overview')
    expect(ov.status).toBe(200)
    expect(ov.body.items.some((i: { service_id: string }) => i.service_id === 'svc_web')).toBe(true)
    expect(ov.body.items.some((i: { service_id: string }) => i.service_id === 'svc_pg')).toBe(false)

    const map = await call('GET', '/orgs/org_harbor/projects/prj_shop/otel/service-map')
    expect(map.status).toBe(200)
    expect(map.body.edges.length).toBeGreaterThan(0)

    const prev = await call('GET', '/orgs/org_harbor/services/svc_web/otel/env-preview')
    expect(prev.status).toBe(200)
    const authVar = prev.body.variables.find((v: { key: string }) => v.key === 'OTEL_EXPORTER_OTLP_HEADERS')
    expect(authVar?.masked).toBe(true)
    const attrsVar = prev.body.variables.find((v: { key: string }) => v.key === 'OTEL_RESOURCE_ATTRIBUTES')
    expect(attrsVar?.value).toContain('deployment.environment.name=')
    expect(attrsVar?.value).toContain('berth.environment=env_shop_prod')
    const samplerVar = prev.body.variables.find((v: { key: string }) => v.key === 'OTEL_TRACES_SAMPLER')
    expect(samplerVar?.value).toBe('parentbased_traceidratio')

    const prevPreview = await call('GET', '/orgs/org_harbor/services/svc_web/otel/env-preview?environment_id=env_shop_pr42')
    expect(prevPreview.status).toBe(200)
    expect(prevPreview.body.active).toBe(false)
    expect(prevPreview.body.reason).toBe('preview_disabled')

    const red = await call('GET', '/orgs/org_harbor/services/svc_web/otel/red')
    expect(red.status).toBe(200)
    expect(red.body.series.length).toBeGreaterThan(0)
    expect(red.body.operations.length).toBeGreaterThan(0)

    const traces = await call('GET', '/orgs/org_harbor/projects/prj_shop/otel/traces?status=error')
    expect(traces.status).toBe(200)
    expect(traces.body.items.length).toBeGreaterThan(0)
    const firstId = traces.body.items[0].trace_id as string

    // Exact operation, exact trace_id, time range, and environment_id filtering match backend semantics.
    const exactOp = await call('GET', '/orgs/org_harbor/projects/prj_shop/otel/traces?operation=POST%20/checkout')
    expect(exactOp.body.items.length).toBe(1)
    const partialOp = await call('GET', '/orgs/org_harbor/projects/prj_shop/otel/traces?operation=check')
    expect(partialOp.body.items.length).toBe(0)
    const partialTrace = await call('GET', `/orgs/org_harbor/projects/prj_shop/otel/traces?trace_id=${firstId.slice(0, 8)}`)
    expect(partialTrace.body.items.length).toBe(0)
    const exactTrace = await call('GET', `/orgs/org_harbor/projects/prj_shop/otel/traces?trace_id=${firstId}`)
    expect(exactTrace.body.items.length).toBe(1)
    const wrongEnv = await call('GET', '/orgs/org_harbor/projects/prj_shop/otel/traces?environment_id=env_shop_pr42')
    expect(wrongEnv.body.items.length).toBe(0)
    const futureWindow = await call('GET', '/orgs/org_harbor/projects/prj_shop/otel/traces?from=2099-01-01T00:00:00Z')
    expect(futureWindow.body.items.length).toBe(0)

    const detail = await call('GET', `/orgs/org_harbor/traces/${firstId}`)
    expect(detail.status).toBe(200)
    expect(detail.body.spans.length).toBeGreaterThan(0)
    expect(detail.body.external_url).toContain(firstId)
  })

  it('enforces destination write-only headers, origin re-entry, and https trace URL validation', async () => {
    const { call } = createHarness()

    const badUrl = await call('POST', '/orgs/org_harbor/otel-destinations', {
      name: 'Bad URL',
      target_type: 'external',
      protocol: 'http',
      endpoint: 'https://collector.example.com',
      headers: [{ name: 'Authorization', value: 'Bearer topsecret-abcd' }],
      signals: ['traces'],
      project_ids: [],
      include_previews: false,
      trace_url_template: 'javascript:alert(1)',
      enabled: true,
    })
    expect(badUrl.status).toBe(422)
    expect(badUrl.body.error.field).toBe('trace_url_template')

    const created = await call('POST', '/orgs/org_harbor/otel-destinations', {
      name: 'Grafana Cloud',
      target_type: 'external',
      protocol: 'http',
      endpoint: 'https://otlp.grafana.net',
      headers: [{ name: 'Authorization', value: 'Bearer topsecret-abcd' }],
      signals: ['traces', 'metrics'],
      project_ids: ['prj_shop'],
      include_previews: false,
      enabled: true,
    })
    expect(created.status).toBe(201)
    expect(created.body.headers).toEqual([{ name: 'Authorization', last4: 'abcd' }])
    expect(JSON.stringify(created.body)).not.toContain('topsecret')

    // Changing endpoint origin without re-entering saved header value must fail with 422.
    const moved = await call('PUT', `/orgs/org_harbor/otel-destinations/${created.body.id}`, {
      name: 'Grafana Cloud',
      target_type: 'external',
      protocol: 'http',
      endpoint: 'https://attacker.example.com',
      headers: [{ name: 'Authorization' }],
      signals: ['traces'],
      project_ids: [],
      include_previews: false,
      enabled: true,
    })
    expect(moved.status).toBe(422)
    expect(moved.body.error.field).toBe('headers[0].value')

    const tested = await call('POST', `/orgs/org_harbor/otel-destinations/${created.body.id}/test`)
    expect(tested.status).toBe(200)
    expect(tested.body.ok).toBe(true)

    const failing = await call('POST', '/orgs/org_harbor/otel-destinations', {
      name: 'Auth Fail',
      target_type: 'external',
      protocol: 'http',
      endpoint: 'https://fail.example.com',
      headers: [],
      signals: ['traces'],
      project_ids: [],
      include_previews: false,
      enabled: true,
    })
    const failTest = await call('POST', `/orgs/org_harbor/otel-destinations/${failing.body.id}/test`)
    expect(failTest.status).toBe(200)
    expect(failTest.body).toEqual({ ok: false, error_class: 'auth', status_code: 401 })
    await call('DELETE', `/orgs/org_harbor/otel-destinations/${failing.body.id}`)

    const del = await call('DELETE', `/orgs/org_harbor/otel-destinations/${created.body.id}`)
    expect(del.status).toBe(204)
  })

  it('supports error tracking helpers and project/service/detail/patch/delete endpoints', async () => {
    const now = Date.UTC(2026, 11, 1, 12, 30, 0)
    const bars24 = buildErrorTrendBars(
      [
        { bucket: new Date(Date.UTC(2026, 11, 1, 12, 0, 0)).toISOString(), count: 7 },
        { bucket: new Date(Date.UTC(2026, 11, 1, 10, 0, 0)).toISOString(), count: 3 },
      ],
      24,
      1,
      now,
    )
    expect(bars24).toHaveLength(24)
    expect(bars24[23]!.count).toBe(7)
    expect(bars24[21]!.count).toBe(3)
    expect(shortCommitSha('f3c91a4b82e7051')).toBe('f3c91a4')
    expect(shortCommitSha('')).toBe('')
    expect(unresolvedErrorCount({ open: 2, regressed: 1, resolved: 4, ignored: 1 })).toBe(3)

    const { call } = createHarness()
    const proj = await call('GET', '/orgs/org_harbor/projects/prj_shop/errors?status=unresolved')
    expect(proj.status).toBe(200)
    expect(proj.body.counts.open).toBe(2)
    expect(proj.body.counts.regressed).toBe(1)
    expect(proj.body.items).toHaveLength(3)

    const svc = await call('GET', '/orgs/org_harbor/services/svc_api/errors?q=deadlock')
    expect(svc.status).toBe(200)
    expect(svc.body.items).toHaveLength(1)
    const issueId = svc.body.items[0].id as string

    const detail = await call('GET', `/orgs/org_harbor/errors/${issueId}`)
    expect(detail.status).toBe(200)
    expect(detail.body.sample_stacktrace).toContain('ReserveStock')
    expect(detail.body.buckets_1h.length).toBeGreaterThan(0)

    // Cross-org access returns 404.
    const cross = await call('GET', `/orgs/org_side/errors/${issueId}`)
    expect(cross.status).toBe(404)

    // Invalid assignee returns 422; valid resolve + unassign succeeds.
    const badAssign = await call('PATCH', `/orgs/org_harbor/errors/${issueId}`, { assigned_to: 'usr_nonexistent' })
    expect(badAssign.status).toBe(422)
    const resolved = await call('PATCH', `/orgs/org_harbor/errors/${issueId}`, { status: 'resolved', assigned_to: '' })
    expect(resolved.status).toBe(200)
    expect(resolved.body.status).toBe('resolved')
    expect(resolved.body.assigned_to).toBe('')

    const del = await call('DELETE', `/orgs/org_harbor/errors/${issueId}`)
    expect(del.status).toBe(204)
    const gone = await call('GET', `/orgs/org_harbor/errors/${issueId}`)
    expect(gone.status).toBe(404)
  })

  it('supports Sentry DSN lifecycle and Source Map CRUD mock endpoints', async () => {
    const { call } = createHarness()

    const initial = await call('GET', '/orgs/org_harbor/services/svc_web/otel/sentry-dsn')
    expect(initial.status).toBe(200)
    expect(initial.body.enabled).toBe(true)
    expect(initial.body.dsn).toContain('/api/v1/sentry/')

    const rotated = await call('POST', '/orgs/org_harbor/services/svc_web/otel/sentry-dsn', {})
    expect(rotated.status).toBe(200)
    expect(rotated.body.enabled).toBe(true)
    expect(rotated.body.project_num).toBe(initial.body.project_num)

    const maps = await call('GET', '/orgs/org_harbor/services/svc_web/otel/sourcemaps')
    expect(maps.status).toBe(200)
    expect(maps.body.items.length).toBeGreaterThanOrEqual(2)

    const uploaded = await call('POST', '/orgs/org_harbor/services/svc_web/otel/sourcemaps', {
      release: 'v2.0.0',
      files: [{ path: 'assets/app.js', map: JSON.stringify({ version: 3, sources: ['src/app.ts'], names: [], mappings: 'AAAA' }) }],
    })
    expect(uploaded.status).toBe(201)
    expect(uploaded.body.items).toHaveLength(1)
    const smId = uploaded.body.items[0].id as string

    const delMap = await call('DELETE', `/orgs/org_harbor/services/svc_web/otel/sourcemaps/${smId}`)
    expect(delMap.status).toBe(204)

    const delDsn = await call('DELETE', '/orgs/org_harbor/services/svc_web/otel/sentry-dsn')
    expect(delDsn.status).toBe(204)
    const disabled = await call('GET', '/orgs/org_harbor/services/svc_web/otel/sentry-dsn')
    expect(disabled.status).toBe(200)
    expect(disabled.body.enabled).toBe(false)
  })
})
