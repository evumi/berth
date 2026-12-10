import { Link } from '@tanstack/react-router'
import { useT } from '@/i18n'
import { cn } from '@/lib/utils'
import { tabCls, tabListCls, useActiveTabScroll } from './ui/tabs'

export const BACKUP_SECTIONS = ['target', 'encryption', 'restore'] as const
export type BackupSection = (typeof BACKUP_SECTIONS)[number]

export function isBackupSection(value: unknown): value is BackupSection {
  return typeof value === 'string' && BACKUP_SECTIONS.some((section) => section === value)
}

export function currentBackupSection(search: { section?: unknown }): BackupSection {
  return isBackupSection(search.section) ? search.section : 'target'
}

export function BackupSectionNav({
  org,
  current,
  className,
}: {
  org: string
  current: BackupSection
  className?: string
}) {
  const t = useT()
  const ref = useActiveTabScroll(current)
  return (
    <nav ref={ref} aria-label={t.backupTarget.title} className={cn(tabListCls, className)}>
      {BACKUP_SECTIONS.map((section) => (
        <Link
          key={section}
          to="/o/$org/settings/backups"
          params={{ org }}
          search={section === 'target' ? {} : { section }}
          aria-current={current === section ? 'page' : undefined}
          className={tabCls(current === section)}
        >
          {t.backupTarget.tabs[section]}
        </Link>
      ))}
    </nav>
  )
}
