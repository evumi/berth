import { Bird, Package, Waypoints } from 'lucide-react'
import { describe, expect, it } from 'vitest'
import type { TemplateDatabase, TemplateDatabaseChoice } from '@/lib/types'
import { defaultDBChoiceMode, isDBChoiceMissing, templateIcon, templateVariableHint } from './template-install'

const existing: TemplateDatabase = { name: 'db', kind: 'postgres', link_to: ['app'], env_prefix: 'DATABASE', bind: 'existing' }
const either: TemplateDatabase = { name: 'db2', kind: 'redis', link_to: ['app'], env_prefix: 'CACHE', bind: 'either' }
const fresh: TemplateDatabase = { name: 'db3', kind: 'postgres', link_to: ['app'], env_prefix: 'OTHER', bind: 'new' }

describe('defaultDBChoiceMode', () => {
  it('bind: existing starts as "existing", never "new" (there is no picker to change it)', () => {
    expect(defaultDBChoiceMode('existing')).toBe('existing')
  })
  it('bind: either and bind: new both start as "new"', () => {
    expect(defaultDBChoiceMode('either')).toBe('new')
    expect(defaultDBChoiceMode('new')).toBe('new')
  })
})

describe('isDBChoiceMissing', () => {
  it('a bind: existing database with no choice recorded yet is missing (no default-to-"new" escape hatch)', () => {
    expect(isDBChoiceMissing([existing], {})).toBe(true)
  })
  it('a bind: existing database becomes not-missing once a service is picked', () => {
    const choices: Record<string, TemplateDatabaseChoice> = { DATABASE: { mode: 'existing', service_id: 'svc_1' } }
    expect(isDBChoiceMissing([existing], choices)).toBe(false)
  })
  it('bind: either with no choice recorded defaults to "new" and is never missing', () => {
    expect(isDBChoiceMissing([either], {})).toBe(false)
  })
  it('bind: either explicitly switched to "existing" is missing until a service is picked', () => {
    const choices: Record<string, TemplateDatabaseChoice> = { CACHE: { mode: 'existing' } }
    expect(isDBChoiceMissing([either], choices)).toBe(true)
  })
  it('bind: new is never bindable input here, but is never missing either way', () => {
    expect(isDBChoiceMissing([fresh], {})).toBe(false)
  })
  it('one missing choice among several is enough to block', () => {
    const choices: Record<string, TemplateDatabaseChoice> = { CACHE: { mode: 'existing', service_id: 'svc_2' } }
    expect(isDBChoiceMissing([existing, either], choices)).toBe(true)
  })
})

describe('templateIcon', () => {
  it('maps the remote catalog icons it knows', () => {
    expect(templateIcon({ id: 'magpie', icon: 'magpie' })).toBe(Bird)
    expect(templateIcon({ id: 'sub2api', icon: 'sub2api' })).toBe(Waypoints)
  })
  it('falls back to the id, then to a generic icon', () => {
    expect(templateIcon({ id: 'magpie', icon: 'unknown' })).toBe(Bird)
    expect(templateIcon({ id: 'brand-new', icon: 'brand-new' })).toBe(Package)
    expect(templateIcon({ id: 'x', icon: '' })).toBe(Package)
    expect(templateIcon({ id: 'constructor', icon: 'toString' })).toBe(Package)
  })
})

describe('templateVariableHint', () => {
  const derivedFrom = (from: string) => `Derived from ${from}`
  it('appends the derived source for bcrypt variables with from', () => {
    expect(templateVariableHint('Admin hash', { generate: 'bcrypt', from: 'ADMIN_PASSWORD' }, derivedFrom)).toBe('Admin hash · Derived from ADMIN_PASSWORD')
    expect(templateVariableHint('', { generate: 'bcrypt', from: 'ADMIN_PASSWORD' }, derivedFrom)).toBe('Derived from ADMIN_PASSWORD')
  })
  it('leaves non-bcrypt or sourceless variables unchanged', () => {
    expect(templateVariableHint('Admin pass', { generate: 'password' }, derivedFrom)).toBe('Admin pass')
    expect(templateVariableHint('Admin hash', { generate: 'bcrypt' }, derivedFrom)).toBe('Admin hash')
  })
})
