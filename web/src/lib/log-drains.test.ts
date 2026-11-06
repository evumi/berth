import { describe, expect, it } from 'vitest'
import { currentError, drainBody, drainField, drainHealth, endpointOrigin, formFromDrain, originChanged, rowsNeedingValue } from './log-drains'
import type { LogDrain } from './types'

const drain = (patch: Partial<LogDrain> = {}): LogDrain => ({
  id: 'ldr_1',
  name: 'Grafana',
  protocol: 'http',
  endpoint: 'https://otlp.example.com/v1/logs',
  headers: [{ name: 'Authorization', last4: 'Zw==' }],
  project_ids: [],
  include_build_logs: false,
  enabled: true,
  status: { sent: 0, dropped: 0, failed: 0, queued: 0 },
  ...patch,
})

describe('drainHealth', () => {
  it('compares the latest success with the latest error', () => {
    expect(drainHealth(drain())).toBe('never')
    expect(drainHealth(drain({ status: { sent: 1, dropped: 0, failed: 0, queued: 0, last_success_at: '2026-11-06T09:00:00Z' } }))).toBe('ok')
    const failing = drain({ status: { sent: 1, dropped: 0, failed: 2, queued: 0, last_success_at: '2026-11-06T08:00:00Z', last_error_at: '2026-11-06T09:00:00Z', last_error_class: 'auth' } })
    expect(drainHealth(failing)).toBe('failing')
    expect(currentError(failing)).toBe('auth')
    const recovered = drain({ status: { sent: 1, dropped: 0, failed: 2, queued: 0, last_success_at: '2026-11-06T10:00:00Z', last_error_at: '2026-11-06T09:00:00Z', last_error_class: 'auth' } })
    expect(drainHealth(recovered)).toBe('ok')
    expect(currentError(recovered)).toBeUndefined()
    expect(drainHealth(drain({ enabled: false }))).toBe('disabled')
  })
  it('treats the Go zero time as never', () => {
    expect(drainHealth(drain({ status: { sent: 0, dropped: 0, failed: 0, queued: 0, last_success_at: '0001-01-01T00:00:00Z', last_error_at: '0001-01-01T00:00:00Z' } }))).toBe('never')
  })
})

describe('drain form', () => {
  it('starts empty for a new drain with the whole team in scope', () => {
    const f = formFromDrain()
    expect(f).toMatchObject({ name: '', protocol: 'http', headers: [], allProjects: true, enabled: true })
  })
  it('keeps saved header values by omitting them, and sends replacements', () => {
    const f = formFromDrain(drain({ headers: [{ name: 'Authorization', last4: 'Zw==' }, { name: 'X-Tenant', last4: '' }] }))
    f.headers[1] = { ...f.headers[1]!, replacing: true, value: 'tenant-2' }
    f.headers.push({ key: 'n', name: ' X-New ', value: 'v', replacing: false })
    expect(drainBody(f).headers).toEqual([{ name: 'Authorization' }, { name: 'X-Tenant', value: 'tenant-2' }, { name: 'X-New', value: 'v' }])
  })
  it('sends [] for the whole team and the picked projects otherwise', () => {
    const f = formFromDrain(drain({ project_ids: ['prj_a'] }))
    expect(f.allProjects).toBe(false)
    expect(drainBody(f).project_ids).toEqual(['prj_a'])
    expect(drainBody({ ...f, allProjects: true }).project_ids).toEqual([])
  })
  it('asks for saved values again when the origin or protocol changes', () => {
    const d = drain()
    const f = formFromDrain(d)
    expect(originChanged(d, f)).toBe(false)
    expect(originChanged(d, { ...f, endpoint: 'https://otlp.example.com/otlp/v1/logs' })).toBe(false)
    expect(originChanged(d, { ...f, endpoint: 'https://otlp.example.com:8443/v1/logs' })).toBe(true)
    expect(originChanged(d, { ...f, protocol: 'grpc' })).toBe(true)
    expect(originChanged(undefined, f)).toBe(false)
    const moved = { ...f, endpoint: 'https://other.example.com' }
    expect(rowsNeedingValue(d, moved)).toEqual([0])
    moved.headers = [{ ...moved.headers[0]!, replacing: true, value: 'new' }]
    expect(rowsNeedingValue(d, moved)).toEqual([])
  })
  it('compares origins case-insensitively and survives junk', () => {
    expect(endpointOrigin('https://OTLP.Example.com/x')).toBe('otlp.example.com')
    expect(endpointOrigin('not a url')).toBe('')
  })
})

describe('drainField', () => {
  it('maps server fields to controls', () => {
    expect(drainField('endpoint')).toEqual({ kind: 'endpoint' })
    expect(drainField('headers[2].value')).toEqual({ kind: 'header', index: 2, part: 'value' })
    expect(drainField('headers[0].name')).toEqual({ kind: 'header', index: 0, part: 'name' })
    expect(drainField('headers')).toEqual({ kind: 'headers' })
    expect(drainField('project_ids')).toEqual({ kind: 'project_ids' })
    expect(drainField(undefined)).toEqual({ kind: 'other' })
    expect(drainField('weird')).toEqual({ kind: 'other' })
  })
})
