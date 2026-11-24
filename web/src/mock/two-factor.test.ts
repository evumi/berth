import { describe, expect, it } from 'vitest'
import { createTwoFactorMock, installTwoFactorMock } from './two-factor'
import type { User } from '@/lib/types'

type Handler = (match: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>
const user: User = { id: 'usr_lin', email: 'lin@harbor.dev', name: 'Lin', created_at: '' }

function setup(opts: { on?: boolean; stale?: boolean; admin?: boolean } = {}) {
  const routes: { method: string; re: RegExp; handler: Handler }[] = []
  const tf = createTwoFactorMock((name, fallback) => (name === 'twofactor' && opts.on ? 'on' : fallback))
  let signedIn = 0, fresh = 0
  installTwoFactorMock({
    on: (method, path, handler) => routes.push({ method, re: new RegExp(`^${path.replace(/:\w+/g, '([^/]+)')}$`), handler }),
    tf, user: () => user, admin: () => opts.admin ?? true,
    stepUp: () => (opts.stale ? new Response(JSON.stringify({ error: { code: 'reauth_required', message: 'x' } }), { status: 403 }) : null),
    signIn: () => { signedIn++ }, markFreshAuth: () => { fresh++ },
  })
  const call = async (method: string, path: string, body?: unknown) => {
    const route = routes.find((r) => r.method === method && r.re.test(path))!
    const res = await route.handler(path.match(route.re)!, body, new URL(path, 'https://panel.test'))
    return { status: res.status, body: res.status === 204 ? undefined : await res.json() }
  }
  return { tf, call, counts: () => ({ signedIn, fresh }) }
}

describe('two-factor mock contract', () => {
  it('enrolls: start, wrong code, confirm, ten recovery codes, then it is on', async () => {
    const { call, tf } = setup()
    expect(tf.status()).toMatchObject({ enabled: false, pending: false })
    expect((await call('POST', '/account/two-factor/totp/enable', { code: '123456' })).status).toBe(409) // not started
    const start = await call('POST', '/account/two-factor/totp/start')
    expect(start.status).toBe(200)
    expect(start.body.secret).toMatch(/^[A-Z2-7]{32}$/)
    expect(start.body.uri).toContain('otpauth://totp/')
    expect(start.body.uri).toContain(`secret=${start.body.secret}`)
    expect(tf.status().pending).toBe(true)
    const bad = await call('POST', '/account/two-factor/totp/enable', { code: '000000' })
    expect(bad.status).toBe(422)
    expect(bad.body.error.field).toBe('code')
    const ok = await call('POST', '/account/two-factor/totp/enable', { code: '123456' })
    expect(ok.status).toBe(200)
    expect(ok.body.recovery_codes).toHaveLength(10)
    for (const c of ok.body.recovery_codes) expect(c).toMatch(/^[0-9a-hjkmnp-tv-z]{6}-[0-9a-hjkmnp-tv-z]{6}$/)
    expect(tf.status()).toMatchObject({ enabled: true, pending: false, recovery_codes_remaining: 10 })
    expect((await call('POST', '/account/two-factor/totp/start')).status).toBe(409)
  })

  it('asks for a code on the changes that add a way in, 422 and never 401', async () => {
    const off = setup()
    expect(off.tf.gate({})).toBeNull()
    const { tf } = setup({ on: true })
    const none = tf.gate({})!
    expect(none.status).toBe(422)
    expect((await none.json()).error).toMatchObject({ code: 'two_factor_required', field: 'code' })
    expect(tf.gate({ code: '000000' })!.status).toBe(422)
    expect(tf.gate({ code: '123456' })).toBeNull()
  })

  it('needs a recent authentication to enroll, disable or regenerate', async () => {
    const { call } = setup({ on: true, stale: true })
    for (const [path, body] of [['/account/two-factor/totp/start', {}], ['/account/two-factor/disable', { code: '123456' }], ['/account/two-factor/recovery-codes', { code: '123456' }]] as const) {
      const r = await call('POST', path, body)
      expect(r.status, path).toBe(403)
      expect(r.body.error.code).toBe('reauth_required')
    }
  })

  it('signs in in two steps: a challenge, wrong codes, then a right one; recovery codes work once', async () => {
    const { tf, call, counts } = setup({ on: true })
    const first = await tf.challenge()!.json()
    expect(first).toMatchObject({ two_factor_required: true, expires_in: 300 })
    expect(counts().signedIn).toBe(0)
    expect((await call('POST', '/auth/login/2fa', { challenge: first.challenge })).body.error.code).toBe('two_factor_required')
    const wrong = await call('POST', '/auth/login/2fa', { challenge: first.challenge, code: '000000' })
    expect(wrong.status).toBe(401)
    expect(wrong.body.error.code).toBe('bad_code')
    expect((await call('POST', '/auth/login/2fa', { challenge: first.challenge, code: '654321' })).status).toBe(200)
    expect(counts().signedIn).toBe(1)
    expect((await call('POST', '/auth/login/2fa', { challenge: first.challenge, code: '654321' })).status).toBe(404) // single use

    // Regenerate to learn a code, then use it twice.
    const next = await tf.challenge()!.json()
    const codes = (await call('POST', '/account/two-factor/recovery-codes', { code: '123456' })).body.recovery_codes as string[]
    expect((await call('POST', '/auth/login/2fa', { challenge: next.challenge, recovery_code: codes[0]!.toUpperCase() })).status).toBe(200)
    const again = await tf.challenge()!.json()
    expect((await call('POST', '/auth/login/2fa', { challenge: again.challenge, recovery_code: codes[0] })).status).toBe(401)
    expect(tf.status().recovery_codes_remaining).toBe(9)
  })

  it('five wrong codes end the challenge', async () => {
    const { tf, call } = setup({ on: true })
    const { challenge } = await tf.challenge()!.json()
    for (let i = 0; i < 5; i++) expect((await call('POST', '/auth/login/2fa', { challenge, code: '000000' })).status).toBe(401)
    expect((await call('POST', '/auth/login/2fa', { challenge, code: '123456' })).status).toBe(404)
  })

  it('turns off with a code and has no challenge afterwards', async () => {
    const { tf, call } = setup({ on: true })
    expect((await call('POST', '/account/two-factor/disable', {})).status).toBe(422)
    expect((await call('POST', '/account/two-factor/disable', { code: '000000' })).status).toBe(422) // never 401 on a signed-in session
    expect((await call('POST', '/account/two-factor/disable', { code: '123456' })).status).toBe(204)
    expect(tf.challenge()).toBeNull()
    expect((await call('POST', '/account/two-factor/disable', { code: '123456' })).status).toBe(409)
  })

  it('lets an admin reset another user, not themselves, and lists who has it', async () => {
    const { tf, call } = setup({ on: true })
    const users = tf.listUsers([user, { ...user, id: 'usr_chen' }, { ...user, id: 'usr_wu' }])
    expect(users.map((u) => u.two_factor)).toEqual([true, true, false])
    expect((await call('DELETE', '/platform/accounts/users/usr_lin/two-factor')).status).toBe(409)
    expect((await call('DELETE', '/platform/accounts/users/usr_wu/two-factor')).status).toBe(404)
    expect((await call('DELETE', '/platform/accounts/users/usr_chen/two-factor')).status).toBe(204)
    expect(tf.listUsers([{ ...user, id: 'usr_chen' }])[0]!.two_factor).toBe(false)
  })

  it('only admins reset', async () => {
    const { call } = setup({ admin: false })
    expect((await call('DELETE', '/platform/accounts/users/usr_chen/two-factor')).status).toBe(403)
  })
})
