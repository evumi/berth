import { describe, expect, it } from 'vitest'
import { apiTokenState, checkApiTokenForm, cloudflareSnippets } from './api-tokens'

describe('apiTokenState', () => {
  const now = Date.parse('2026-10-27T00:00:00Z')
  it('never expires without expires_at', () => {
    expect(apiTokenState({ expires_at: null }, now)).toBe('active')
  })
  it('compares expires_at with now', () => {
    expect(apiTokenState({ expires_at: '2026-10-28T00:00:00Z' }, now)).toBe('active')
    expect(apiTokenState({ expires_at: '2026-10-27T00:00:00Z' }, now)).toBe('expired')
    expect(apiTokenState({ expires_at: 'garbage' }, now)).toBe('expired')
  })
})

describe('checkApiTokenForm', () => {
  it.each([
    [{ name: '', permissions: ['queues:send'], environment_id: 'env' }, 'name'],
    [{ name: '   ', permissions: ['queues:send'], environment_id: 'env' }, 'name'],
    [{ name: 'x'.repeat(65), permissions: ['queues:send'], environment_id: 'env' }, 'name'],
    [{ name: 'w', permissions: ['queues:send'], environment_id: '' }, 'environment_id'],
    [{ name: 'w', permissions: [], environment_id: 'env' }, 'permissions'],
    [{ name: 'worker', permissions: ['queues:consume'], environment_id: 'env' }, undefined],
  ])('%j → %s', (f, want) => {
    expect(checkApiTokenForm(f)).toBe(want)
  })
})

describe('cloudflareSnippets', () => {
  const s = cloudflareSnippets('https://panel.example.com/', 'prj_abc', 'emails')
  it('offers the panel SDK, the node-local SDK and curl', () => {
    expect(s.map((x) => x.id)).toEqual(['sdk', 'local', 'curl'])
  })
  it('points the SDK at the panel /client/v4 with the project id as account_id', () => {
    const sdk = s.find((x) => x.id === 'sdk')!.code
    expect(sdk).toContain("baseURL: 'https://panel.example.com/client/v4'")
    expect(sdk).toContain("const account_id = 'prj_abc'")
    expect(sdk).toContain("const QUEUE = 'emails'")
    for (const m of ['push', 'bulkPush', 'pull', 'ack']) expect(sdk).toContain(`cf.queues.messages.${m}(`)
  })
  it('uses BERTH_CONFIG_URL and BERTH_CONFIG_TOKEN inside Berth', () => {
    const local = s.find((x) => x.id === 'local')!.code
    expect(local).toContain('process.env.BERTH_CONFIG_TOKEN')
    expect(local).toContain('${process.env.BERTH_CONFIG_URL}/client/v4')
  })
  it('builds the Cloudflare REST paths for curl', () => {
    const curl = s.find((x) => x.id === 'curl')!.code
    expect(curl).toContain('BASE=https://panel.example.com/client/v4/accounts/prj_abc/queues/emails')
    for (const p of ['/messages"', '/messages/pull"', '/messages/ack"']) expect(curl).toContain(p)
  })
  it('falls back to a sample queue name', () => {
    expect(cloudflareSnippets('', 'prj_x', '')[2]!.code).toContain('/queues/emails')
  })
})
