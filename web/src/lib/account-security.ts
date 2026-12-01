import type { AccountSecurity } from './types'

// Same rules as registration (internal/panel/api): 8 characters, at most 1024 bytes.
export const PASSWORD_MIN = 8
export const PASSWORD_MAX_BYTES = 1024
export const EMAIL_MAX = 254
export const NAME_MAX = 100
export const PASSKEY_NAME_MAX = 64
export const PASSKEY_MAX = 20

export function passwordProblem(p: string): 'short' | 'long' | undefined {
  if ([...p].length < PASSWORD_MIN) return 'short'
  if (new TextEncoder().encode(p).length > PASSWORD_MAX_BYTES) return 'long'
  return undefined
}

/** What the server stores: trimmed and lower-cased. */
export function normalizeEmail(e: string): string {
  return e.trim().toLowerCase()
}

/** Ways this account can sign in today. Linked identities of disabled providers do not count. */
export function signInMethodCount(s: Pick<AccountSecurity, 'password_set' | 'passkeys' | 'sso'>): number {
  return (s.password_set ? 1 : 0) + s.passkeys.items.length + s.sso.filter((p) => p.enabled && p.linked).length
}

/** Same-site path only; the server turns anything else into "/". */
export function sameSitePath(p: string | undefined): string | undefined {
  return p && p.startsWith('/') && !p.startsWith('//') && !/[\x00-\x1f\\]/.test(p) ? p : undefined
}
