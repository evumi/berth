// Helpers for the database connection tab: the URL template placeholder and a light CIDR
// check. The API validates for real (and normalizes); this only catches typos before saving.

/** The literal placeholder the API puts where the password goes. */
export const PASSWORD_PLACEHOLDER = '<password>'

/** Replaces the API's `<password>` placeholder with the localized one (e.g. `<密码>`). */
export function localizeUrlTemplate(template: string, placeholder: string): string {
  return template.split(PASSWORD_PLACEHOLDER).join(placeholder)
}

/** The URL template with the password position masked, for a hidden real URL. */
export function maskUrlTemplate(template: string, mask = '••••••••'): string {
  return localizeUrlTemplate(template, mask)
}

function ipv4(s: string): boolean {
  const parts = s.split('.')
  return parts.length === 4 && parts.every((p) => /^(0|[1-9]\d{0,2})$/.test(p) && Number(p) <= 255)
}

function ipv6(s: string): boolean {
  if (s.includes('%')) return false // zones are refused by the API
  let body = s
  let groups = 8
  // IPv4 tail (::ffff:1.2.3.4)
  const lastColon = body.lastIndexOf(':')
  if (lastColon >= 0 && body.slice(lastColon + 1).includes('.')) {
    if (!ipv4(body.slice(lastColon + 1))) return false
    body = body.slice(0, lastColon + 1) + '0:0'
  }
  const halves = body.split('::')
  if (halves.length > 2) return false
  const hex = /^[0-9a-fA-F]{1,4}$/
  const parse = (h: string) => (h === '' ? [] : h.split(':'))
  const head = parse(halves[0]!)
  const tail = halves.length === 2 ? parse(halves[1]!) : []
  if (![...head, ...tail].every((g) => hex.test(g))) return false
  const n = head.length + tail.length
  return halves.length === 2 ? n < groups : n === groups
}

/** Address family of an IP or CIDR, or null when it is neither. A bare address is a host. */
export function cidrFamily(input: string): 4 | 6 | null {
  const s = input.trim()
  if (!s) return null
  const [addr, bits, extra] = s.split('/')
  if (extra !== undefined || !addr) return null
  const fam = ipv4(addr) ? 4 : ipv6(addr) ? 6 : null
  if (!fam) return null
  if (bits === undefined) return fam
  if (!/^\d{1,3}$/.test(bits)) return null
  const n = Number(bits)
  return n <= (fam === 4 ? 32 : 128) ? fam : null
}

export const isValidCidr = (s: string) => cidrFamily(s) !== null

/** True for the "everyone" ranges 0.0.0.0/0 and ::/0. */
export function isOpenCidr(s: string): boolean {
  const v = s.trim()
  return v === '0.0.0.0/0' || v === '::/0'
}

/** Ports the panel refuses for external access (mirrors the API; it stays authoritative). */
export function reservedPort(p: number): boolean {
  if ([22, 80, 443, 3478, 7000, 7001, 8082, 8083, 8085, 8090, 18090, 41641, 18443].includes(p)) return true
  if (p >= 18080 && p <= 18083) return true
  return p >= 32768 && p <= 60999
}
