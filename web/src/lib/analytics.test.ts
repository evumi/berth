import { describe, expect, it } from 'vitest'
import { localReturnTo } from './analytics'

describe('localReturnTo', () => {
  it('turns the SDK page URL into a panel path', () => {
    const page = `https://panel.test/o/acme/services/svc_1/analytics?tab=pages#top`
    expect(JSON.parse(localReturnTo(JSON.stringify({ providerId: 'p', returnTo: page }), 'https://panel.test'))).toEqual({ providerId: 'p', returnTo: '/o/acme/services/svc_1/analytics?tab=pages#top' })
  })
  it('leaves paths, other origins and other bodies alone', () => {
    for (const body of [JSON.stringify({ returnTo: '/o/acme' }), JSON.stringify({ returnTo: 'https://elsewhere.test/o/acme' }), 'not json', JSON.stringify({ url: 'x' })]) expect(localReturnTo(body, 'https://panel.test')).toBe(body)
  })
})
