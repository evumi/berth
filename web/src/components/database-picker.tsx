import { useQuery } from '@tanstack/react-query'
import { Database } from 'lucide-react'
import { useT } from '@/i18n'
import { api } from '@/lib/api'
import { Button } from '@/components/ui/button'
import { qk } from '@/lib/queries'
import type { DatabaseList } from '@/lib/types'
import { NativeSelect } from '@/components/ui/select'

/** Options of the picker. The default database has the value '', so its URL and requests name none. */
export function databaseOptions(list: DatabaseList, selected: string, redis: boolean) {
  const label = (name: string) => (redis ? `db${name}` : name)
  const named = list.databases.filter((name) => name !== list.default)
  // A link may name a database that is gone; showing another one as selected would be a lie.
  if (selected && selected !== list.default && !named.includes(selected)) named.push(selected)
  return [{ value: '', label: label(list.default) }, ...named.map((name) => ({ value: name, label: label(name) }))]
}

/** Engines whose instances hold several databases; a libSQL server is one. */
export const hasDatabases = (kind: string) => ['postgres', 'mysql', 'mongodb', 'redis'].includes(kind)

/** The list fails while the database is busy or restarting, and an old agent may be updated while
 *  the page is open: without polling the picker would stay away until the next visit. */
export const listRefetchInterval = (state: { status: string; data?: DatabaseList }) =>
  state.status === 'error' || state.data?.supported === false ? 15_000 : false

export function useInstanceDatabases(org: string, service: string, environment: string, enabled: boolean) {
  return useQuery({
    queryKey: qk.instanceDatabases(org, service, environment),
    queryFn: ({ signal }) => api.instanceDatabases(org, service, environment, signal),
    enabled,
    refetchInterval: (query) => listRefetchInterval(query.state),
  })
}

export function DatabasePicker({ list, failed, redis, value, disabled, onChange }: {
  list?: DatabaseList; failed: boolean; redis: boolean; value: string; disabled?: boolean; onChange: (database: string) => void
}) {
  const t = useT()
  if (!list?.supported) {
    if (!list && !failed) return null
    // Without a list there is no picker, but a link may have named a database: offer the way back.
    return <>
      {list && <span className="text-xs text-helper">{t.databaseData.databaseUpdate}</span>}
      {value && <Button size="sm" variant="outline" disabled={disabled} onClick={() => onChange('')}>{t.databaseData.databaseDefault}</Button>}
    </>
  }
  const options = databaseOptions(list, value, redis)
  return (
    <NativeSelect
      appearance="chip"
      className="my-1 max-w-48 shrink-0"
      aria-label={t.databaseData.database}
      leading={<Database className="size-3.5 text-helper" />}
      value={value === list.default ? '' : value}
      disabled={disabled}
      onChange={(event) => onChange(event.target.value)}
    >
      {options.map((option) => <option key={option.value} value={option.value}>{option.label}</option>)}
    </NativeSelect>
  )
}
