import { describe, expect, it } from 'vitest'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { RuleRow } from './waf-rules'
import type { WAFRule } from '@/lib/waf'

const rule: WAFRule = { id: 'wfr_1', code: 970002, name: 'Admin allowlist', enabled: true, action: 'block', scope: 'production', preset: { id: 'admin-allowlist', version: 1 },
  conditions: [{ field: 'path', op: 'under', values: ['/admin'] }, { field: 'client_ip', op: 'in', values: ['203.0.113.0/24'], not: true }] }
const render = (p: { writable?: boolean; updateTo?: number; enabled?: boolean } = {}) => renderToStaticMarkup(createElement(RuleRow, {
  rule: { ...rule, enabled: p.enabled ?? true }, writable: p.writable ?? true, flash: false, updateTo: p.updateTo, titleOf: id => id, pending: false,
  onToggle: () => {}, onEdit: () => {}, onRemove: () => {}, onReview: () => {},
}))

// Server rendering has no stored language, so the copy is the default (zh).
describe('RuleRow', () => {
  it('shows code, name, action, scope, conditions and preset origin', () => {
    const html = render()
    for (const s of ['970002', 'Admin allowlist', '/admin', '203.0.113.0/24', 'admin-allowlist']) expect(html).toContain(s)
    expect(html).toContain('id="waf-rule-970002"')
  })
  it('lets writers edit and delete, and viewers only read', () => {
    expect(render()).toContain('aria-label="编辑 Admin allowlist"')
    expect(render()).toContain('aria-label="删除 Admin allowlist"')
    expect((render().match(/<button/g) ?? []).length).toBeGreaterThanOrEqual(3)
    const ro = render({ writable: false })
    expect(ro).toContain('disabled=""')
    expect(ro).not.toContain('lucide-pencil')
    expect(ro).not.toContain('lucide-trash')
  })
  it('hints at an update only when there is one', () => {
    expect(render()).not.toContain('预设有新版本')
    expect(render({ updateTo: 2 })).toContain('预设有新版本')
  })
})
