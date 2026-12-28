// Pure route search-param validators with zero React/Lucide/Radix imports so route reference
// stubs never pull UI component trees into the initial bundle.

export const BACKUP_SECTIONS = ['target', 'encryption', 'restore'] as const
export type BackupSection = (typeof BACKUP_SECTIONS)[number]

export function isBackupSection(value: unknown): value is BackupSection {
  return typeof value === 'string' && BACKUP_SECTIONS.some((section) => section === value)
}

export function currentBackupSection(search: { section?: unknown }): BackupSection {
  return isBackupSection(search.section) ? search.section : 'target'
}

export const ORG_GENERAL_SECTIONS = ['general', 'terminal', 'staticStorage'] as const
export type OrgGeneralSection = (typeof ORG_GENERAL_SECTIONS)[number]

export function isOrgGeneralSection(value: unknown): value is OrgGeneralSection {
  return typeof value === 'string' && ORG_GENERAL_SECTIONS.some((section) => section === value)
}

export function currentOrgGeneralSection(search: { section?: unknown }): OrgGeneralSection {
  return isOrgGeneralSection(search.section) ? search.section : 'general'
}

export const PLATFORM_SECTIONS = [
  'domain',
  'preview',
  'providers',
  'certificates',
  'git',
  'staticStorage',
  'publicPorts',
  'sandboxes',
  'telemetry',
  'demo',
  'featureFlags',
] as const
export type PlatformSection = (typeof PLATFORM_SECTIONS)[number]

export function isPlatformSection(value: unknown): value is PlatformSection {
  return typeof value === 'string' && PLATFORM_SECTIONS.some((section) => section === value)
}

export function currentPlatformSection(search: { section?: unknown; github_app?: unknown }): PlatformSection {
  return isPlatformSection(search.section) ? search.section : 'domain'
}

export const SERVICE_BACKUP_TABS = ['backups', 'schedule', 'pitr', 'volume', 'restores'] as const
export type ServiceBackupTab = (typeof SERVICE_BACKUP_TABS)[number]

export function isServiceBackupTab(value: unknown): value is ServiceBackupTab {
  return typeof value === 'string' && (SERVICE_BACKUP_TABS as readonly string[]).includes(value)
}

export const backupTabId = (tab: ServiceBackupTab) => `svc-backup-tab-${tab}`
export const backupPanelId = (tab: ServiceBackupTab) => `svc-backup-panel-${tab}`

export const SERVICE_SETTINGS_TABS = ['general', 'deploy', 'networking', 'resources', 'otel', 'danger'] as const
export type ServiceSettingsTab = (typeof SERVICE_SETTINGS_TABS)[number]

export function isServiceSettingsTab(value: unknown): value is ServiceSettingsTab {
  return typeof value === 'string' && (SERVICE_SETTINGS_TABS as readonly string[]).includes(value)
}

export const settingsTabId = (tab: ServiceSettingsTab) => `svc-settings-tab-${tab}`
export const settingsPanelId = (tab: ServiceSettingsTab) => `svc-settings-panel-${tab}`
