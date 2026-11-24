// TOTP two-factor sign-in for VITE_MOCK=1: the account's own enrollment, the login challenge and
// the platform admin's reset. No real TOTP is computed: any six digits except 000000 count as a
// valid code. Recovery codes are random and each works once.
//
// Switches:
//   ?twofactor=on        → the account starts with two-factor on and 10 recovery codes (default: off)
//   ?recovery=low        → with two-factor on, only 2 recovery codes are left
import type { PlatformUser, TwoFactorChallenge, User } from '@/lib/types'

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
const json = (status: number, body?: unknown) =>
  new Response(body === undefined ? null : JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json', 'Cache-Control': 'no-store' } })
const err = (status: number, code: string, message: string, field?: string) => json(status, { error: { code, message, field } })
const ago = (min: number) => new Date(Date.now() - min * 60000).toISOString()

const ALPHABET = '0123456789abcdefghjkmnpqrstvwxyz'
const pick = (alphabet: string, n: number) => Array.from(crypto.getRandomValues(new Uint8Array(n)), (b) => alphabet[b % alphabet.length]).join('')
const recoveryCode = () => { const c = pick(ALPHABET, 12); return `${c.slice(0, 6)}-${c.slice(6)}` }
const recoveryCodes = (n: number) => Array.from({ length: n }, recoveryCode)
const normalizeRecovery = (v: unknown) => String(v ?? '').toLowerCase().replace(/[\s-]/g, '').replace(/o/g, '0').replace(/[il]/g, '1')
const validCode = (v: unknown) => /^\d{6}$/.test(String(v ?? '').replace(/[\s-]/g, '')) && String(v).replace(/[\s-]/g, '') !== '000000'

export type TwoFactorMock = ReturnType<typeof createTwoFactorMock>

/** The state is created before the routes so the user list (accounts mock) can read it. */
export function createTwoFactorMock(flag: (name: string, fallback: string) => string) {
  const on = flag('twofactor', 'off') === 'on'
  const st = {
    enabled: on,
    pending: false,
    secret: '',
    enabledAt: on ? ago(60 * 24 * 9) : null as string | null,
    recovery: new Set<string>(on ? recoveryCodes(flag('recovery', 'full') === 'low' ? 2 : 10).map(normalizeRecovery) : []),
    // Other users with two-factor, for the platform user list.
    others: new Set<string>(['usr_chen']),
  }
  let challengeSeq = 0
  const challenges = new Map<string, { misses: number }>()
  return {
    st,
    /** The current user has two-factor on: a first factor then answers with a challenge. */
    challenge(): Response | null {
      if (!st.enabled) return null
      const id = `chl_${(challengeSeq++).toString(36)}${pick('abcdefghijklmnopqrstuvwxyz0123456789', 12)}`
      challenges.set(id, { misses: 0 })
      const body: TwoFactorChallenge = { two_factor_required: true, challenge: id, expires_in: 300, methods: ['totp', 'recovery_code'] }
      return json(200, body)
    },
    status() {
      return { enabled: st.enabled, pending: st.pending, recovery_codes_remaining: st.enabled ? st.recovery.size : 0, enabled_at: st.enabled ? st.enabledAt : null }
    },
    listUsers(users: User[]): PlatformUser[] {
      return users.map((u) => ({ ...u, two_factor: u.id === 'usr_lin' ? st.enabled : st.others.has(u.id) }))
    },
    /** With two-factor on, the changes that add a way in need a code (422, never 401); null when fine or off. */
    gate(body: any): Response | null {
      if (!st.enabled) return null
      if (!body?.code && !body?.recovery_code) return err(422, 'two_factor_required', 'enter the code from your authenticator app or a recovery code', 'code')
      if (!this.proof(body)) return err(422, 'invalid', 'the code is wrong or has expired', 'code')
      return null
    },
    /** True when `body` carries a valid code or an unused recovery code (which it uses up). */
    proof(body: any): boolean {
      if (body?.code && body?.recovery_code) return false
      if (body?.code) return validCode(body.code)
      const rc = normalizeRecovery(body?.recovery_code)
      if (rc && st.recovery.has(rc)) { st.recovery.delete(rc); return true }
      return false
    },
    take(id: unknown) { return typeof id === 'string' ? challenges.get(id) : undefined },
    drop(id: string) { challenges.delete(id) },
  }
}

type Deps = {
  on: (method: string, path: string, h: Handler) => void
  tf: TwoFactorMock
  user: () => User
  admin: () => boolean
  stepUp: () => Response | null
  signIn: () => void
  markFreshAuth: () => void
}

export function installTwoFactorMock({ on, tf, user, admin, stepUp, signIn, markFreshAuth }: Deps) {
  const { st } = tf
  on('POST', '/auth/login/2fa', (_m, b) => {
    const ch = tf.take(b?.challenge)
    if (!ch) return err(404, 'not_found', 'sign-in request not found')
    if (!b?.code && !b?.recovery_code) return err(401, 'two_factor_required', 'enter the code from your authenticator app or a recovery code')
    if (b.code && b.recovery_code) return err(422, 'invalid', 'send a code or a recovery code, not both', 'code')
    if (!tf.proof(b)) {
      if (++ch.misses >= 5) tf.drop(b.challenge)
      return err(401, 'bad_code', 'the code is wrong or has expired')
    }
    tf.drop(b.challenge)
    signIn()
    markFreshAuth()
    return json(200, { user: user() })
  })

  on('POST', '/account/two-factor/totp/start', () => {
    const denied = stepUp(); if (denied) return denied
    if (st.enabled) return err(409, 'conflict', 'two-factor authentication is already on')
    st.pending = true
    st.secret = pick('ABCDEFGHIJKLMNOPQRSTUVWXYZ234567', 32)
    const u = user()
    const issuer = `Berth (${typeof location === 'undefined' ? 'localhost' : location.host})`
    const uri = `otpauth://totp/${encodeURIComponent(`${issuer}:${u.email}`)}?algorithm=SHA1&digits=6&issuer=${encodeURIComponent(issuer)}&period=30&secret=${st.secret}`
    return json(200, { secret: st.secret, uri, issuer, account: u.email, digits: 6, period: 30 })
  })
  on('POST', '/account/two-factor/totp/enable', (_m, b) => {
    const denied = stepUp(); if (denied) return denied
    if (st.enabled) return err(409, 'conflict', 'two-factor authentication is already on')
    if (!st.pending) return err(409, 'conflict', 'start two-factor setup first')
    if (!validCode(b?.code)) return err(422, 'invalid', 'that code is not right; check the time on your phone and try the next code', 'code')
    const codes = recoveryCodes(10)
    st.recovery = new Set(codes.map(normalizeRecovery))
    st.enabled = true
    st.pending = false
    st.secret = ''
    st.enabledAt = new Date().toISOString()
    return json(200, { recovery_codes: codes })
  })
  const guarded = (h: () => Response) => (_m: RegExpMatchArray, b: any) => {
    const denied = stepUp(); if (denied) return denied
    if (!b?.code && !b?.recovery_code) return err(422, 'invalid', 'enter the code from your authenticator app or a recovery code', 'code')
    if (!st.enabled) return err(409, 'conflict', 'two-factor authentication is not on')
    if (!tf.proof(b)) return err(422, 'invalid', 'the code is wrong or has expired', 'code')
    return h()
  }
  on('POST', '/account/two-factor/disable', guarded(() => {
    st.enabled = false
    st.recovery = new Set()
    return json(204)
  }))
  on('POST', '/account/two-factor/recovery-codes', guarded(() => {
    const codes = recoveryCodes(10)
    st.recovery = new Set(codes.map(normalizeRecovery))
    return json(200, { recovery_codes: codes })
  }))

  on('DELETE', '/platform/accounts/users/:user/two-factor', (m) => {
    if (!admin()) return err(403, 'forbidden', 'platform admin only')
    const denied = stepUp(); if (denied) return denied
    if (m[1] === user().id) return err(409, 'conflict', 'turn off your own two-factor authentication in Account → Security')
    if (!st.others.delete(m[1]!)) return err(404, 'not_found', 'two-factor enrollment not found')
    return json(204)
  })
}
