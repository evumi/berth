import { describe, expect, it } from 'vitest'
import type { Domain, DomainDNS } from './types'
import {
  autoFixKey,
  autoRetryable,
  manualRecordsOpen,
  calloutTone,
  customDomainState,
  dnsRecordRows,
  dnsRenewalAtRisk,
  domainStateTone,
  domainsRefetchInterval,
  recordMatches,
  replaceDomain,
  showFoundRecords,
  showProxyGuidance,
  validTime,
  dnsCalloutMode,
} from './domain-dns'

const dns = (over: Partial<DomainDNS> = {}): DomainDNS => ({
  status: 'valid', message: '', apex: false,
  expected: [{ type: 'CNAME', name: 'www', value: 'ingress.example.net' }, { type: 'A', name: 'www', value: '203.0.113.10', node: 'tokyo-1' }],
  found: [], checked_at: '2026-11-09T00:00:00Z', next_check_at: '2026-11-09T01:00:00Z', ...over,
})
const domain = (over: Partial<Domain> = {}): Domain => ({
  id: 'dom_1', org_id: 'org', service_id: 'svc', environment_id: 'env', hostname: 'www.example.com',
  generated: false, cert_status: 'waiting_dns', state: 'verifying', created_at: '2026-11-09T00:00:00Z', ...over,
})

describe('domain state', () => {
  it.each([
    ['verifying', 'progress'], ['pending_dns', 'warn'], ['invalid_configuration', 'danger'],
    ['issuing_certificate', 'progress'], ['certificate_active', 'ok'], ['error', 'danger'],
  ] as const)('%s is shown as %s', (state, tone) => {
    expect(domainStateTone(state)).toBe(tone)
  })
  it('generated domains and views without state keep the certificate badge', () => {
    expect(customDomainState(domain({ generated: true, state: 'issuing_certificate' }))).toBeUndefined()
    expect(customDomainState(domain({ state: undefined }))).toBeUndefined()
    expect(customDomainState(domain({ state: 'pending_dns' }))).toBe('pending_dns')
  })
  it('maps DNS statuses to callout tones', () => {
    expect(calloutTone('valid')).toBe('ok')
    expect(calloutTone('proxied')).toBe('ok')
    expect(calloutTone('exempt')).toBe('ok')
    expect(calloutTone('verifying')).toBe('info')
    expect(calloutTone('not_found')).toBe('warn')
    expect(calloutTone('proxy_blocked')).toBe('warn')
    expect(calloutTone('error')).toBe('danger')
  })
})

describe('records', () => {
  it('uses the domain expected records first', () => {
    const d = domain({ dns: dns() })
    expect(dnsRecordRows(d, [{ type: 'A', name: '', value: '198.51.100.1' }])).toEqual(d.dns!.expected)
  })
  it('handles null lists from the server', () => {
    expect(dnsRecordRows(domain({ dns: dns({ expected: null }) }), undefined)).toEqual([])
  })
  it('falls back to service targets named by the full hostname', () => {
    expect(dnsRecordRows(domain(), [{ type: 'A', name: '', value: '198.51.100.1', node: 'n1' }]))
      .toEqual([{ type: 'A', name: 'www.example.com', value: '198.51.100.1', node: 'n1' }])
  })
  it('compares found records by type and value, ignoring case and a trailing dot', () => {
    const expected = dns().expected!
    expect(recordMatches({ type: 'CNAME', name: 'www', value: 'Ingress.Example.NET.' }, expected)).toBe(true)
    expect(recordMatches({ type: 'A', name: 'www', value: '203.0.113.9' }, expected)).toBe(false)
    expect(recordMatches({ type: 'AAAA', name: 'www', value: '203.0.113.10' }, expected)).toBe(false)
  })
  it('shows found records and proxy guidance only for the relevant statuses', () => {
    expect(['invalid', 'proxy_blocked', 'not_found'].every((status) => showFoundRecords(dns({ status: status as DomainDNS['status'] })))).toBe(true)
    expect(showFoundRecords(dns({ status: 'valid' }))).toBe(false)
    expect(showFoundRecords(undefined)).toBe(false)
    expect(showProxyGuidance(dns({ status: 'proxied' }))).toBe(true)
    expect(showProxyGuidance(dns({ status: 'proxy_blocked' }))).toBe(true)
    expect(showProxyGuidance(dns({ status: 'invalid' }))).toBe(false)
  })
})

describe('renewal risk', () => {
  it('warns when an active certificate no longer has passing DNS', () => {
    expect(dnsRenewalAtRisk(domain({ state: 'certificate_active', cert_status: 'issued', dns: dns({ status: 'invalid' }) }))).toBe(true)
    expect(dnsRenewalAtRisk(domain({ state: 'certificate_active', cert_status: 'issued', dns: dns({ status: 'error' }) }))).toBe(true)
  })
  it('does not warn for passing, exempt, unchecked or missing DNS, or inactive certificates', () => {
    for (const status of ['valid', 'proxied', 'exempt', 'verifying'] as const)
      expect(dnsRenewalAtRisk(domain({ state: 'certificate_active', cert_status: 'issued', dns: dns({ status }) })), status).toBe(false)
    expect(dnsRenewalAtRisk(domain({ state: 'certificate_active', cert_status: 'issued' }))).toBe(false)
    expect(dnsRenewalAtRisk(domain({ state: 'invalid_configuration', dns: dns({ status: 'invalid' }) }))).toBe(false)
  })
})

describe('cache and polling', () => {
  it('replaces one view by id', () => {
    const a = domain({ id: 'a' })
    const b = domain({ id: 'b', hostname: 'b.example.com' })
    const next = replaceDomain({ items: [a, b], next: '' }, { ...a, state: 'pending_dns', dns: dns({ status: 'not_found' }) })
    expect(next?.items.map((d) => d.state)).toEqual(['pending_dns', 'verifying'])
    expect(next?.items[1]).toBe(b)
    expect(replaceDomain(undefined, a)).toBeUndefined()
  })
  it('polls fast while certificates move, keeps polling while DNS is pending, then slows down', () => {
    expect(domainsRefetchInterval([domain({ generated: true, cert_status: 'pending', state: 'issuing_certificate' })])).toBe(3_000)
    expect(domainsRefetchInterval([domain({ state: 'verifying' })])).toBe(3_000)
    expect(domainsRefetchInterval([domain({ state: 'pending_dns' })])).toBe(10_000)
    expect(domainsRefetchInterval([domain({ state: 'invalid_configuration' })])).toBe(10_000)
    expect(domainsRefetchInterval([domain({ state: 'error', cert_status: 'failed' })])).toBe(10_000)
    expect(domainsRefetchInterval([domain({ state: 'certificate_active', cert_status: 'issued' })])).toBe(30_000)
    expect(domainsRefetchInterval(undefined)).toBe(30_000)
    // without a certificate manager nothing moves: no fast polling forever
    // (the store keeps "pending" for a custom domain and the view has no dns)
    expect(domainsRefetchInterval([domain({ cert_status: 'pending', state: 'issuing_certificate', dns: undefined })])).toBe(30_000)
    // with a verifier, a custom domain whose DNS passed and waits for its order still polls fast
    expect(domainsRefetchInterval([domain({ cert_status: 'pending', state: 'issuing_certificate', dns: dns({ status: 'valid' }) })])).toBe(3_000)
  })
  it('treats Go zero times as missing', () => {
    expect(validTime('0001-01-01T00:00:00Z')).toBeUndefined()
    expect(validTime('')).toBeUndefined()
    expect(validTime('2026-11-09T00:00:00Z')).toBe('2026-11-09T00:00:00Z')
  })
})

describe('automatic DNS helpers', () => {
  const dom = (status?: string): Domain => ({ id: 'd', hostname: 'a.example.com', dns_auto: status ? { status, updated_at: '' } : undefined } as Domain)
  it('retries only for no_permission, failed and conflict', () => {
    expect(['no_permission', 'failed', 'conflict', 'created', 'off', 'pending'].map((s) => autoRetryable({ status: s, updated_at: '' } as never)))
      .toEqual([true, true, true, false, false, false])
    expect(autoRetryable(undefined)).toBe(false)
  })
  it('collapses the manual records once Berth handled them', () => {
    expect(manualRecordsOpen(dom('created'), false)).toBe(false)
    expect(manualRecordsOpen(dom('existing'), false)).toBe(false)
    expect(manualRecordsOpen(dom('pending'), false)).toBe(false)
    expect(manualRecordsOpen(dom('no_permission'), false)).toBe(true)
    expect(manualRecordsOpen(dom(), false)).toBe(true)
    expect(manualRecordsOpen(dom(), true)).toBe(false)
  })
  it('picks the fix text by provider kind with a generic fallback', () => {
    expect(autoFixKey('cloudflare')).toBe('cloudflare')
    expect(autoFixKey('baiducloud')).toBe('baiducloud')
    for (const k of ['route53', 'digitalocean', 'hetzner']) expect(autoFixKey(k)).toBe(k)
    expect(autoFixKey('godaddy')).toBe('other')
    expect(autoFixKey(undefined)).toBe('other')
  })
})

describe('dnsCalloutMode', () => {
  const base = { id: 'd', hostname: 'app.example.com', generated: false, state: 'pending_dns' } as unknown as Domain
  const dns = (status: string) => ({ status, expected: [], found: [], apex: false, message: '', checked_at: '', next_check_at: '' }) as unknown as Domain['dns']
  const auto = (status: string) => ({ status, updated_at: '' }) as unknown as Domain['dns_auto']
  it('hides the check where the automatic row explains it', () => {
    expect(dnsCalloutMode({ ...base, dns: dns('not_found'), dns_auto: auto('no_permission') }, false)).toBe('hide')
    expect(dnsCalloutMode({ ...base, dns: dns('invalid'), dns_auto: auto('conflict') }, false)).toBe('hide')
  })
  it('says records are taking effect after Berth wrote them', () => {
    expect(dnsCalloutMode({ ...base, dns: dns('not_found'), dns_auto: auto('created') }, false)).toBe('propagating')
    expect(dnsCalloutMode({ ...base, dns: dns('verifying'), dns_auto: auto('pending') }, false)).toBe('propagating')
  })
  it('shows the check otherwise', () => {
    expect(dnsCalloutMode({ ...base, dns: dns('not_found') }, false)).toBe('check')
    expect(dnsCalloutMode({ ...base, dns: dns('not_found'), dns_auto: auto('no_provider') }, false)).toBe('check')
    expect(dnsCalloutMode({ ...base, dns: dns('error'), dns_auto: auto('created') }, false)).toBe('check')
    expect(dnsCalloutMode({ ...base, dns: dns('valid'), dns_auto: auto('created') }, true)).toBe('hide')
  })
})
