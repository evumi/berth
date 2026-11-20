// Mock of the custom domain DNS verifier (docs/API.md "Domains"). A new domain starts
// `verifying`, the background check finds nothing a few seconds later (`pending_dns`), and a
// Refresh then finds the records, so the certificate is issued shortly after.
import type { Domain, DomainDNS, DomainDNSAuto, DomainDNSRecord, DomainDNSStatus, DomainState } from '@/lib/types'

export const MOCK_CNAME_TARGET = 'ingress.berth.example.com'
export const MOCK_INGRESS = [
  { type: 'A' as const, value: '203.0.113.10', node: 'US' },
  { type: 'A' as const, value: '203.0.113.20', node: 'HK' },
]
const ZERO = '0001-01-01T00:00:00Z'

/** Two labels (or a known two-part suffix such as .com.cn) is a registrable apex. */
function split(hostname: string): { apex: boolean; name: string } {
  const labels = hostname.split('.')
  const suffix = /\.(com|net|org|gov|edu)\.cn$|\.co\.uk$/.test(hostname) ? 3 : 2
  if (labels.length <= suffix) return { apex: true, name: '@' }
  return { apex: false, name: labels.slice(0, labels.length - suffix).join('.') }
}

/** What the backend writes automatically (desiredRecords): the CNAME alone when there is one. */
export function mockAutoRecords(hostname: string): DomainDNSRecord[] {
  const expected = mockExpected(hostname)
  const cname = expected.filter((r) => r.type === 'CNAME')
  return cname.length ? cname : expected
}

export function mockExpected(hostname: string): DomainDNSRecord[] {
  const { apex, name } = split(hostname)
  const addresses = MOCK_INGRESS.map((a) => ({ ...a, name }))
  return apex ? addresses : [{ type: 'CNAME', name, value: MOCK_CNAME_TARGET }, ...addresses]
}

const messages: Partial<Record<DomainDNSStatus, string>> = {
  verifying: 'DNS has not been checked yet. The first check runs within seconds.',
  not_found: 'No A, AAAA or CNAME records were found. Create one of the expected records.',
  invalid: 'The domain resolves to 203.0.113.9, which is not a Berth ingress. Point it to one of the expected records.',
  valid: 'DNS points to a Berth ingress.',
  proxied: 'The domain is behind Cloudflare and its HTTP path reaches Berth.',
}

export function mockDNS(hostname: string, status: DomainDNSStatus, extra: Partial<DomainDNS> = {}): DomainDNS {
  const { apex, name } = split(hostname)
  const checked = status === 'verifying' ? ZERO : new Date().toISOString()
  const next = new Date(Date.now() + (status === 'valid' || status === 'proxied' ? 3_600_000 : status === 'verifying' ? 8_000 : 10_000)).toISOString()
  const found: DomainDNSRecord[] =
    status === 'valid' ? [{ type: 'A', name, value: MOCK_INGRESS[0]!.value }]
      : status === 'invalid' ? [{ type: 'A', name, value: '203.0.113.9' }]
        : []
  return {
    status,
    reason: status === 'not_found' ? 'nxdomain' : status === 'invalid' ? 'mismatch' : undefined,
    verification: status === 'valid' ? 'direct' : status === 'proxied' ? 'proxy' : undefined,
    message: messages[status] ?? '',
    apex,
    expected: mockExpected(hostname),
    found,
    checked_at: checked,
    next_check_at: next,
    ...extra,
  }
}

/** The same folding as domainState in internal/panel/api/domains.go. */
export function mockDomainState(d: Domain): DomainState {
  if (d.cert_status === 'issued') return 'certificate_active'
  if (d.cert_status === 'failed') return 'error'
  if (d.generated || !d.dns) return d.cert_status === 'waiting_dns' && !d.generated ? 'verifying' : 'issuing_certificate'
  switch (d.dns.status) {
    case 'valid': case 'proxied': case 'exempt': return 'issuing_certificate'
    case 'not_found': return 'pending_dns'
    case 'invalid': case 'proxy_blocked': return 'invalid_configuration'
    case 'error': return 'error'
    default: return 'verifying'
  }
}

/** Advances the simulated background checks and certificate queue, then folds `state`. */
export function tickMockDomain(d: Domain, now = Date.now()): Domain {
  if (!d.generated && d.dns) {
    const checked = Date.parse(d.dns.checked_at)
    if (d.dns.status === 'verifying' && now - Date.parse(d.created_at) > 8_000) d.dns = mockDNS(d.hostname, 'not_found')
    if ((d.dns.status === 'valid' || d.dns.status === 'proxied') && d.cert_status === 'waiting_dns') d.cert_status = 'pending'
    if ((d.dns.status === 'valid' || d.dns.status === 'proxied') && d.cert_status === 'pending' && now - checked > 2_000) d.cert_status = 'issued'
  }
  d.state = mockDomainState(d)
  return d
}

/** Refresh: a domain still waiting for DNS finds its records now. */
export function recheckMockDomain(d: Domain): Domain {
  if (d.dns?.status === 'verifying') d.dns = mockDNS(d.hostname, 'not_found')
  else if (d.dns?.status !== 'exempt') d.dns = mockDNS(d.hostname, 'valid')
  // Like the panel, a Refresh never resets the ACME failure backoff of a failed certificate.
  return tickMockDomain(d)
}

// Automatic DNS records (docs/API.md "Domains"). Defaults are deterministic by fixture id; a
// toggle or retry overrides them for the rest of the session.
const autoOverride = new Map<string, DomainDNSAuto>()
const cf = { provider_id: 'dnsp_cf', provider_name: 'Cloudflare 主账号', provider_kind: 'cloudflare', zone: 'harbor.dev' }
const AT = '2026-11-09T00:00:00Z'

function forced(d: Domain, mode: string): DomainDNSAuto | undefined {
  const records = mockAutoRecords(d.hostname)
  const zone = d.hostname.split('.').slice(-2).join('.')
  const base = { ...cf, zone, updated_at: AT }
  switch (mode) {
    case 'created': return { ...base, status: 'created', records, verified_at: AT }
    case 'existing': return { ...base, status: 'existing', records, verified_at: AT }
    case 'pending': return { ...base, status: 'pending' }
    case 'off': return { status: 'off', off: true, updated_at: AT }
    case 'no_provider': return { status: 'no_provider', zone, updated_at: AT }
    case 'ambiguous': return { status: 'ambiguous', zone, updated_at: AT }
    case 'conflict': return { ...base, status: 'conflict', conflicts: [{ type: 'A', name: mockExpected(d.hostname)[0]!.name, value: '198.51.100.77' }] }
    case 'failed': return { ...base, status: 'failed', message: 'the DNS provider did not answer in time' }
    case 'no_permission': return { ...base, status: 'no_permission', reason: 'edit' }
    case 'zone': return { ...base, status: 'no_permission', reason: 'zone' }
  }
  return undefined
}

function defaultAuto(d: Domain, mode: string): DomainDNSAuto | undefined {
  if (d.generated) return undefined
  if (mode === 'none') return undefined
  const f = forced(d, mode)
  if (f) return f
  if (d.id === 'dom_web_shop') return forced(d, 'created')
  if (d.id === 'dom_web_www') return { ...forced(d, 'no_permission')!, zone: 'harbor-shop.cn' }
  if (d.id === 'dom_api_custom') return forced(d, 'no_provider')
  return forced(d, 'no_provider')
}

/** Adds `dns_auto` to a custom domain view (and drops it for generated ones). */
export function mockDNSAuto(d: Domain, mode: string): Domain {
  const a = d.generated ? undefined : autoOverride.get(d.id) ?? defaultAuto(d, mode)
  if (a) d.dns_auto = a
  else delete d.dns_auto
  return d
}

/** Toggle: off turns it off; on re-runs the pass, which still fails while permission is missing. */
export function setMockDNSAuto(d: Domain, enabled: boolean, mode: string): Domain {
  const now = new Date().toISOString()
  if (!enabled) {
    autoOverride.set(d.id, { status: 'off', off: true, updated_at: now })
    return mockDNSAuto(d, mode)
  }
  const target = defaultAuto(d, mode)
  const stuck = !target || ['no_provider', 'ambiguous', 'no_permission', 'conflict', 'failed'].includes(target.status)
  if (stuck && mode !== 'fixed') {
    if (target) autoOverride.set(d.id, { ...target, updated_at: now })
    else autoOverride.delete(d.id)
  } else {
    const base = target?.provider_id ? target : { ...cf, zone: d.hostname.split('.').slice(-2).join('.') }
    autoOverride.set(d.id, { ...base, status: 'created', reason: undefined, conflicts: undefined, message: undefined, records: mockAutoRecords(d.hostname), updated_at: now, verified_at: now } as DomainDNSAuto)
  }
  return mockDNSAuto(d, mode)
}
