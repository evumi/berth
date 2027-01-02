import { describe, expect, it } from 'vitest'
import {
  fmtPercent,
  groupRules,
  incidentDurationMs,
  monitorErrorField,
  monitorForm,
  monitorInput,
  monitorsForHost,
  ruleForm,
  ruleParams,
  ruleScope,
  sparklinePath,
  uptimeBars,
  validateMonitorForm,
  validateRuleForm,
  type AlertKindInfo,
  type AlertRule,
  type UptimeMonitor,
} from './alerts'

const crash: AlertKindInfo = {
  kind: 'crash_loop', event: 'container.crash_loop', threshold: { min: 1, max: 100, default: 3, integer: true, unit: 'count' },
  window: { min: 60, max: 3600, default: 300 }, min_requests: null, default_enabled: true, scopable: true,
}
const http: AlertKindInfo = {
  kind: 'http_5xx', event: 'service.http_errors', threshold: { min: 0.1, max: 100, default: 5, integer: false, unit: 'percent' },
  window: { min: 60, max: 3600, default: 300 }, min_requests: { min: 1, max: 1_000_000, default: 100 }, default_enabled: false, scopable: true,
}
const edge: AlertKindInfo = { kind: 'edge_no_backend', event: 'service.edge_no_backend', threshold: null, window: { min: 15, max: 3600, default: 30, step: 15, integer: true }, min_requests: null, default_enabled: true, scopable: true }
const oom: AlertKindInfo = { kind: 'oom', event: 'container.oom', threshold: null, window: { min: 60, max: 86400, default: 600 }, min_requests: null, default_enabled: true, scopable: true }
const uptime: AlertKindInfo = { kind: 'uptime', event: 'uptime.down', threshold: null, window: null, min_requests: null, default_enabled: true, scopable: true }

function rule(p: Partial<AlertRule>): AlertRule {
  return {
    id: 'alr', kind: 'crash_loop', event: '', project_id: '', service_id: '', environment_id: '', enabled: true, builtin: false,
    threshold: 3, window_seconds: 300, min_requests: 0, repeat_seconds: 0, created_at: '2026-11-01T00:00:00Z', updated_at: '2026-11-01T00:00:00Z', ...p,
  }
}

const wafBan: AlertKindInfo = { kind: 'waf_ban', event: 'service.waf_ban', threshold: { min: 1, max: 1000, default: 1, integer: true, unit: 'count' }, window: null, min_requests: null, default_enabled: true, scopable: true }

describe('waf_ban rule form', () => {
  it('has a count threshold of 1 to 1000 and no window', () => {
    const f = ruleForm(wafBan)
    expect(f.threshold).toBe('1')
    expect(validateRuleForm(wafBan, f)).toEqual({})
    expect(validateRuleForm(wafBan, { ...f, threshold: '1001' })).toEqual({ threshold: 'range' })
    expect(ruleParams(wafBan, f)).not.toHaveProperty('window_seconds')
  })
})

describe('rule scopes and grouping', () => {
  it('names the scope from the ids it carries', () => {
    expect(ruleScope(rule({}))).toBe('org')
    expect(ruleScope(rule({ project_id: 'prj' }))).toBe('project')
    expect(ruleScope(rule({ service_id: 'svc' }))).toBe('service')
    expect(ruleScope(rule({ service_id: 'svc', environment_id: 'env' }))).toBe('service_env')
  })

  it('groups by the API kind order, base first, overrides broadest first', () => {
    const rules = [
      rule({ id: 'env', service_id: 's', environment_id: 'e' }),
      rule({ id: 'base', builtin: true }),
      rule({ id: 'prj', project_id: 'p' }),
      rule({ id: 'oom', kind: 'oom', builtin: true }),
      rule({ id: 'svc', service_id: 's' }),
      rule({ id: 'stray', kind: 'gone' }),
    ]
    const groups = groupRules([oom, crash, uptime], rules)
    expect(groups.map((g) => g.info.kind)).toEqual(['oom', 'crash_loop', 'uptime'])
    expect(groups[1]!.base?.id).toBe('base')
    expect(groups[1]!.overrides.map((r) => r.id)).toEqual(['prj', 'svc', 'env'])
    expect(groups[2]!.base).toBeUndefined()
  })
})

describe('rule form', () => {
  it('edits windows that may be under a minute in seconds', () => {
    expect(ruleForm(edge)).toMatchObject({ window: '30' })
    expect(validateRuleForm(edge, { ...ruleForm(edge), window: '14' })).toEqual({ window_seconds: 'range' })
    expect(validateRuleForm(edge, { ...ruleForm(edge), window: '15' })).toEqual({})
    expect(validateRuleForm(edge, { ...ruleForm(edge), window: '20' })).toEqual({ window_seconds: 'step' })
    expect(ruleParams(edge, { ...ruleForm(edge), window: '45' }).window_seconds).toBe(45)
  })

  it('starts from the rule, else the kind defaults, with the window in minutes', () => {
    expect(ruleForm(http)).toEqual({ enabled: true, threshold: '5', window: '5', minRequests: '100', repeat: 0 })
    expect(ruleForm(crash, rule({ threshold: 7, window_seconds: 600, repeat_seconds: 3600, enabled: false }))).toEqual({ enabled: false, threshold: '7', window: '10', minRequests: '', repeat: 3600 })
  })

  it('checks bounds, whole numbers and whole minutes', () => {
    const f = ruleForm(crash)
    expect(validateRuleForm(crash, f)).toEqual({})
    expect(validateRuleForm(crash, { ...f, threshold: '2.5' })).toEqual({ threshold: 'integer' })
    expect(validateRuleForm(crash, { ...f, threshold: '101' })).toEqual({ threshold: 'range' })
    expect(validateRuleForm(crash, { ...f, threshold: '' })).toEqual({ threshold: 'required' })
    expect(validateRuleForm(crash, { ...f, window: '61' })).toEqual({ window_seconds: 'range' })
    expect(validateRuleForm(crash, { ...f, window: '1.5' })).toEqual({ window_seconds: 'integer' })
    expect(validateRuleForm(http, { ...ruleForm(http), threshold: '0.5' })).toEqual({})
    expect(validateRuleForm(http, { ...ruleForm(http), minRequests: '0' })).toEqual({ min_requests: 'range' })
  })

  it('sends only the parameters the kind has', () => {
    expect(ruleParams(crash, ruleForm(crash))).toEqual({ enabled: true, repeat_seconds: 0, threshold: 3, window_seconds: 300 })
    expect(ruleParams(oom, ruleForm(oom))).toEqual({ enabled: true, repeat_seconds: 0, window_seconds: 600 })
    expect(ruleParams(uptime, { ...ruleForm(uptime), enabled: false, repeat: 14400 })).toEqual({ enabled: false, repeat_seconds: 14400 })
    expect(ruleParams(http, ruleForm(http))).toMatchObject({ threshold: 5, window_seconds: 300, min_requests: 100 })
  })
})

describe('incidents', () => {
  it('measures resolved incidents to their end and firing ones to now', () => {
    expect(incidentDurationMs({ started_at: '2026-11-06T10:00:00Z', resolved_at: '2026-11-06T10:25:00Z' })).toBe(25 * 60_000)
    expect(incidentDurationMs({ started_at: '2026-11-06T10:00:00Z', resolved_at: null }, Date.parse('2026-11-06T11:00:00Z'))).toBe(3600_000)
  })
})

describe('monitor form', () => {
  it('uses the contract defaults', () => {
    const f = monitorForm()
    expect(f).toMatchObject({ method: 'GET', interval: 60, timeout: '10', statusMin: '200', statusMax: '399', failures: '3', enabled: true, keyword: '' })
    expect(validateMonitorForm({ ...f, url: 'https://shop.example.com/' })).toEqual({})
  })

  it('rejects what the API would reject before sending', () => {
    const f = { ...monitorForm(), url: 'https://shop.example.com/' }
    expect(validateMonitorForm({ ...f, url: '' }).url).toBe('required')
    expect(validateMonitorForm({ ...f, url: 'shop.example.com' }).url).toBe('url')
    expect(validateMonitorForm({ ...f, url: 'ftp://shop.example.com/' }).url).toBe('url')
    expect(validateMonitorForm({ ...f, url: 'https://user:pw@shop.example.com/' }).url).toBe('credentials')
    expect(validateMonitorForm({ ...f, url: 'https://x.dev/' + 'a'.repeat(2048) }).url).toBe('too_long')
    expect(validateMonitorForm({ ...f, interval: 30, timeout: '30' }).timeout_seconds).toBe('timeout')
    expect(validateMonitorForm({ ...f, timeout: '0' }).timeout_seconds).toBe('range')
    expect(validateMonitorForm({ ...f, statusMin: '400', statusMax: '300' }).status_min).toBe('status_order')
    expect(validateMonitorForm({ ...f, statusMax: '600' }).status_max).toBe('range')
    expect(validateMonitorForm({ ...f, method: 'HEAD', keyword: 'ok' }).keyword).toBe('keyword_head')
    expect(validateMonitorForm({ ...f, keyword: '好'.repeat(86) }).keyword).toBe('too_long')
    expect(validateMonitorForm({ ...f, failures: '11' }).failures_before_alert).toBe('range')
  })

  it('builds the input, linking a service only with its environment', () => {
    const f = { ...monitorForm(), url: ' https://shop.example.com/ ', keyword: 'ok' }
    expect(monitorInput(f)).toEqual({
      name: undefined, url: 'https://shop.example.com/', method: 'GET', interval_seconds: 60, timeout_seconds: 10,
      status_min: 200, status_max: 399, keyword: 'ok', failures_before_alert: 3, enabled: true,
    })
    expect(monitorInput({ ...f, service_id: 'svc', environment_id: 'env' })).toMatchObject({ service_id: 'svc', environment_id: 'env' })
    expect(monitorInput({ ...f, service_id: 'svc' }).service_id).toBeUndefined()
    expect(monitorInput({ ...f, method: 'HEAD' }).keyword).toBe('')
  })

  it('maps server fields onto dialog fields', () => {
    expect(monitorErrorField('url')).toBe('url')
    expect(monitorErrorField('status_min')).toBe('status_min')
    expect(monitorErrorField('method')).toBe('other')
    expect(monitorErrorField(undefined)).toBe('other')
  })
})

describe('monitor display', () => {
  const NOW = Date.parse('2026-11-06T12:10:00Z')
  const mon = (url: string) => ({ url }) as UptimeMonitor

  it('finds monitors by host', () => {
    const ms = [mon('https://Shop.example.com/health'), mon('https://api.example.com/'), mon('not a url')]
    expect(monitorsForHost(ms, 'shop.example.com')).toHaveLength(1)
    expect(monitorsForHost(ms, 'www.example.com')).toHaveLength(0)
  })

  it('never rounds uptime up to 100%', () => {
    expect(fmtPercent(null)).toBe('—')
    expect(fmtPercent(100)).toBe('100%')
    expect(fmtPercent(99.999)).toBe('99.99%')
    expect(fmtPercent(99.5)).toBe('99.50%')
    expect(fmtPercent(0)).toBe('0%')
  })

  it('lays the series out on 48 fixed half-hour slots', () => {
    const bars = uptimeBars(
      [
        { at: '2026-11-06T12:00:00Z', total: 10, ok: 9, avg_latency_ms: 100 },
        { at: '2026-11-06T11:30:00Z', total: 30, ok: 30, avg_latency_ms: 90 },
        { at: '2026-11-04T00:00:00Z', total: 30, ok: 0, avg_latency_ms: 0 },
      ],
      NOW,
    )
    expect(bars).toHaveLength(48)
    expect(bars[47]).toMatchObject({ ratio: 0.9, total: 10 })
    expect(bars[46]).toMatchObject({ ratio: 1, total: 30 })
    expect(bars.filter((b) => b.ratio !== null)).toHaveLength(2)
  })

  it('draws a sparkline only from buckets with successful checks', () => {
    expect(sparklinePath([], 96, 24, NOW)).toBe('')
    expect(sparklinePath([{ at: '2026-11-06T12:00:00Z', total: 5, ok: 0, avg_latency_ms: 0 }], 96, 24, NOW)).toBe('')
    const one = sparklinePath([{ at: '2026-11-06T12:00:00Z', total: 5, ok: 5, avg_latency_ms: 80 }], 96, 24, NOW)
    expect(one).toMatch(/^M0 [\d.]+L96 [\d.]+$/)
    const two = sparklinePath(
      [
        { at: '2026-11-06T00:10:00Z', total: 5, ok: 5, avg_latency_ms: 50 },
        { at: '2026-11-06T12:00:00Z', total: 5, ok: 5, avg_latency_ms: 100 },
      ],
      96, 24, NOW,
    )
    // The slower bucket sits at the top (y = padding).
    expect(two).toMatch(/^M[\d.]+ [\d.]+L[\d.]+ 1\.5$/)
  })
})
