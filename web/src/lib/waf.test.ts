import { describe, expect, it } from 'vitest'
import { WAF_RULES_ONLY, wafStateTone } from './waf'

describe('wafStateTone', () => {
  it('shows a rules-only node as a warning, never as a failure', () => {
    expect(WAF_RULES_ONLY).toBe('rules_only')
    expect(wafStateTone('rules_only')).toBe('warn')
    expect(wafStateTone('failed')).toBe('danger')
  })
  it('keeps the other states', () => {
    expect(wafStateTone('running')).toBe('ok')
    expect(wafStateTone('installing')).toBe('progress')
    expect(wafStateTone('starting')).toBe('progress')
    for (const s of ['disabled', 'offline', 'pending', 'unknown']) expect(wafStateTone(s)).toBe('outline')
  })
})
