// Pure helpers for the custom domain DNS flow (docs/API.md "Domains"). Kept out of the
// components so they can be unit tested without a DOM.
import type { Domain, DomainDNS, DomainDNSAuto, DomainDNSRecord, DomainDNSStatus, DomainState } from './types'

export type DomainTone = 'ok' | 'warn' | 'danger' | 'progress'

const stateTones: Record<DomainState, DomainTone> = {
  verifying: 'progress',
  pending_dns: 'warn',
  invalid_configuration: 'danger',
  issuing_certificate: 'progress',
  certificate_active: 'ok',
  error: 'danger',
}

export function domainStateTone(state: DomainState): DomainTone {
  return stateTones[state] ?? 'warn'
}

/** The state of a custom domain; generated domains (and views without `state`) use cert_status. */
export function customDomainState(d: Domain): DomainState | undefined {
  return d.generated || !d.state ? undefined : d.state
}

/** DNS statuses that let a certificate be ordered (or need no HTTP check at all). */
const passing: DomainDNSStatus[] = ['valid', 'proxied', 'exempt']

export function dnsPassing(dns: DomainDNS | undefined): boolean {
  return !!dns && passing.includes(dns.status)
}

/** An issued certificate keeps renewing, but DNS that no longer reaches Berth makes renewals fail. */
export function dnsRenewalAtRisk(d: Domain): boolean {
  return d.state === 'certificate_active' && !!d.dns && d.dns.status !== 'verifying' && !dnsPassing(d.dns)
}

/** Whether to compare what resolvers returned with what is expected. */
export function showFoundRecords(dns: DomainDNS | undefined): boolean {
  return !!dns && (dns.status === 'invalid' || dns.status === 'proxy_blocked' || dns.status === 'not_found')
}

export function showProxyGuidance(dns: DomainDNS | undefined): boolean {
  return !!dns && (dns.status === 'proxied' || dns.status === 'proxy_blocked')
}

export function calloutTone(status: DomainDNSStatus): 'ok' | 'warn' | 'danger' | 'info' {
  if (passing.includes(status)) return 'ok'
  if (status === 'verifying') return 'info'
  if (status === 'error') return 'danger'
  return 'warn'
}

/**
 * Records to show: the domain's own expected records, else the service's DNS targets (domains
 * checked before the field existed). Targets carry no name, so the full hostname stands in.
 */
export function dnsRecordRows(d: Domain, targets: DomainDNSRecord[] | undefined): DomainDNSRecord[] {
  if (d.dns) return d.dns.expected ?? []
  return (targets ?? []).map((target) => ({ ...target, name: target.name || d.hostname }))
}

const norm = (v: string) => v.trim().toLowerCase().replace(/\.$/, '')

/** Whether a found record is one of the expected ones (same type and value). */
export function recordMatches(found: DomainDNSRecord, expected: DomainDNSRecord[]): boolean {
  return expected.some((e) => e.type === found.type && norm(e.value) === norm(found.value))
}

/** Go encodes an unset time as year 1; treat that and unparsable values as missing. */
export function validTime(iso: string | undefined): string | undefined {
  if (!iso) return undefined
  const t = Date.parse(iso)
  return Number.isNaN(t) || t <= 0 ? undefined : iso
}

/** Replaces one domain view in a cached list (by id), leaving everything else as is. */
export function replaceDomain<T extends { items: Domain[] }>(list: T | undefined, view: Domain): T | undefined {
  if (!list) return list
  return { ...list, items: list.items.map((d) => (d.id === view.id ? { ...d, ...view } : d)) }
}

const activeCert = ['pending', 'issuing', 'deploying']

/**
 * Poll quickly while a certificate is moving, keep polling while any custom domain still waits
 * for DNS (the panel rechecks in the background), and slow down once everything is active.
 */
export function domainsRefetchInterval(items: Domain[] | undefined): number {
  const list = items ?? []
  // No certificate manager (--no-acme): a custom domain keeps the stored cert_status
  // ("pending") and carries no DNS state, since nothing verifies it. Nothing will change.
  const idle = (d: Domain) =>
    !d.generated && d.state === 'issuing_certificate' && (d.cert_status === 'pending' || !d.cert_status) && !d.dns
  const moving = list.filter((d) => !idle(d))
  if (moving.some((d) => activeCert.includes(d.cert_status) || d.state === 'verifying' || d.state === 'issuing_certificate')) return 3_000
  if (moving.some((d) => !d.generated && d.state && d.state !== 'certificate_active')) return 10_000
  return 30_000
}

/** Statuses where a retry makes sense (permission fixed, conflicting record removed, failure). */
export function autoRetryable(a: DomainDNSAuto | undefined): boolean {
  return !!a && (a.status === 'no_permission' || a.status === 'failed' || a.status === 'conflict')
}

/** The records are reference material once Berth has them handled; otherwise keep them open. */
/**
 * What the DNS check's callout shows next to automatic DNS: nothing when the automatic row
 * already says what is wrong (no permission, a conflict), "added, waiting to take effect"
 * while records Berth just wrote have not reached the resolvers, else the check itself.
 */
export function dnsCalloutMode(d: Domain, settled: boolean): 'hide' | 'propagating' | 'check' {
  if (!d.dns || settled) return 'hide'
  if (dnsPassing(d.dns)) return 'check'
  const s = d.dns_auto?.status
  if (s === 'no_permission' || s === 'conflict') return 'hide'
  if ((s === 'created' || s === 'pending') && (d.dns.status === 'not_found' || d.dns.status === 'verifying' || d.dns.status === 'invalid')) return 'propagating'
  return 'check'
}

export function manualRecordsOpen(d: Domain, settled: boolean): boolean {
  const s = d.dns_auto?.status
  if (s === 'created' || s === 'existing' || s === 'pending') return false
  return !settled
}

export type AutoFixKey = 'cloudflare' | 'route53' | 'digitalocean' | 'hetzner' | 'alidns' | 'tencentcloud' | 'baiducloud' | 'other'

/** Which per-kind fix text a no_permission state uses; unknown kinds fall back to a generic one. */
export function autoFixKey(kind: string | undefined): AutoFixKey {
  return kind === 'cloudflare' || kind === 'route53' || kind === 'digitalocean' || kind === 'hetzner' || kind === 'alidns' || kind === 'tencentcloud' || kind === 'baiducloud' ? kind : 'other'
}
