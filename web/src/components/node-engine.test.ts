import { describe, expect, it } from 'vitest'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { EngineBadge } from './node-engine'

const html = (container_engine: string, engine_version: string) => renderToStaticMarkup(createElement(EngineBadge, { n: { container_engine, engine_version } }))

describe('EngineBadge', () => {
  it('names the engine with its version and tags it for tests', () => {
    expect(html('podman', '6.1.3')).toMatch(/data-engine="podman"[^>]*>Podman 6\.1\.3</)
    expect(html('docker', '29.5.2')).toMatch(/data-engine="docker"[^>]*>Docker 29\.5\.2</)
  })
  it('shows the name alone until the agent reports a version', () => {
    expect(html('podman', '')).toMatch(/>Podman</)
  })
  it('renders nothing when the panel reports no engine', () => {
    expect(html('', '')).toBe('')
  })
})
