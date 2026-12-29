import { Link } from '@tanstack/react-router'
import { useT } from '@/i18n'
import { BACKUP_SECTIONS, type BackupSection } from '@/lib/route-sections'
import { cn } from '@/lib/utils'
import { tabCls, tabListCls, useActiveTabScroll } from './ui/tabs'

export { BACKUP_SECTIONS, currentBackupSection, isBackupSection, type BackupSection } from '@/lib/route-sections'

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
