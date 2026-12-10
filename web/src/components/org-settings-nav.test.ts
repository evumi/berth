import { describe, expect, it } from 'vitest'
import {
  ORG_GENERAL_SECTIONS,
  currentOrgGeneralSection,
  isOrgGeneralSection,
} from './org-settings-nav'

describe('org general settings navigation', () => {
  it('recognizes valid general settings tabs and defaults unknown values to general', () => {
    expect(ORG_GENERAL_SECTIONS).toEqual(['general', 'terminal', 'staticStorage'])
    expect(isOrgGeneralSection('general')).toBe(true)
    expect(isOrgGeneralSection('terminal')).toBe(true)
    expect(isOrgGeneralSection('staticStorage')).toBe(true)
    expect(isOrgGeneralSection('unknown')).toBe(false)
    expect(isOrgGeneralSection(undefined)).toBe(false)
    expect(currentOrgGeneralSection({})).toBe('general')
    expect(currentOrgGeneralSection({ section: 'terminal' })).toBe('terminal')
    expect(currentOrgGeneralSection({ section: 'staticStorage' })).toBe('staticStorage')
    expect(currentOrgGeneralSection({ section: 'invalid' })).toBe('general')
  })
})
