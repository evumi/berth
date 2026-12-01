import * as React from 'react'
import { Link, useNavigate } from '@tanstack/react-router'
import { TabCount, tabCls, tabListCls, useActiveTabScroll } from './ui/tabs'

export const SERVICE_BACKUP_TABS = ['backups', 'schedule', 'pitr', 'volume', 'restores'] as const
export type ServiceBackupTab = (typeof SERVICE_BACKUP_TABS)[number]

export function isServiceBackupTab(value: unknown): value is ServiceBackupTab {
  return typeof value === 'string' && (SERVICE_BACKUP_TABS as readonly string[]).includes(value)
}

export const backupTabId = (tab: ServiceBackupTab) => `svc-backup-tab-${tab}`
export const backupPanelId = (tab: ServiceBackupTab) => `svc-backup-panel-${tab}`

/**
 * Underline tab bar for the service backups page. Each tab links to `?tab=<id>`
 * (`backups` drops the parameter), keeping deep links, refresh, and arrow keys working.
 */
export function ServiceBackupTabList({
  org,
  service,
  tabs,
  current,
  labels,
  counts,
  label,
}: {
  org: string
  service: string
  tabs: readonly ServiceBackupTab[]
  current: ServiceBackupTab
  labels: Record<ServiceBackupTab, string>
  counts?: Partial<Record<ServiceBackupTab, number>>
  label: string
}) {
  const ref = useActiveTabScroll(current)
  const navigate = useNavigate()
  const onKeyDown = (e: React.KeyboardEvent<HTMLElement>) => {
    const i = tabs.indexOf(current)
    const next = e.key === 'ArrowRight' ? i + 1 : e.key === 'ArrowLeft' ? i - 1 : e.key === 'Home' ? 0 : e.key === 'End' ? tabs.length - 1 : null
    if (next === null) return
    e.preventDefault()
    const tab = tabs[(next + tabs.length) % tabs.length]!
    document.getElementById(backupTabId(tab))?.focus()
    void navigate({
      to: '/o/$org/services/$service/backups',
      params: { org, service },
      search: (prev) => ({ ...prev, tab: tab === 'backups' ? undefined : tab }),
      replace: true,
    })
  }
  return (
    <div ref={ref as React.RefObject<HTMLDivElement>} role="tablist" aria-label={label} className={tabListCls} onKeyDown={onKeyDown}>
      {tabs.map((tab) => {
        const active = tab === current
        const count = counts?.[tab]
        return (
          <Link
            key={tab}
            id={backupTabId(tab)}
            role="tab"
            to="/o/$org/services/$service/backups"
            params={{ org, service }}
            search={(prev) => ({ ...prev, tab: tab === 'backups' ? undefined : tab })}
            aria-selected={active}
            aria-controls={backupPanelId(tab)}
            tabIndex={active ? 0 : -1}
            activeOptions={{ exact: true, includeSearch: true }}
            className={tabCls(active)}
            data-testid={`backup-tab-${tab}`}
          >
            {labels[tab]}
            {count != null && count > 0 && <TabCount>{count}</TabCount>}
          </Link>
        )
      })}
    </div>
  )
}

export function ServiceBackupPanel({ tab, children }: { tab: ServiceBackupTab; children: React.ReactNode }) {
  return (
    <div role="tabpanel" id={backupPanelId(tab)} aria-labelledby={backupTabId(tab)} data-backup-panel={tab} className="flex min-w-0 flex-col gap-6">
      {children}
    </div>
  )
}
