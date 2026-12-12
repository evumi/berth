import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { describe, expect, it } from 'vitest'
import type { Deployment } from '@/lib/types'
import { sourceLabel } from '../source'
import { DeployProgress } from '../deploy'
import { redirectCycle } from './rules'

describe('static site workbench', () => {
  it('recognizes old upload-only rows as well as explicit static sources', () => {
    expect(sourceLabel({ type: 'static' }, 'static', 'upload')).toBe('upload')
    expect(sourceLabel({ type: 'git', repo_url: '' }, 'static', 'upload')).toBe('upload')
    expect(sourceLabel({ type: 'git', repo_url: 'https://github.com/acme/docs' }, 'static', 'upload')).toBe('acme/docs')
  })

  it.each(['static_upload', 'upload', 'cli', 'mcp', 'fork', 'sandbox', 'rollback', 'push', 'manual'])(
    'shows the right pipeline from queued for %s',
    (trigger) => {
      const deployment = { trigger, status: 'queued' } as Deployment
      const html = renderToStaticMarkup(createElement(DeployProgress, { deployment, events: [], staticSite: true }))
      expect(html.match(/<li /g)).toHaveLength(trigger === 'push' || trigger === 'manual' ? 5 : 4)
      expect(html).toContain('aria-current="step"')
    },
  )

  it('flags literal, parameter and splat cycles but permits same-site SPA fallbacks', () => {
    expect(
      redirectCycle([
        { from: '/a', to: '/b' },
        { from: '/b', to: '/a' },
      ]),
    ).toBe(0)
    expect(redirectCycle([{ from: '/a/:id', to: '/a/:id' }])).toBe(0)
    expect(redirectCycle([{ from: '/dir/*', to: '/dir/:splat' }])).toBe(0)
    expect(redirectCycle([{ from: '/*', to: '/index.html', status: 200 }])).toBe(-1)
    expect(redirectCycle([{ from: '/old', to: 'https://example.org/new' }])).toBe(-1)
  })
})
