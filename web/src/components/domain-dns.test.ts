import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { describe, expect, it } from 'vitest'
import { zh } from '@/i18n/zh'
import type { Domain, DomainDNS } from '@/lib/types'
import { DomainDNSDetails, DomainStateBadge } from './domain-dns'

// Rendered on the server snapshot, where the UI language is zh.
const dns = (over: Partial<DomainDNS> = {}): DomainDNS => ({
  status: 'not_found', reason: 'nxdomain', message: 'No records were found for www.example.com.', apex: false,
  expected: [{ type: 'CNAME', name: 'www', value: 'ingress.example.net' }, { type: 'A', name: 'www', value: '203.0.113.10', node: 'tokyo-1' }],
  found: null, checked_at: '2026-11-09T00:00:00Z', next_check_at: '2026-11-09T00:00:20Z', ...over,
})
const domain = (over: Partial<Domain> = {}): Domain => ({
  id: 'dom_1', org_id: 'org', service_id: 'svc', environment_id: 'env', hostname: 'www.example.com',
  generated: false, cert_status: 'waiting_dns', state: 'pending_dns', dns: dns(), created_at: '2026-11-09T00:00:00Z', ...over,
})
const render = (d: Domain, canWrite = true, extra: Record<string, unknown> = {}) =>
  renderToStaticMarkup(createElement(DomainDNSDetails, { domain: d, canWrite, ...extra }))
const esc = (s: string) => s.replace(/&/g, '&amp;').replace(/'/g, '&#x27;').replace(/"/g, '&quot;')

describe('DomainDNSDetails', () => {
  it('renders a pending domain: reason, localized next step, records table and Refresh', () => {
    const html = render(domain())
    expect(html).toContain(zh.domains.dnsReason.nxdomain)
    // The server's message is English only; a known reason shows the localized next step.
    expect(html).toContain(zh.domains.dnsReasonHelp.nxdomain)
    expect(html).not.toContain('No records were found for www.example.com.')
    expect(html).toContain('<table')
    expect(html).toContain(`<th scope="col" class="px-2 py-1.5 font-medium">${zh.domains.colType}</th>`)
    expect(html).toContain('ingress.example.net')
    expect(html).toContain(zh.domains.ingressNode('tokyo-1'))
    expect(html).toContain(`aria-label="${zh.domains.copyValue('203.0.113.10')}"`)
    // Nothing found says nothing the reason has not said already.
    expect(html).not.toContain(zh.domains.foundNone)
    expect(html).toContain(`aria-label="${zh.domains.refreshLabel('www.example.com')}"`)
    expect(html).toContain('<details open=""')
    expect(html).not.toContain(zh.domains.apexHint)
  })
  it('hides Refresh for viewers', () => {
    expect(render(domain(), false)).not.toContain(zh.domains.refreshLabel('www.example.com'))
  })
  it('shows the apex hint and found records with match markers', () => {
    const html = render(domain({ state: 'invalid_configuration', dns: dns({ status: 'invalid', reason: 'mismatch', apex: true, found: [{ type: 'A', name: '@', value: '203.0.113.9' }, { type: 'A', name: '@', value: '203.0.113.10' }] }) }))
    expect(html).toContain(esc(zh.domains.apexHint))
    expect(html).toContain(zh.domains.dnsReason.mismatch)
    expect(html).toContain('203.0.113.9')
    expect(html).toContain(zh.domains.foundMismatch)
    expect(html).toContain(zh.domains.foundMatches)
  })
  it('explains proxies and localizes known DNS warnings', () => {
    const html = render(domain({
      state: 'issuing_certificate',
      dns: dns({
        status: 'proxied',
        reason: undefined,
        verification: 'proxy',
        warnings: [
          { code: 'https_redirect', message: 'The path redirects to HTTPS.' },
          { code: 'ipv6_unverified', message: 'The panel could not reach the IPv6 addresses to verify them.' },
        ],
      }),
    }))
    expect(html).toContain(zh.domains.dnsStatus.proxied)
    expect(html).toContain(zh.domains.proxyHint)
    expect(html).toContain('data-code="https_redirect"')
    expect(html).toContain(zh.domains.dnsWarning.https_redirect)
    expect(html).toContain('data-code="ipv6_unverified"')
    expect(html).toContain(zh.domains.dnsWarning.ipv6_unverified)
    expect(html).not.toContain('The panel could not reach the IPv6 addresses')
    expect(html).not.toContain(zh.domains.found)
  })
  it('hides the auto-DNS switch when no provider manages the domain and shows it when configurable', () => {
    const noProv = render(domain({ dns_auto: { status: 'no_provider', zone: 'example.com', updated_at: '2026-11-09T00:00:00Z' } }))
    expect(noProv).not.toContain('role="switch"')
    const ambig = render(domain({ dns_auto: { status: 'ambiguous', zone: 'example.com', updated_at: '2026-11-09T00:00:00Z' } }))
    expect(ambig).not.toContain('role="switch"')
    const created = render(domain({ dns_auto: { status: 'created', provider_name: 'Cloudflare', zone: 'example.com', updated_at: '2026-11-09T00:00:00Z' } }))
    expect(created).toContain('role="switch"')
    const off = render(domain({ dns_auto: { status: 'off', off: true, updated_at: '2026-11-09T00:00:00Z' } }))
    expect(off).toContain('role="switch"')
  })
  it('collapses the records once the certificate is active and DNS passes', () => {
    const html = render(domain({ state: 'certificate_active', cert_status: 'issued', dns: dns({ status: 'valid', reason: undefined }) }))
    expect(html).not.toContain('<details open')
    expect(html).not.toContain(zh.domains.renewalWarning)
  })
  it('warns when an active certificate no longer has DNS pointing to Berth', () => {
    const html = render(domain({ state: 'certificate_active', cert_status: 'issued', dns: dns({ status: 'invalid', reason: 'mismatch' }) }))
    expect(html).toContain(zh.domains.renewalWarning)
  })
  it('notes DNS-01 exemption', () => {
    expect(render(domain({ state: 'issuing_certificate', dns: dns({ status: 'exempt', reason: undefined, verification: 'dns01' }) }))).toContain(zh.domains.exemptNote)
  })
  it('falls back to service targets before the first check', () => {
    const html = render(domain({ state: 'verifying', dns: undefined }), true, { targets: [{ type: 'A', name: '', value: '198.51.100.7' }], targetsLoaded: true })
    expect(html).toContain('198.51.100.7')
    expect(html).toContain(zh.domains.notChecked)
  })
  it('marks which ingress is near where the service runs, also for a checked domain', () => {
    const targets = [{ type: 'A' as const, name: '', value: '203.0.113.10', node: 'tokyo-1', region: 'jp', placement: 'remote' as const }]
    const html = render(domain(), true, { targets, targetsLoaded: true })
    expect(html).toContain(zh.domains.ingressNode('tokyo-1 (jp)'))
    expect(html).toContain('data-placement="remote"')
    expect(html).toContain(zh.domains.ingressPlacement.remote)
    // Not to be told (no regions in use, or nothing nearer): no mark.
    const plain = render(domain(), true, { targets: [{ type: 'A' as const, name: '', value: '203.0.113.10', node: 'tokyo-1' }], targetsLoaded: true })
    expect(plain).not.toContain('data-testid="dns-target-placement"')
    expect(render(domain())).not.toContain('data-testid="dns-target-placement"')
  })
  it('says when no ingress address exists', () => {
    expect(render(domain({ dns: dns({ expected: [] }) }))).toContain(zh.domains.dnsNoTargets)
  })
})

describe('DomainStateBadge', () => {
  it('labels each state', () => {
    for (const state of ['verifying', 'pending_dns', 'invalid_configuration', 'issuing_certificate', 'certificate_active', 'error'] as const)
      expect(renderToStaticMarkup(createElement(DomainStateBadge, { state }))).toContain(zh.domains.states[state])
  })
})
