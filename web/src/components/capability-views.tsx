import type * as React from 'react'
import { Tabs } from 'radix-ui'
import { tabCls, tabListCls } from './ui/tabs'

/** Local task views for the project capability pages. */
export function CapabilityViews<T extends string>({ value, onChange, label, options, children }: {
  value: T
  onChange: (value: T) => void
  label: string
  options: { value: T; label: React.ReactNode }[]
  children: React.ReactNode
}) {
  return <Tabs.Root value={value} onValueChange={(next) => onChange(next as T)} className="flex min-w-0 flex-col gap-5">
    <Tabs.List aria-label={label} className={tabListCls}>
      {options.map((option) => <Tabs.Trigger key={option.value} value={option.value} className={tabCls(value === option.value)}>{option.label}</Tabs.Trigger>)}
    </Tabs.List>
    <Tabs.Content key={value} value={value} className="flex min-w-0 flex-col gap-4 outline-none focus-visible:ring-2 focus-visible:ring-focus">{children}</Tabs.Content>
  </Tabs.Root>
}
