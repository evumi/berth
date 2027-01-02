import * as React from 'react'
import { createFileRoute, useNavigate } from '@tanstack/react-router'
import { ArrowLeft, Database, RefreshCw } from 'lucide-react'
import { api } from '@/lib/api'
import type { DatabaseRows } from '@/lib/types'
import { useServiceEnv } from '@/components/service-ctx'
import { toastError } from '@/components/toast-error'
import { can, canEditArchitecture, canQueryDatabase, useEffectiveProjectRole, useOrgRole } from '@/components/shell'
import { useT } from '@/i18n'
import { Button } from '@/components/ui/button'
import { Card, CardBody } from '@/components/ui/card'
import { Callout, EmptyState } from '@/components/ui/feedback'
import { DataTable } from '@/components/ui/data-table'
import { DatabasePicker, hasDatabases, useInstanceDatabases } from '@/components/database-picker'
import { DatabaseWorkbench, type WorkbenchTab } from '@/components/database-workbench'
import { DatabaseImportCard } from '@/components/database-import'

export const Route = createFileRoute('/o/$org/services/$service/data')({
  // ?db=3 is parsed as a number; Redis databases are numbers.
  validateSearch: (s: Record<string, unknown>): { db?: string } => {
    const db = typeof s.db === 'number' ? String(s.db) : s.db
    return typeof db === 'string' && db && db.length <= 200 ? { db } : {}
  },
  component: DataPage,
})

function DataPage() {
  const { org, svc, env } = useServiceEnv()
  const t = useT()
  const orgRole = useOrgRole(org)
  const effRole = useEffectiveProjectRole(org, svc.project_id)
  const allowed = canQueryDatabase(effRole, env.kind, false)
  const navigate = useNavigate()
  // Survives the remount on a database change: someone writing SQL stays on the SQL tab.
  const tab = React.useRef<WorkbenchTab>('data')
  const setTab = React.useCallback((next: WorkbenchTab) => { tab.current = next }, [])
  const kind = svc.source.database_kind ?? ''
  const selectable = svc.source.type === 'database' && hasDatabases(kind)
  const named = Route.useSearch().db ?? ''
  const database = selectable ? named : ''
  const canWriteSQL = canQueryDatabase(effRole, env.kind, true)
  const databases = useInstanceDatabases(org, svc.id, env.id, allowed && selectable)
  if (!allowed) return <Callout>{t.databaseData.denied}</Callout>
  if (svc.source.type !== 'database') return <Callout>{t.databaseData.notDatabase}</Callout>
  const picker = selectable
    ? (disabled: boolean) => (
        <DatabasePicker list={databases.data} failed={databases.isError} redis={kind === 'redis'} value={database} disabled={disabled}
          onChange={(db) => void navigate({ to: '.', search: (prev: Record<string, unknown>) => ({ ...prev, db: db || undefined }), replace: true })} />
      )
    : undefined
  // The database is part of the key: SQL, results and write mode never carry over to another one.
  const view = ['postgres', 'mysql', 'libsql'].includes(svc.source.database_kind ?? '') ? (
    <DatabaseWorkbench key={`${org}/${svc.id}/${env.id}/${effRole}/${env.kind}/${database}`} org={org} service={svc} environment={env} owner={canWriteSQL} database={database} databaseName={database || databases.data?.default} picker={picker} defaultTab={tab.current} onTabChange={setTab} />
  ) : (
    <Browser key={`${org}/${svc.id}/${env.id}/${database}`} org={org} service={svc.id} env={env.id} database={database} picker={picker} />
  )
  // Dump imports (postgres, mysql, mongodb): listing requires architecture role; staging/starting requires org owner.
  if (!['postgres', 'mysql', 'mongodb'].includes(svc.source.database_kind ?? '') || !canEditArchitecture(effRole)) return view
  return (
    <div className="flex min-w-0 flex-col gap-6">
      {view}
      <div className="border-t border-border-light pt-6">
        <DatabaseImportCard key={`${org}/${svc.id}/${env.id}`} org={org} service={svc} environment={env} owner={can(orgRole, 'owner')} />
      </div>
    </div>
  )
}

type Position = { collection?: string; schema?: string; offset?: number; cursor?: string }

function Browser({ org, service, env, database, picker }: { org: string; service: string; env: string; database: string; picker?: (disabled: boolean) => React.ReactNode }) {
  const t = useT()
  const h = t.databaseData
  const [result, setResult] = React.useState<DatabaseRows | null>(null)
  const [position, setPosition] = React.useState<Position>({})
  const [busy, setBusy] = React.useState(false)
  const [history, setHistory] = React.useState<Position[]>([])
  const pending = React.useRef<AbortController | null>(null)

  const load = async (p: Position) => {
    pending.current?.abort()
    const control = new AbortController()
    pending.current = control
    setResult(null)
    setBusy(true)
    setPosition(p)
    try {
      const value = await api.browseDatabase(org, service, env, database ? { ...p, database } : p, control.signal)
      if (!control.signal.aborted) setResult(value)
    } catch (e) {
      if (!control.signal.aborted) toastError(t, e)
    } finally {
      if (pending.current === control) setBusy(false)
    }
  }

  React.useEffect(() => {
    const clear = () => {
      if (document.hidden) {
        pending.current?.abort()
        setResult(null)
        setBusy(false)
      }
    }
    document.addEventListener('visibilitychange', clear)
    return () => {
      pending.current?.abort()
      document.removeEventListener('visibilitychange', clear)
    }
  }, [])

  const choose = (row: string[]) => {
    if (!result?.objects) return
    const n = result.columns.indexOf('name')
    const s = result.columns.indexOf('schema')
    if (n < 0) return
    setHistory([])
    void load({ collection: row[n], schema: s < 0 ? undefined : row[s] })
  }

  const columns = React.useMemo(
    () =>
      result?.columns.map((name, i) => ({
        id: String(i),
        accessorFn: (row: string[]) => row[i] ?? '',
        header: name,
        cell: ({ row }: { row: { original: string[] } }) =>
          result.objects && name === 'name' ? (
            <Button variant="ghost" size="sm" onClick={() => choose(row.original)}>
              {row.original[i]}
            </Button>
          ) : (
            <span className="block max-w-[32rem] whitespace-pre-wrap break-all font-mono text-xs">{row.original[i]}</span>
          ),
      })) ?? [],
    [result],
  )

  return (
    <div className="flex min-w-0 flex-col gap-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          {position.collection && (
            <Button size="sm" variant="ghost" onClick={() => { setHistory([]); void load({}) }} disabled={busy}>
              <ArrowLeft />
              {h.back}
            </Button>
          )}
          <span className="min-w-0 break-all text-lg font-medium text-title">{position.collection ?? h.objects}</span>
        </div>
        <div className="flex min-w-0 items-center gap-2">
          {picker?.(busy)}
          <Button size="sm" variant="primary" loading={busy} onClick={() => void load(position)}>
            {!busy && <RefreshCw />}
            {h.open}
          </Button>
        </div>
      </div>
      <p className="font-desc text-sm text-description">{h.hint}</p>
      {!result && !busy && <Callout>{h.cleared}</Callout>}
      {result && (
        <Card>
          <CardBody className="min-w-0 py-0">
            {result.rows.length ? (
              <DataTable columns={columns} data={result.rows} />
            ) : (
              <EmptyState icon={Database} title={h.empty} className="py-8" />
            )}
          </CardBody>
        </Card>
      )}
      {result && (
        <div className="flex items-center justify-between gap-3 border-t border-border-light pt-3">
          <p className="font-desc text-sm tabular-nums text-description">{result.rows.length} {h.rows}</p>
          <div className="flex gap-2">
            <Button
              size="sm"
              disabled={busy || history.length === 0}
              onClick={() => {
                const p = history.at(-1)!
                setHistory(history.slice(0, -1))
                void load(p)
              }}
            >
              {h.previous}
            </Button>
            <Button
              size="sm"
              disabled={busy || !result.more}
              onClick={() => {
                setHistory([...history, position])
                void load({ ...position, offset: (position.offset ?? 0) + 50, cursor: result.cursor })
              }}
            >
              {h.next}
            </Button>
          </div>
        </div>
      )}
    </div>
  )
}
