import { describe, expect, it } from 'vitest'
import { Package, Sparkles } from 'lucide-react'
import { TEMPLATE_CATEGORIES, knownCategory, matchesTemplate, resolveCategory, usedCategories } from './template-categories'
import { templateIcon } from '@/components/template-install'

describe('template categories', () => {
  it('lists only categories that have templates, in the fixed order, and ignores unknown ones', () => {
    const items = [{ category: 'search' }, { category: 'ai' }, { category: 'ai' }, { category: 'from-the-future' }, {}]
    expect(usedCategories(items)).toEqual(['ai', 'search'])
    expect(usedCategories([])).toEqual([])
    expect(knownCategory('from-the-future')).toBeUndefined()
    expect(TEMPLATE_CATEGORIES).toContain('other')
  })

  it('falls back by known template id when catalog omits category, while explicit category wins', () => {
    expect(resolveCategory({ id: 'evumi' })).toBe('analytics')
    expect(resolveCategory({ id: 'n8n' })).toBe('automation')
    expect(resolveCategory({ id: 'evumi', category: 'monitoring' })).toBe('monitoring')
    expect(resolveCategory({ id: 'evumi', category: 'from-the-future' })).toBeUndefined()
    expect(usedCategories([{ id: 'evumi' }, { id: 'n8n' }])).toEqual(['analytics', 'automation'])
  })

  it('combines search and category', () => {
    const a = { name: 'Open WebUI', category: 'ai' }
    const b = { name: 'Gitea', category: 'development' }
    expect(matchesTemplate(a, 'chat for models', '', null)).toBe(true)
    expect(matchesTemplate(a, 'chat for models', '', 'ai')).toBe(true)
    expect(matchesTemplate(b, 'git service', '', 'ai')).toBe(false)
    expect(matchesTemplate(a, 'chat for models', 'chat', 'ai')).toBe(true)
    expect(matchesTemplate(a, 'chat for models', 'git', 'ai')).toBe(false)
    expect(matchesTemplate(a, 'chat for models', 'webui', null)).toBe(true)
  })

  it('falls back to the category icon for an unknown template icon', () => {
    expect(templateIcon({ id: 'brand-new', icon: 'brand-new', category: 'ai' })).toBe(Sparkles)
    expect(templateIcon({ id: 'brand-new', icon: 'brand-new', category: 'nonsense' })).toBe(Package)
    expect(templateIcon({ id: 'brand-new', icon: 'brand-new' })).toBe(Package)
  })
})
