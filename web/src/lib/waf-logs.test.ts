import { describe, expect, it } from 'vitest'
import { NO_WAF_LOG_FILTERS, changeWAFLogFilters, wafLogsQuery } from './waf-logs'

describe('wafLogsQuery', () => {
  it('is empty without filters', () => {
    expect(wafLogsQuery(NO_WAF_LOG_FILTERS)).toBe('')
  })
  it('sends only the filters that are set, trimmed and encoded', () => {
    expect(wafLogsQuery({ action: 'block', org: 'org_a', requestID: ' req 1&x ' })).toBe('?action=block&org=org_a&request_id=req+1%26x')
    expect(wafLogsQuery({ ...NO_WAF_LOG_FILTERS, requestID: '   ' })).toBe('')
    expect(wafLogsQuery({ ...NO_WAF_LOG_FILTERS, action: 'log' })).toBe('?action=log')
  })
  it('adds the cursor last', () => {
    expect(wafLogsQuery({ ...NO_WAF_LOG_FILTERS, org: 'org_a' }, '000-wev_9')).toBe('?org=org_a&before=000-wev_9')
    expect(wafLogsQuery(NO_WAF_LOG_FILTERS, '000-wev_9')).toBe('?before=000-wev_9')
  })
})

describe('filters', () => {
  it('restarts at the latest page whenever a filter changes', () => {
    const next = changeWAFLogFilters({ filters: NO_WAF_LOG_FILTERS, before: 'cursor' }, { action: 'block' })
    expect(next).toEqual({ filters: { action: 'block', org: '', requestID: '' }, before: '' })
  })
})
