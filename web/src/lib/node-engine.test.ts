import { describe, expect, it } from 'vitest'
import { engineName, enginesLabel, nodeEngineLabel } from './node-engine'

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

describe('enginesLabel', () => {
  it.each([
    [['docker'], 'Docker'],
    [['podman', 'docker', 'docker'], 'Docker · Podman'],
    [['nerdctl'], 'nerdctl'],
    [[], ''],
    [undefined, ''],
  ])('%j', (engines, want) => {
    expect(enginesLabel(engines)).toBe(want)
  })
  it('engineName keeps an unknown engine as is', () => {
    expect(engineName('podman')).toBe('Podman')
    expect(engineName('x')).toBe('x')
  })
})
