// Account security for VITE_MOCK=1: passkeys, SSO, step-up and the admin SSO settings.
// Passkey ceremonies use real WebAuthn options for this page's hostname, so on localhost a
// platform authenticator may even complete them; the mock accepts any credential it gets back.
//
// Switches (persisted per tab like the others):
//   ?stepup=fresh        → the session starts freshly authenticated (default: step-up required)
//   ?passkeys=off        → this address cannot use passkeys (503s, available=false)
//   ?passkeys=none       → the user has no passkeys yet
//   ?ssomode=none|google → no providers / only Google enabled (default: Google + "Corp SSO")
//   ?password=unset      → the account has no password (SSO + passkeys only)
//   ?ssolink=taken       → linking comes back with ?sso_error=taken
//   ?security=down       → GET /account/security answers 500 (error state)
//   ?twofactor=on        → two-factor is on for the account (see two-factor.ts)
// Email taken@example.com answers 409; an issuer containing "bad" fails discovery.
import type { AccountSecurity, PasskeyItem, SsoProviderId, SsoProviderView, User } from '@/lib/types'
import { installTwoFactorMock, type TwoFactorMock } from './two-factor'

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
type Deps = {
  on: (method: string, path: string, h: Handler) => void
  flag: (name: string, fallback: string) => string
  admin: () => boolean
  user: () => User
  signIn: () => void
  /** Two-factor state (created first: the platform user list reads it). */
  tf: TwoFactorMock
}

const json = (status: number, body?: unknown) =>
  new Response(body === undefined ? null : JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json', 'Cache-Control': 'no-store' } })
const err = (status: number, code: string, message: string, field?: string) => json(status, { error: { code, message, field } })
const ago = (min: number) => new Date(Date.now() - min * 60000).toISOString()
const b64url = (bytes: Uint8Array) => btoa(String.fromCharCode(...bytes)).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')
const random = (n = 32) => b64url(crypto.getRandomValues(new Uint8Array(n)))
const PASSWORDS = new Set(['berth1234', 'password'])
const WINDOW = 600

let reauthUntil: number | null = null
/** Password, passkey and SSO sign-ins count as fresh authentication. */
export function markFreshAuth() {
  reauthUntil = Date.now() + WINDOW * 1000
}

export function installSecurityMock({ on, flag, admin, user, signIn, tf }: Deps) {
  if (flag('stepup', 'required') === 'fresh') markFreshAuth()
  const available = flag('passkeys', 'on') !== 'off'
  const ssoMode = flag('ssomode', 'both')
  let passwordSet = flag('password', 'set') !== 'unset'
  const host = () => (typeof location === 'undefined' ? 'localhost' : location.hostname)
  type Key = PasskeyItem & { credential_id: string }
  const passkeys: Key[] = flag('passkeys', 'on') === 'none' ? [] : [
    { id: 'pky_macbook', credential_id: random(16), name: 'MacBook Pro', rp_id: host(), transports: ['internal', 'hybrid'], backup_eligible: true, backup_state: true, created_at: ago(60 * 24 * 40), last_used_at: ago(90) },
    { id: 'pky_yubikey', credential_id: random(16), name: 'YubiKey 5C', rp_id: host(), transports: ['usb', 'nfc'], backup_eligible: false, backup_state: false, created_at: ago(60 * 24 * 12), last_used_at: null },
  ]
  const providers: Record<SsoProviderId, SsoProviderView> = {
    google: { id: 'google', enabled: ssoMode !== 'none', issuer: 'https://accounts.google.com', client_id: '123456789-abc.apps.googleusercontent.com', display_name: 'Google', scopes: ['openid', 'email', 'profile'], secret_set: true, secret_last4: 'k3Zq', updated_at: ago(60 * 24 * 5) },
    oidc: { id: 'oidc', enabled: ssoMode === 'both', issuer: 'https://idp.harbor.dev', client_id: 'berth', display_name: 'Corp SSO', scopes: ['openid', 'email', 'profile'], secret_set: ssoMode === 'both', secret_last4: ssoMode === 'both' ? 'x9Qa' : '', updated_at: ago(60 * 24 * 2) },
  }
  const linked: Partial<Record<SsoProviderId, { email: string; created_at: string; last_used_at: string | null }>> =
    ssoMode === 'none' ? {} : { google: { email: 'lin.xiaozhou@gmail.com', created_at: ago(60 * 24 * 20), last_used_at: ago(60 * 26) } }
  const flows = new Map<string, string>()
  const fresh = () => reauthUntil !== null && reauthUntil > Date.now()
  const stepUp = () => (fresh() ? null : err(403, 'reauth_required', 'recent authentication required'))
  const methods = () => (passwordSet ? 1 : 0) + passkeys.length + (Object.keys(linked) as SsoProviderId[]).filter((id) => providers[id].enabled).length
  const view = (k: Key): PasskeyItem => { const { credential_id: _, ...rest } = k; return rest }
  const flow = (kind: string) => { const id = `flw_${random(9)}`; flows.set(id, kind); return id }
  const takeFlow = (id: unknown, kind: string) => { const ok = typeof id === 'string' && flows.get(id) === kind; if (ok) flows.delete(id as string); return ok }
  const until = () => (fresh() ? new Date(reauthUntil!).toISOString() : null)
  const requestOptions = (allow: boolean) => ({
    challenge: random(), rpId: host(), timeout: 300000, userVerification: 'required',
    ...(allow ? { allowCredentials: passkeys.map((p) => ({ type: 'public-key', id: p.credential_id, transports: p.transports })) } : {}),
  })

  // ---------- login page ----------
  on('GET', '/auth/methods', () => json(200, {
    passkeys: available,
    email_code: flag('emailcode', 'on') !== 'off',
    sso: (['google', 'oidc'] as const).filter((id) => providers[id].enabled).map((id) => ({ id, name: providers[id].display_name })),
  }))
  // ?emailcode=off hides the tab. Any 6 digits sign in except 000000 (bad_code).
  on('POST', '/auth/code/send', (_m, b) => (flag('emailcode', 'on') === 'off' ? err(409, 'conflict', 'email_code_unavailable') : typeof b?.email === 'string' && b.email.includes('@') ? json(204) : err(400, 'invalid', 'invalid email', 'email')))
  on('POST', '/auth/code/verify', (_m, b) => {
    if (!/^\d{6}$/.test(String(b?.code ?? '')) || b.code === '000000') return err(401, 'unauthorized', 'bad_code')
    // A mailbox is one factor: with two-factor on the code is only the first step.
    const second = tf.challenge()
    if (second) return second
    signIn()
    markFreshAuth()
    return json(200, { user: user() })
  })
  on('POST', '/auth/passkey/begin', (_m, b) => {
    if (!available) return err(503, 'unavailable', 'passkeys are not available at this address')
    return json(200, { flow: flow('login'), options: { publicKey: requestOptions(false), ...(b?.conditional ? { mediation: 'conditional' } : {}) } })
  })
  on('POST', '/auth/passkey/finish', (_m, b) => {
    if (!takeFlow(b?.flow, 'login')) return err(404, 'not_found', 'sign-in request expired; start again')
    if (!b?.credential?.id) return err(401, 'unauthorized', 'passkey sign-in failed')
    const k = passkeys.find((p) => p.credential_id === b.credential.id)
    if (k) k.last_used_at = new Date().toISOString()
    signIn()
    markFreshAuth()
    return json(200, { user: user() })
  })

  // ---------- step-up ----------
  on('POST', '/account/reauth', (_m, b) => {
    if (!PASSWORDS.has(b?.password)) return err(422, 'invalid', 'wrong password', 'password')
    markFreshAuth()
    return json(200, { reauth_until: until() })
  })
  on('POST', '/account/reauth/passkey/begin', () => {
    if (!available) return err(503, 'unavailable', 'passkeys are not available at this address')
    if (!passkeys.length) return err(409, 'conflict', 'no passkeys')
    return json(200, { flow: flow('reauth'), options: { publicKey: requestOptions(true) } })
  })
  on('POST', '/account/reauth/passkey/finish', (_m, b) => {
    if (!takeFlow(b?.flow, 'reauth')) return err(404, 'not_found', 'request expired; start again')
    if (!b?.credential?.id) return err(422, 'invalid', 'passkey verification failed', 'credential')
    markFreshAuth()
    return json(200, { reauth_until: until() })
  })

  // ---------- account ----------
  on('GET', '/account/security', () => {
    if (flag('security', 'up') === 'down') return err(500, 'internal', 'mock: security settings unavailable')
    const u = user()
    const body: AccountSecurity = {
      email: u.email, name: u.name, password_set: passwordSet, two_factor: tf.status(), reauth_until: until(), step_up_window_seconds: WINDOW,
      passkeys: { available, rp_id: available ? host() : '', items: passkeys.map(view) },
      sso: (['google', 'oidc'] as const)
        .filter((id) => providers[id].enabled || linked[id])
        .map((id) => ({ id, name: providers[id].display_name, enabled: providers[id].enabled, linked: linked[id] ?? null })),
    }
    return json(200, body)
  })
  on('PATCH', '/account/profile', (_m, b) => {
    const name = String(b?.name ?? '').trim()
    if (!name || [...name].length > 100 || /\p{Cc}/u.test(name)) return err(422, 'invalid', 'name must be 1-100 characters', 'name')
    user().name = name
    return json(200, { user: user() })
  })
  on('PUT', '/account/email', (_m, b) => {
    const denied = stepUp(); if (denied) return denied
    const email = String(b?.email ?? '').trim().toLowerCase()
    if (!/^[^\s@<>]+@[^\s@<>]+\.[^\s@<>]+$/.test(email) || email.length > 254) return err(422, 'invalid', 'enter a plain email address', 'email')
    if (email === 'taken@example.com') return err(409, 'conflict', 'this email is already used by another account')
    user().email = email
    return json(200, { user: user() })
  })
  on('POST', '/account/password', (_m, b) => {
    if (passwordSet) {
      if (!PASSWORDS.has(b?.current_password)) return err(422, 'invalid', 'wrong password', 'current_password')
    } else {
      const denied = stepUp(); if (denied) return denied
    }
    const pw = String(b?.new_password ?? '')
    if ([...pw].length < 8 || new TextEncoder().encode(pw).length > 1024) return err(422, 'invalid', 'password must be 8 characters to 1024 bytes', 'new_password')
    const needCode = tf.gate(b); if (needCode) return needCode
    passwordSet = true
    markFreshAuth()
    return json(200, { signed_out_others: b?.sign_out_others !== false })
  })

  // ---------- passkeys ----------
  on('POST', '/account/passkeys/begin', (_m, b) => {
    const denied = stepUp(); if (denied) return denied
    if (!available) return err(503, 'unavailable', 'passkeys are not available at this address')
    if (passkeys.length >= 20) return err(409, 'conflict', 'you can have at most 20 passkeys')
    const needCode = tf.gate(b); if (needCode) return needCode
    const u = user()
    return json(200, {
      flow: flow('register'),
      options: {
        publicKey: {
          challenge: random(), timeout: 300000, attestation: 'none',
          rp: { id: host(), name: 'Berth' },
          user: { id: b64url(new TextEncoder().encode(u.id)), name: u.email, displayName: u.name },
          pubKeyCredParams: [{ type: 'public-key', alg: -7 }, { type: 'public-key', alg: -257 }],
          authenticatorSelection: { residentKey: 'required', requireResidentKey: true, userVerification: 'required' },
          excludeCredentials: passkeys.map((p) => ({ type: 'public-key', id: p.credential_id, transports: p.transports })),
        },
      },
    })
  })
  on('POST', '/account/passkeys/finish', (_m, b) => {
    const denied = stepUp(); if (denied) return denied
    if (!takeFlow(b?.flow, 'register')) return err(404, 'not_found', 'request expired; start again')
    const name = String(b?.name ?? '').trim() || 'Passkey'
    if ([...name].length > 64) return err(422, 'invalid', 'name is too long', 'name')
    const c = b?.credential
    if (!c?.id || !c?.response?.attestationObject) return err(422, 'invalid', 'the passkey response is not valid', 'credential')
    if (passkeys.some((p) => p.credential_id === c.id)) return err(409, 'conflict', 'this passkey is already registered')
    const k: Key = { id: `pky_${random(9)}`, credential_id: c.id, name, rp_id: host(), transports: c.response.transports ?? [], backup_eligible: false, backup_state: false, created_at: new Date().toISOString(), last_used_at: null }
    passkeys.push(k)
    return json(201, view(k))
  })
  on('PATCH', '/account/passkeys/:id', (m, b) => {
    const k = passkeys.find((p) => p.id === m[1])
    if (!k) return err(404, 'not_found', 'passkey not found')
    const name = String(b?.name ?? '').trim()
    if (!name || [...name].length > 64) return err(422, 'invalid', 'name must be 1-64 characters', 'name')
    k.name = name
    return json(204)
  })
  on('DELETE', '/account/passkeys/:id', (m) => {
    const denied = stepUp(); if (denied) return denied
    const i = passkeys.findIndex((p) => p.id === m[1])
    if (i < 0) return err(404, 'not_found', 'passkey not found')
    if (methods() <= 1) return err(409, 'conflict', 'this is your only way to sign in; add another one first')
    passkeys.splice(i, 1)
    return json(204)
  })

  // ---------- SSO identities ----------
  on('POST', '/account/sso/:p/link', (m, b) => {
    const id = m[1] as SsoProviderId
    const denied = stepUp(); if (denied) return denied
    if (!providers[id]?.enabled) return err(404, 'not_found', 'provider not enabled')
    if (linked[id]) return err(409, 'conflict', 'already linked')
    const needCode = tf.gate(b); if (needCode) return needCode
    const back = typeof b?.return_to === 'string' && b.return_to.startsWith('/') && !b.return_to.startsWith('//') ? b.return_to : '/'
    const sep = back.includes('?') ? '&' : '?'
    // No provider to visit: come straight back with the outcome.
    if (flag('ssolink', 'ok') === 'taken') return json(200, { url: `${back}${sep}sso_error=taken` })
    linked[id] = { email: id === 'google' ? 'lin.xiaozhou@gmail.com' : 'lin@harbor.dev', created_at: new Date().toISOString(), last_used_at: null }
    return json(200, { url: `${back}${sep}sso=linked` })
  })
  on('DELETE', '/account/sso/:p', (m) => {
    const id = m[1] as SsoProviderId
    const denied = stepUp(); if (denied) return denied
    if (!linked[id]) return err(404, 'not_found', 'not linked')
    if (providers[id]?.enabled && methods() <= 1) return err(409, 'conflict', 'this is your only way to sign in; add another one first')
    delete linked[id]
    return json(204)
  })

  installTwoFactorMock({ on, tf, user, admin, stepUp, signIn, markFreshAuth })

  // ---------- admin ----------
  const forbidden = () => err(403, 'forbidden', 'platform admin only')
  on('GET', '/platform/sso', () => {
    if (!admin()) return forbidden()
    const base = typeof location === 'undefined' ? 'https://panel.example.com' : location.origin
    return json(200, {
      providers: [providers.google, providers.oidc],
      callback_urls: { google: `${base}/api/v1/auth/sso/google/callback`, oidc: `${base}/api/v1/auth/sso/oidc/callback` },
    })
  })
  on('PUT', '/platform/sso/:p', (m, b) => {
    if (!admin()) return forbidden()
    const id = m[1] as SsoProviderId
    const cur = providers[id]
    if (!cur) return err(404, 'not_found', 'unknown provider')
    const clientId = String(b?.client_id ?? '').trim()
    const secretSet = b?.client_secret === undefined ? cur.secret_set : !!b.client_secret
    const next: SsoProviderView = { ...cur, enabled: !!b?.enabled, client_id: clientId, secret_set: secretSet, updated_at: new Date().toISOString() }
    if (typeof b?.client_secret === 'string') next.secret_last4 = b.client_secret.slice(-4)
    if (id === 'oidc') {
      const name = String(b?.display_name ?? '').trim()
      if (!name || [...name].length > 40) return err(422, 'invalid', 'display name must be 1-40 characters', 'display_name')
      const scopes: string[] = Array.isArray(b?.scopes) && b.scopes.length ? b.scopes : ['openid', 'email', 'profile']
      if (scopes.some((s) => !/^[\x21-\x7e]+$/.test(s))) return err(422, 'invalid', 'scopes must be printable tokens', 'scopes')
      Object.assign(next, { display_name: name, issuer: String(b?.issuer ?? '').trim(), scopes: scopes.includes('openid') ? scopes : ['openid', ...scopes] })
    }
    if (next.enabled) {
      if (!clientId) return err(422, 'invalid', 'enabling needs a client ID', 'client_id')
      if (!secretSet) return err(422, 'invalid', 'enabling needs a client secret', 'client_secret')
      if (id === 'oidc' && (!/^https:\/\/[^\s]+$/.test(next.issuer) || next.issuer.includes('bad'))) return err(422, 'invalid', 'could not load the OpenID configuration of this issuer', 'issuer')
    }
    providers[id] = next
    return json(200, next)
  })
}
