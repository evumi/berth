import { describe, expect, it } from 'vitest'
import { installGeoMock } from './geo'
import type { GeoView } from '@/lib/geo'

type Handler = (m: RegExpMatchArray, body: any, url: URL) => Response | Promise<Response>

function setup() {
  const routes: { method: string; re: RegExp; h: Handler }[] = []
  installGeoMock((method, path, h) =>
    routes.push({ method, re: new RegExp(`^${path.replace(/:\w+/g, '([^/]+)')}$`), h }),
  )
  return async (method: string, path: string, body?: unknown) => {
    const r = routes.find((x) => x.method === method && x.re.test(path))!
    const res = await r.h(path.match(r.re)!, body, new URL(path, 'https://panel.test'))
    return (await res.json()) as GeoView
  }
}

describe('platform geo settings: city headers', () => {
  it('are off by default', async () => {
    const call = setup()
    const v = await call('GET', '/platform/geo')
    expect(v.settings.city).toBe(false)
    expect(v.nodes.every((n) => !n.city && !n.database)).toBe(true)
  })

  it('switch on and off with the toggle, and a PUT without the field turns them off', async () => {
    const call = setup()
    const on = await call('PUT', '/platform/geo', { enabled: false, default_node: '', rules: [], city: true })
    expect(on.settings.city).toBe(true)
    expect(on.settings.enabled).toBe(false)
    await new Promise((r) => setTimeout(r, 1600))
    const ready = await call('GET', '/platform/geo')
    expect(ready.nodes.length).toBeGreaterThan(0)
    for (const n of ready.nodes) {
      expect(n.state).toBe('ready')
      expect(n.city).toBe(true)
      expect(n.database).toBe('dbip-city-lite-2026-12')
      expect(n.bytes).toBeGreaterThan(100 << 20)
    }
    const off = await call('PUT', '/platform/geo', { enabled: false, default_node: '', rules: [] })
    expect(off.settings.city).toBe(false)
    expect(off.nodes.every((n) => n.state === 'disabled')).toBe(true)
  })
})
