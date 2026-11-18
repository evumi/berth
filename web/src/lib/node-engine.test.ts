import { describe, expect, it } from 'vitest'
import { nodeEngineLabel } from './node-engine'

describe('nodeEngineLabel', () => {
  it.each([
    ['docker', '29.5.2', 'Docker 29.5.2'],
    ['podman', '6.1.3', 'Podman 6.1.3'],
    ['docker', '', 'Docker'],
    ['other', '1.0', 'other 1.0'],
    ['', '', ''],
  ])('%s %s', (container_engine, engine_version, want) => {
    expect(nodeEngineLabel({ container_engine, engine_version })).toBe(want)
  })
})
