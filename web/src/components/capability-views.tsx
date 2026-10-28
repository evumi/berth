import type * as React from 'react'
import { Tabs } from 'radix-ui'
import { tabCls, tabListCls } from './ui/tabs'

/** Local task views for the project capability pages. */
export function CapabilityViews<T extends string>({ value, onChange, label, options, actions, children }: {
  value: T
  onChange: (value: T) => void
  label: string
  options: { value: T; label: React.ReactNode }[]
  /** Page-level actions (e.g. a ⋯ menu) at the end of the tab row. */
  actions?: React.ReactNode
  children: React.ReactNode
}) {
  return <Tabs.Root value={value} onValueChange={(next) => onChange(next as T)} className="flex min-w-0 flex-col gap-5">
    {actions ? <div className="flex min-w-0 items-end gap-2">
      <Tabs.List aria-label={label} className={tabListCls + ' min-w-0 flex-1'}>
        {options.map((option) => <Tabs.Trigger key={option.value} value={option.value} className={tabCls(value === option.value)}>{option.label}</Tabs.Trigger>)}
      </Tabs.List>
      <div className="shrink-0 pb-1">{actions}</div>
    </div> : <Tabs.List aria-label={label} className={tabListCls}>
      {options.map((option) => <Tabs.Trigger key={option.value} value={option.value} className={tabCls(value === option.value)}>{option.label}</Tabs.Trigger>)}
    </Tabs.List>}
    <Tabs.Content key={value} value={value} className="flex min-w-0 flex-col gap-4 outline-none focus-visible:ring-2 focus-visible:ring-focus">{children}</Tabs.Content>
  </Tabs.Root>
}
