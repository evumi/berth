import { describe, expect, it } from 'vitest'
import { connectOutcome, localReturnTo, withTimezone } from './analytics'

describe('localReturnTo', () => {
  it('turns the SDK page URL into a panel path', () => {
    const page = `https://panel.test/o/acme/services/svc_1/analytics?tab=pages#top`
    expect(JSON.parse(localReturnTo(JSON.stringify({ providerId: 'p', returnTo: page }), 'https://panel.test'))).toEqual({ providerId: 'p', returnTo: '/o/acme/services/svc_1/analytics?tab=pages#top' })
  })
  it('leaves paths, other origins and other bodies alone', () => {
    for (const body of [JSON.stringify({ returnTo: '/o/acme' }), JSON.stringify({ returnTo: 'https://elsewhere.test/o/acme' }), 'not json', JSON.stringify({ url: 'x' })]) expect(localReturnTo(body, 'https://panel.test')).toBe(body)
  })
})

describe('withTimezone', () => {
  it('adds the zone to an object body only', () => {
    expect(JSON.parse(withTimezone(JSON.stringify({ providerId: 'p' }), 'Asia/Shanghai'))).toEqual({ providerId: 'p', timezone: 'Asia/Shanghai' })
    for (const body of ['not json', '[1]', 'null']) expect(withTimezone(body, 'Asia/Shanghai')).toBe(body)
    expect(withTimezone('{"a":1}', '')).toBe('{"a":1}')
  })
})

describe('connectOutcome', () => {
  it.each([
    ['https://panel.test/o/a/services/s/analytics', 'https://panel.test/o/a/services/s/analytics', null],
    ['https://panel.test/x?evumi_connect=failed&evumi_error=access_denied', 'https://panel.test/x', 'failed'],
    ['https://panel.test/x?env=env_1&evumi_connect=cancelled', 'https://panel.test/x?env=env_1', 'cancelled'],
    ['https://panel.test/x?evumi_connect=connected#top', 'https://panel.test/x#top', 'connected'],
  ])('%s', (href, clean, result) => {
    expect(connectOutcome(href)).toEqual({ href: clean, result })
  })
})
