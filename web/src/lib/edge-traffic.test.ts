import { describe, expect, it } from 'vitest'
import { formatEdgeDomainScope, type EdgeDomainInput } from './edge-traffic'

describe('formatEdgeDomainScope', () => {
  it('returns null for empty, whitespace, or dot-only inputs', () => {
    expect(formatEdgeDomainScope([])).toBeNull()
    expect(formatEdgeDomainScope(['', '   ', '.', '...', '.leading.example.com'])).toBeNull()
  })

  it('normalizes casing, ports, trailing dots, and deduplicates hosts', () => {
    expect(
      formatEdgeDomainScope([
        '  Example.COM...:443  ',
        'example.com',
        'EXAMPLE.COM.',
      ]),
    ).toEqual({
      primary: 'example.com',
      extraCount: 0,
      domains: ['example.com'],
      label: 'example.com',
      title: 'example.com',
    })
  })

  it('ranks custom apex domains ahead of subdomains, www, preview, and generated/sslip.io hosts', () => {
    const scope = formatEdgeDomainScope([
      'app.203.0.113.10.sslip.io',
      'preview.example.com',
      'preview-v2.example.com',
      'app.preview.example.com',
      'www.example.com',
      'm.example.com',
      'example.com',
    ])
    expect(scope).toEqual({
      primary: 'example.com',
      extraCount: 6,
      domains: [
        'example.com',
        'm.example.com',
        'www.example.com',
        'preview.example.com',
        'preview-v2.example.com',
        'app.preview.example.com',
        'app.203.0.113.10.sslip.io',
      ],
      label: 'example.com +6',
      title: 'example.com, m.example.com, www.example.com, preview.example.com, preview-v2.example.com, app.preview.example.com, app.203.0.113.10.sslip.io',
    })
  })

  it('demotes non-sslip generated base_domain hosts below custom www and longer custom apex domains', () => {
    const domains: EdgeDomainInput[] = [
      { hostname: 'web-prod.ac.b.io', generated: true, cert_status: 'issued', state: 'certificate_active' },
      { hostname: 'www.my-company-store.example.com', generated: false, cert_status: 'issued', state: 'certificate_active' },
    ]
    expect(formatEdgeDomainScope(domains)).toEqual({
      primary: 'www.my-company-store.example.com',
      extraCount: 1,
      domains: ['www.my-company-store.example.com', 'web-prod.ac.b.io'],
      label: 'www.my-company-store.example.com +1',
      title: 'www.my-company-store.example.com, web-prod.ac.b.io',
    })
  })

  it('excludes storage domains and filters out unverified domains when active domains exist', () => {
    const domains: EdgeDomainInput[] = [
      { hostname: 'files.example.com', generated: false, cert_status: 'issued', storage_bucket: 'assets' },
      { hostname: 's3.example.com', generated: true, cert_status: 'issued', storage_endpoint: true },
      { hostname: 'fx.example.org', generated: false, cert_status: 'waiting_dns', state: 'pending_dns' },
      { hostname: 'broken.example.org', generated: false, cert_status: 'failed', state: 'invalid_configuration' },
      { hostname: 'www.example.com', generated: false, cert_status: 'issued', state: 'certificate_active' },
      { hostname: 'example.com', generated: false, cert_status: 'issued', state: 'certificate_active' },
    ]
    expect(formatEdgeDomainScope(domains)).toEqual({
      primary: 'example.com',
      extraCount: 1,
      domains: ['example.com', 'www.example.com'],
      label: 'example.com +1',
      title: 'example.com, www.example.com',
    })
  })

  it('falls back to pending domains when no domain is active yet and treats --no-acme idle custom domains as active', () => {
    const allPending: EdgeDomainInput[] = [
      { hostname: 'example.com', generated: false, cert_status: 'waiting_dns', state: 'pending_dns' },
      { hostname: 'www.example.com', generated: false, cert_status: 'waiting_dns', state: 'pending_dns' },
    ]
    expect(formatEdgeDomainScope(allPending)?.label).toBe('example.com +1')

    const noAcme: EdgeDomainInput[] = [
      { hostname: 'app-prod.berth.example.com', generated: true, cert_status: 'pending', state: 'issuing_certificate' },
      { hostname: 'my-custom.example.com', generated: false, cert_status: 'pending', state: 'issuing_certificate' },
    ]
    expect(formatEdgeDomainScope(noAcme)?.primary).toBe('my-custom.example.com')
  })

  it('does not misclassify apex domains named www.<tld> or preview.<tld> as subdomains', () => {
    expect(formatEdgeDomainScope(['app.www.io', 'www.io'])?.primary).toBe('www.io')
    expect(formatEdgeDomainScope(['app.preview.org', 'preview.org'])?.primary).toBe('preview.org')
  })

  it('handles sslip.io-only lists, punycode, and deterministic ASCII tie-breaking', () => {
    expect(formatEdgeDomainScope(['app.203.0.113.10.sslip.io:443'])).toEqual({
      primary: 'app.203.0.113.10.sslip.io',
      extraCount: 0,
      domains: ['app.203.0.113.10.sslip.io'],
      label: 'app.203.0.113.10.sslip.io',
      title: 'app.203.0.113.10.sslip.io',
    })
    // ASCII codepoint order: '-' (45) < 'b' (98), deterministic regardless of browser locale.
    expect(formatEdgeDomainScope(['ab-.example.com', 'a-c.example.com'])?.domains).toEqual([
      'a-c.example.com',
      'ab-.example.com',
    ])
    expect(formatEdgeDomainScope(['www.xn--mnchen-3ya.de', 'xn--mnchen-3ya.de'])?.primary).toBe('xn--mnchen-3ya.de')
  })
})
