import * as React from 'react'
import { Link, useNavigate } from '@tanstack/react-router'
import { cn } from '@/lib/utils'
import { tabCls, tabListCls, useActiveTabScroll } from './ui/tabs'

export const SERVICE_SETTINGS_TABS = ['general', 'deploy', 'networking', 'resources', 'otel', 'danger'] as const
export type ServiceSettingsTab = (typeof SERVICE_SETTINGS_TABS)[number]

export function isServiceSettingsTab(value: unknown): value is ServiceSettingsTab {
  return typeof value === 'string' && (SERVICE_SETTINGS_TABS as readonly string[]).includes(value)
}

export const settingsTabId = (tab: ServiceSettingsTab) => `svc-settings-tab-${tab}`
export const settingsPanelId = (tab: ServiceSettingsTab) => `svc-settings-panel-${tab}`

/**
 * The section strip of the service settings page. Each tab is a link to `?tab=<id>` (general
 * drops the parameter), so deep links and back/forward work; arrow keys move between tabs.
 */
export function ServiceSettingsTabList({
  org,
  service,
  tabs,
  current,
  labels,
  dirty,
  label,
  unsavedLabel,
}: {
  org: string
  service: string
  tabs: readonly ServiceSettingsTab[]
  current: ServiceSettingsTab
  labels: Record<ServiceSettingsTab, string>
  dirty: ReadonlySet<ServiceSettingsTab>
  label: string
  unsavedLabel: string
}) {
  const ref = useActiveTabScroll(current)
  const navigate = useNavigate()
  const onKeyDown = (e: React.KeyboardEvent<HTMLElement>) => {
    const i = tabs.indexOf(current)
    const next = e.key === 'ArrowRight' ? i + 1 : e.key === 'ArrowLeft' ? i - 1 : e.key === 'Home' ? 0 : e.key === 'End' ? tabs.length - 1 : null
    if (next === null) return
    e.preventDefault()
    const tab = tabs[(next + tabs.length) % tabs.length]!
    document.getElementById(settingsTabId(tab))?.focus()
    // Arrowing through the strip replaces the entry, so Back leaves the page instead of stepping
    // through every tab passed on the way.
    void navigate({ to: '/o/$org/services/$service/settings', params: { org, service }, search: (prev) => ({ ...prev, tab: tab === 'general' ? undefined : tab }), replace: true })
  }
  return (
    <div ref={ref as React.RefObject<HTMLDivElement>} role="tablist" aria-label={label} className={tabListCls} onKeyDown={onKeyDown}>
        {tabs.map((tab) => {
          const active = tab === current
          return (
            <Link
              key={tab}
              id={settingsTabId(tab)}
              role="tab"
              to="/o/$org/services/$service/settings"
              params={{ org, service }}
              search={(prev) => ({ ...prev, tab: tab === 'general' ? undefined : tab })}
              aria-selected={active}
              aria-controls={settingsPanelId(tab)}
              tabIndex={active ? 0 : -1}
              // Only the selected tab counts as the current page (general would match any ?tab= otherwise).
              activeOptions={{ exact: true, includeSearch: true }}
              className={cn(tabCls(active), tab === 'danger' && !active && 'hover:text-danger-fg')}
              data-testid={`settings-tab-${tab}`}
            >
              {labels[tab]}
              {dirty.has(tab) && (
                <>
                  <span aria-hidden className="size-1.5 rounded-full bg-primary" />
                  <span className="sr-only">({unsavedLabel})</span>
                </>
              )}
            </Link>
          )
        })}
    </div>
  )
}

/** A tab's panel. Every panel stays mounted so edits survive switching tabs. */
export function ServiceSettingsPanel({ tab, current, children }: { tab: ServiceSettingsTab; current: ServiceSettingsTab; children: React.ReactNode }) {
  return (
    <div role="tabpanel" id={settingsPanelId(tab)} aria-labelledby={settingsTabId(tab)} hidden={tab !== current} data-settings-panel={tab}>
      <div className="flex flex-col gap-6">{children}</div>
    </div>
  )
}
