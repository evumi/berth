import { describe, expect, it } from 'vitest'
import { BACKUP_SECTIONS, currentBackupSection, isBackupSection } from './backup-settings-nav'

describe('backup settings navigation', () => {
  it('recognizes valid backup tabs and defaults unknown values to target', () => {
    expect(BACKUP_SECTIONS).toEqual(['target', 'encryption', 'restore'])
    expect(isBackupSection('target')).toBe(true)
    expect(isBackupSection('encryption')).toBe(true)
    expect(isBackupSection('restore')).toBe(true)
    expect(isBackupSection('other')).toBe(false)
    expect(isBackupSection(undefined)).toBe(false)
    expect(currentBackupSection({})).toBe('target')
    expect(currentBackupSection({ section: 'encryption' })).toBe('encryption')
    expect(currentBackupSection({ section: 'restore' })).toBe('restore')
    expect(currentBackupSection({ section: 'invalid' })).toBe('target')
  })
})
