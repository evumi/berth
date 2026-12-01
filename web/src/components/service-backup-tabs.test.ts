import { describe, expect, it } from 'vitest'
import { SERVICE_BACKUP_TABS, backupPanelId, backupTabId, isServiceBackupTab } from './service-backup-tabs'

describe('service-backup-tabs', () => {
  it('accepts every defined backup tab and rejects unknown values', () => {
    for (const tab of SERVICE_BACKUP_TABS) {
      expect(isServiceBackupTab(tab)).toBe(true)
      expect(backupTabId(tab)).toBe(`svc-backup-tab-${tab}`)
      expect(backupPanelId(tab)).toBe(`svc-backup-panel-${tab}`)
    }
    expect(isServiceBackupTab('general')).toBe(false)
    expect(isServiceBackupTab('')).toBe(false)
    expect(isServiceBackupTab(undefined)).toBe(false)
    expect(isServiceBackupTab(42)).toBe(false)
  })
})
