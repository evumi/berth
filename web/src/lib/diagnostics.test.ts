import { describe, expect, it } from 'vitest'
import { argvLine, commandState, cpuCores, imageDigest, isGvisor, memoryPercent } from './diagnostics'

describe('diagnostics helpers', () => {
  it('memoryPercent needs a limit and a reading', () => {
    expect(memoryPercent({ memory_usage_bytes: 256, memory_limit_bytes: 512 })).toBe(50)
    expect(memoryPercent({ memory_usage_bytes: 256, memory_limit_bytes: 0 })).toBeNull()
    expect(memoryPercent({ memory_limit_bytes: 512 })).toBeNull()
    expect(memoryPercent({ memory_usage_bytes: 5000, memory_limit_bytes: 1 })).toBe(999)
  })
  it('argvLine quotes elements whose boundaries would be lost', () => {
    expect(argvLine(['/app/server', '--name', 'my app', '', '--x=***'])).toBe('/app/server --name "my app" "" --x=***')
    expect(argvLine(undefined)).toBe('')
  })
  it('imageDigest prefers the repo digest', () => {
    expect(imageDigest({ repo_digests: ['vikunja/vikunja@sha256:abc'], image_id: 'sha256:img' })).toBe('sha256:abc')
    expect(imageDigest({ image_id: 'sha256:img' })).toBe('sha256:img')
    expect(imageDigest({})).toBe('')
  })
  it('isGvisor is runsc only', () => {
    expect(isGvisor({ runtime: 'runsc' })).toBe(true)
    expect(isGvisor({ runtime: 'runc' })).toBe(false)
    expect(isGvisor({})).toBe(false)
  })
  it('cpuCores', () => {
    expect(cpuCores(500)).toBe('0.5')
    expect(cpuCores(20)).toBe('0.02')
    expect(cpuCores(1500)).toBe('1.5')
  })
  it('commandState distinguishes omitted, present and unset image defaults', () => {
    expect(commandState({ command_omitted: true })).toBe('omitted')
    expect(commandState({ command_omitted: true, entrypoint: ['/app'] })).toBe('omitted')
    expect(commandState({ entrypoint: ['/app'] })).toBe('present')
    expect(commandState({ command: ['serve'] })).toBe('present')
    expect(commandState({})).toBe('none')
    expect(commandState({ entrypoint: [], command: [] })).toBe('none')
  })
})
