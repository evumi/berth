import * as React from 'react'
import { Tabs } from 'radix-ui'
import { Play, Square, Table2, RefreshCw } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import type { DatabaseRows, DatabaseQueryInput, DatabaseQueryResult, Environment, Service } from '@/lib/types'
import { useLang, useT } from '@/i18n'
import { Button } from '@/components/ui/button'
import { Checkbox, Input } from '@/components/ui/input'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { SqlEditor } from './sql-editor'
import { envLabel } from '@/components/preview'

type Position = { collection?: string; schema?: string; offset?: number; cursor?: string }
const copy = {
  en: {
    retryIn: (seconds: number) => `Try again in ${seconds}s.`, help: 'Help', database: 'Database', tablePage: (count: number) => `${count} tables on this page`,
    subset: 'Read mode accepts a restricted SELECT / WITH subset. Common pure aggregate, string, numeric, date/time, JSON and window functions are allowed (for example COUNT, now(), date_trunc(), jsonb_build_object(), row_number()). Schema-qualified or quoted calls, comments, dollar quoting, SELECT INTO and data-changing CTEs are rejected.',
    refresh: 'Refresh', loading: 'Loading…', tables: 'Tables', data: 'Data', sql: 'SQL', choose: 'Choose a table to browse.',
    run: 'Run SQL', cancel: 'Cancel', read: 'Read only', write: 'Enable writes', editor: 'SQL editor',
    hint: 'One statement · SELECT / WITH · confirmed INSERT / UPDATE / DELETE · no DDL or transaction commands · 32 KiB SQL · 200 rows / 512 KiB maximum',
    temporary: 'SQL and results are temporary and cleared when this browser tab is hidden.',
    confirm: 'Confirm SQL execution', warning: 'Write mode can change or delete database records. Review the statement before executing. A canceled or interrupted request may already have committed; verify the data before trying again.',
    production: 'Production write: type the exact service and environment names to confirm.', service: 'Service', environment: 'Environment',
    accept: 'I have reviewed this SQL and authorize this write.', execute: 'Execute confirmed SQL',
    failed: 'The query could not complete.', unknown: 'The write outcome may be unknown. Read the data to verify before trying again.',
    canceled: 'Request canceled.', empty: 'Run a query to see its result.', affected: 'rows affected', truncated: 'Result truncated at the server limit.',
    tooLarge: 'SQL must be no more than 32 KiB.', error: 'Query error', acknowledge: 'Dismiss warning',
  },
  zh: {
    retryIn: (seconds: number) => `${seconds} 秒后可重试。`, help: '帮助', database: '数据库', tablePage: (count: number) => `本页 ${count} 张表`,
    subset: '只读模式仅支持受限的 SELECT / WITH 子集。允许常见的纯聚合、字符串、数值、日期时间、JSON 和窗口函数（例如 COUNT、now()、date_trunc()、jsonb_build_object()、row_number()）。带 schema 或引号的调用、注释、美元引用、SELECT INTO 和包含写入的 CTE 均会被拒绝。',
    refresh: '刷新', loading: '正在加载…', tables: '数据表', data: '数据', sql: 'SQL', choose: '选择数据表浏览。',
    run: '执行 SQL', cancel: '取消', read: '只读模式', write: '开启写模式', editor: 'SQL 编辑器',
    hint: '单条语句 · SELECT / WITH · 确认后 INSERT / UPDATE / DELETE · 不支持 DDL 或事务控制 · SQL 上限 32 KiB · 最多 200 行 / 512 KiB',
    temporary: 'SQL 和结果仅临时保留，隐藏浏览器标签页时自动清空。',
    confirm: '确认执行 SQL', warning: '写模式可能修改或删除数据库记录。执行前请检查语句。取消或中断请求时写入可能已经提交，请先核对数据再重试。',
    production: '正在写入生产环境：请输入完整服务名称与环境名称以确认。', service: '服务', environment: '环境',
    accept: '我已检查此 SQL，并确认执行此次写入。', execute: '确认执行 SQL',
    failed: '查询未能完成。', unknown: '写入结果可能未知，请先读取并核对数据，再决定是否重试。',
    canceled: '已取消请求。', empty: '执行查询后在此查看结果。', affected: '行受影响', truncated: '结果已达到服务端上限，显示内容已截断。',
    tooLarge: 'SQL 不得超过 32 KiB。', error: '查询错误', acknowledge: '关闭提示',
  },
  ja: {
    retryIn: (seconds: number) => `${seconds} 秒後に再試行できます。`, help: 'ヘルプ', database: 'データベース', tablePage: (count: number) => `このページに ${count} テーブル`,
    subset: '読み取りモードでは制限付きの SELECT / WITH サブセットのみ実行できます。一般的な純粋集計・文字列・数値・日時・JSON・ウィンドウ関数（COUNT、now()、date_trunc()、jsonb_build_object()、row_number() など）は利用可能です。スキーマ修飾または引用符付きの呼び出し、コメント、ドル引用、SELECT INTO、書き込みを含む CTE は拒否されます。',
    refresh: '更新', loading: '読み込み中…', tables: 'テーブル', data: 'データ', sql: 'SQL', choose: '閲覧するテーブルを選択してください。',
    run: 'SQL を実行', cancel: 'キャンセル', read: '読み取り専用', write: '書き込みを有効化', editor: 'SQL エディタ',
    hint: '単一ステートメント · SELECT / WITH · 確認済み INSERT / UPDATE / DELETE · DDL やトランザクション制御不可 · SQL 上限 32 KiB · 最大 200 行 / 512 KiB',
    temporary: 'SQL と結果は一時的なもので、ブラウザタブを非表示にすると自動的に消去されます。',
    confirm: 'SQL 実行の確認', warning: '書き込みモードではデータベースレコードを変更または削除できます。実行前にステートメントを確認してください。キャンセルまたは中断されたリクエストでもすでにコミットされている可能性があるため、再試行前にデータを確認してください。',
    production: '本番環境への書き込み：確認のため、正確なサービス名と環境名を入力してください。', service: 'サービス', environment: '環境',
    accept: 'この SQL を確認し、書き込みの実行を承認します。', execute: '確認済み SQL を実行',
    failed: 'クエリを完了できませんでした。', unknown: '書き込み結果を確認できませんでした。再試行前にデータを読み取って確認してください。',
    canceled: 'リクエストをキャンセルしました。', empty: 'クエリを実行するとここに結果が表示されます。', affected: '行に影響', truncated: 'サーバー上限に達したため結果が切り詰められました。',
    tooLarge: 'SQL は 32 KiB 以下にしてください。', error: 'クエリエラー', acknowledge: '警告を閉じる',
  },
  es: {
    retryIn: (seconds: number) => `Vuelve a intentarlo en ${seconds} s.`, help: 'Ayuda', database: 'Base de datos', tablePage: (count: number) => `${count} ${count === 1 ? 'tabla' : 'tablas'} en esta página`,
    subset: 'El modo de solo lectura acepta un subconjunto restringido de SELECT / WITH. Se permiten funciones puras habituales de agregación, texto, numéricas, fecha/hora, JSON y de ventana (por ejemplo COUNT, now(), date_trunc(), jsonb_build_object(), row_number()). Se rechazan llamadas con esquema o comillas, comentarios, comillas de dólar, SELECT INTO y CTE con escritura.',
    refresh: 'Actualizar', loading: 'Cargando…', tables: 'Tablas', data: 'Datos', sql: 'SQL', choose: 'Elige una tabla para explorar.',
    run: 'Ejecutar SQL', cancel: 'Cancelar', read: 'Solo lectura', write: 'Habilitar escritura', editor: 'Editor SQL',
    hint: 'Una sentencia · SELECT / WITH · INSERT / UPDATE / DELETE confirmado · sin DDL ni comandos de transacción · máximo 32 KiB de SQL · máximo 200 filas / 512 KiB',
    temporary: 'El SQL y los resultados son temporales y se borran al ocultar esta pestaña del navegador.',
    confirm: 'Confirmar ejecución de SQL', warning: 'El modo de escritura puede modificar o eliminar registros de la base de datos. Revisa la sentencia antes de ejecutarla. Una solicitud cancelada o interrumpida podría haberse confirmado ya; verifica los datos antes de reintentar.',
    production: 'Escritura en producción: escribe el nombre exacto del servicio y del entorno para confirmar.', service: 'Servicio', environment: 'Entorno',
    accept: 'He revisado este SQL y autorizo esta escritura.', execute: 'Ejecutar SQL confirmado',
    failed: 'No se pudo completar la consulta.', unknown: 'El resultado de la escritura puede ser desconocido. Lee los datos para verificar antes de reintentar.',
    canceled: 'Solicitud cancelada.', empty: 'Ejecuta una consulta para ver el resultado.', affected: 'filas afectadas', truncated: 'Resultado truncado al límite del servidor.',
    tooLarge: 'El SQL no puede superar 32 KiB.', error: 'Error de consulta', acknowledge: 'Descartar aviso',
  },
}

function ResultTable({ columns, rows }: { columns: string[]; rows: (string | null)[][] }) {
  return <div className="min-h-0 min-w-0 flex-1 overflow-auto" tabIndex={0}>
    <table className="w-full border-collapse whitespace-nowrap text-left font-mono text-xs">
      <thead className="sticky top-0 z-10 bg-surface-medium text-description"><tr className="h-8"><th className="w-10 border-b border-r border-border-light px-2 text-right font-normal">#</th>{columns.map((name, index) => <th key={index} className="min-w-32 border-b border-r border-border-light px-3 font-medium last:border-r-0">{name}</th>)}</tr></thead>
      <tbody>{rows.map((row, index) => <tr key={index} className="h-8 hover:bg-fill-weak"><td className="border-b border-r border-border-light px-2 text-right tabular-nums text-helper">{index + 1}</td>{columns.map((_, column) => <td key={column} className="max-w-[36rem] truncate border-b border-r border-border-light px-3 last:border-r-0" title={row[column] ?? 'NULL'}>{row[column] === null ? <span className="italic text-helper">NULL</span> : row[column]}</td>)}</tr>)}</tbody>
    </table>
  </div>
}

// The panel answers every post-dispatch write failure with write_outcome_unknown, so only
// these JSON rejections prove nothing ran. Proxy 5xx pages (no envelope) stay uncertain.
const PRE_EXECUTION = new Set(['invalid', 'database_busy', 'database_permission', 'rate_limited', 'forbidden', 'unauthorized', 'not_found', 'unavailable'])
export const rejectedBeforeExecution = (e: unknown) => e instanceof ApiError && e.envelope && PRE_EXECUTION.has(e.code)

export type WorkbenchTab = 'data' | 'sql'

export type DatabaseSource = {
  browse: (body: { collection?: string; schema?: string; offset?: number; cursor?: string }, signal?: AbortSignal) => Promise<DatabaseRows>
  query: (body: DatabaseQueryInput, signal?: AbortSignal) => Promise<DatabaseQueryResult>
}

export function DatabaseWorkbench({ org, service, environment, owner, source, database, databaseName = database, picker, defaultTab = 'data', onTabChange }: { org: string; service: Pick<Service, 'id' | 'name'> & { source: { database_kind?: string } }; environment: Environment; owner: boolean; source?: DatabaseSource; /** Empty or absent: the default database. */ database?: string; /** Shown before a write; the default database has a name too. */ databaseName?: string; picker?: (disabled: boolean) => React.ReactNode; defaultTab?: WorkbenchTab; onTabChange?: (tab: WorkbenchTab) => void }) {
  const t = useT()
  const h = t.databaseData, w = copy[useLang()]
  const [tablesOpen, setTablesOpen] = React.useState(false)
  const [tableFocus, setTableFocus] = React.useState(0)
  const [tab, setTab] = React.useState<WorkbenchTab>(defaultTab)
  const [objects, setObjects] = React.useState<DatabaseRows | null>(null)
  const [data, setData] = React.useState<DatabaseRows | null>(null)
  const [position, setPosition] = React.useState<Position>({})
  const [history, setHistory] = React.useState<Position[]>([])
  const [listOffset, setListOffset] = React.useState(0)
  const [busy, setBusy] = React.useState<'list' | 'data' | 'sql' | null>(null)
  const [error, setError] = React.useState('')
  const [sql, setSql] = React.useState('')
  const [result, setResult] = React.useState<DatabaseQueryResult | null>(null)
  const [write, setWrite] = React.useState(false)
  const [confirm, setConfirm] = React.useState(false)
  const [accepted, setAccepted] = React.useState(false)
  const [confirmService, setConfirmService] = React.useState('')
  const [confirmEnvironment, setConfirmEnvironment] = React.useState('')
  const [epoch, setEpoch] = React.useState(0)
  const pending = React.useRef<AbortController | null>(null)
  const pendingWrite = React.useRef(false)
  const [retryAt, setRetryAt] = React.useState(0)
  const [now, setNow] = React.useState(Date.now())
  const retrySeconds = Math.max(0, Math.ceil((retryAt - now) / 1000))
  React.useEffect(() => {
    if (!retryAt) return
    const timer = setInterval(() => {
      const next = Date.now()
      setNow(next)
      if (next >= retryAt) setRetryAt(0)
    }, 1000)
    return () => clearInterval(timer)
  }, [retryAt])
  const showError = (error: unknown) => {
    setError(error instanceof ApiError ? error.message : w.failed)
    if (error instanceof ApiError && error.status === 429) {
      const seconds = error.retryAfter ?? 60
      setNow(Date.now()); setRetryAt(Date.now() + seconds * 1000)
    }
  }
  const [writeUnknown, setWriteUnknown] = React.useState(false)
  const host = React.useRef<HTMLDivElement>(null)
  const [height, setHeight] = React.useState(480)
  React.useLayoutEffect(() => {
    const element = host.current
    if (!element) return
    let frame = 0
    const measure = () => {
      cancelAnimationFrame(frame)
      frame = requestAnimationFrame(() => {
        const next = Math.max(320, window.innerHeight - element.getBoundingClientRect().top - 24)
        setHeight((previous) => previous === next ? previous : next)
      })
    }
    const observer = new ResizeObserver(measure)
    // Ancestors and preceding siblings account for dismissible banners and wrapping headers.
    for (let parent = element.parentElement; parent; parent = parent.parentElement) {
      observer.observe(parent)
      for (const child of parent.children) if (child !== element && !child.contains(element)) observer.observe(child)
    }
    window.addEventListener('resize', measure)
    measure()
    return () => { cancelAnimationFrame(frame); observer.disconnect(); window.removeEventListener('resize', measure) }
  }, [])
  React.useEffect(() => { onTabChange?.(tab) }, [tab, onTabChange])
  const production = environment.kind === 'production'
  const writing = write && owner
  const resetConfirmation = () => { setConfirm(false); setAccepted(false); setConfirmService(''); setConfirmEnvironment('') }

  React.useEffect(() => { if (!owner) { setWrite(false); resetConfirmation() } }, [owner])

  const begin = (kind: 'list' | 'data' | 'sql') => {
    pending.current?.abort()
    const control = new AbortController(); pending.current = control; setBusy(kind); setError('')
    return control
  }
  const load = async (p: Position = {}, list = false, select?: Position) => {
    if (document.hidden || Date.now() < retryAt) return
    const control = begin(list ? 'list' : 'data')
    if (list) setObjects(null); else { setData(null); setPosition(p) }
    try {
      const response = source ? await source.browse(p, control.signal) : await api.browseDatabase(org, service.id, environment.id, database ? { ...p, database } : p, control.signal)
      if (!control.signal.aborted && pending.current === control) {
        if (list) {
          setObjects(response); setListOffset(p.offset ?? 0)
          if (select) {
            const nameIndex = response.columns.indexOf('name'), schemaIndex = response.columns.indexOf('schema')
            const row = response.rows.find((row) => row[nameIndex] === select.collection && (schemaIndex < 0 ? undefined : row[schemaIndex]) === select.schema) ?? response.rows[0]
            if (row && nameIndex >= 0) {
              const target = { collection: row[nameIndex], schema: schemaIndex < 0 ? undefined : row[schemaIndex] }
              setHistory([])
              void load(target)
            } else { setData(null); setPosition({}); setHistory([]) }
          }
        } else setData(response)
      }
    } catch (e) { if (!control.signal.aborted) showError(e) }
    finally { if (pending.current === control) { pending.current = null; setBusy(null) } }
  }
  const resume = React.useRef({ tab, position, listOffset, load })
  resume.current = { tab, position, listOffset, load }
  const needsRestore = React.useRef(false)
  React.useEffect(() => {
    const restore = (entering = false) => {
      if (document.hidden || (!entering && resume.current.tab !== 'data')) return
      needsRestore.current = false
      void resume.current.load({ offset: resume.current.listOffset }, true, resume.current.position)
    }
    const visibility = () => {
      if (!document.hidden) { if (needsRestore.current) restore(); return }
      if (pendingWrite.current) setWriteUnknown(true)
      pendingWrite.current = false
      pending.current?.abort(); pending.current = null
      setObjects(null); setData(null); setResult(null); setSql(''); setHistory([])
      setBusy(null); setError(''); setWrite(false); resetConfirmation(); setEpoch((value) => value + 1)
      needsRestore.current = true
    }
    needsRestore.current = true
    restore(true) // the table list is beside the SQL editor too
    document.addEventListener('visibilitychange', visibility)
    return () => { pending.current?.abort(); pending.current = null; document.removeEventListener('visibilitychange', visibility) }
  }, [])
  React.useEffect(() => {
    if (tab === 'data' && needsRestore.current && !document.hidden) {
      needsRestore.current = false
      void resume.current.load({ offset: resume.current.listOffset }, true, resume.current.position)
    }
  }, [tab])
  const execute = async () => {
    if (Date.now() < retryAt || busy || !sql.trim() || document.hidden) return
    if (new TextEncoder().encode(sql).length > 32768) { setError(w.tooLarge); return }
    if (writing && (!confirm || !accepted || (production && (confirmService !== service.name || confirmEnvironment !== environment.name)))) return
    const mode = writing ? 'write' : 'read'
    resetConfirmation(); setResult(null)
    if (mode === 'write') setData(null)
    const control = begin('sql')
    pendingWrite.current = mode === 'write'
    try {
      const body: DatabaseQueryInput = { sql, mode, ...(database ? { database } : {}), ...(mode === 'write' ? { confirm_write: true } : {}) }
      const response = source ? await source.query(body, control.signal) : await api.queryDatabase(org, service.id, environment.id, body, control.signal)
      if (!control.signal.aborted) {
        setResult(response)
        if (mode === 'write') setData(null)
      }
    } catch (e) {
      if (!control.signal.aborted) {
        showError(e)
        if (mode === 'write' && !rejectedBeforeExecution(e)) setWriteUnknown(true)
      }
    } finally { if (pending.current === control) { pending.current = null; pendingWrite.current = false; setBusy(null) } }
  }
  const requestRun = () => {
    if (Date.now() < retryAt || busy || !sql.trim()) return
    if (new TextEncoder().encode(sql).length > 32768) { setError(w.tooLarge); return }
    if (writing) { resetConfirmation(); setConfirm(true) } else void execute()
  }
  const cancel = () => {
    if (pendingWrite.current) setWriteUnknown(true)
    pendingWrite.current = false
    pending.current?.abort(); pending.current = null; setBusy(null)
    setError(w.canceled)
  }
  const names = objects?.columns.indexOf('name') ?? -1
  const schemas = objects?.columns.indexOf('schema') ?? -1
  const tableCount = objects?.rows.length ?? 0
  const focusIndex = Math.min(tableFocus, Math.max(0, tableCount - 1))

  const toolButton = 'inline-flex h-7 shrink-0 items-center justify-center gap-1.5 rounded px-2 text-xs text-description hover:bg-fill-weak hover:text-title disabled:opacity-40'
  const status = 'flex h-8 shrink-0 items-center gap-3 border-t border-border-light bg-surface-medium px-3 text-xs text-helper'
  const tableList = <>
        <div className="flex h-10 shrink-0 items-center justify-between border-b border-border-light px-3"><h2 className="text-xs font-medium">{w.tables}</h2><button className={toolButton} aria-label={w.refresh} title={w.refresh} disabled={!!busy || retrySeconds > 0} onClick={() => void load({}, true, position)}><RefreshCw className={`size-3.5 ${busy === 'list' ? 'animate-spin' : ''}`} /></button></div>
        <div className="min-h-0 flex-1 overflow-auto py-1">
          {!objects && busy === 'list' && <p className="px-3 py-2 text-xs text-helper">{w.loading}</p>}
          {objects?.rows.map((row, index) => {
            const name = row[names], schema = schemas >= 0 ? row[schemas] : undefined
            const moveFocus = (event: React.KeyboardEvent<HTMLButtonElement>, delta: number) => {
              event.preventDefault()
              const list = event.currentTarget.parentElement
              const buttons = list ? Array.from(list.querySelectorAll<HTMLButtonElement>('[data-table-index]')) : []
              if (!buttons.length) return
              const next = Math.max(0, Math.min(buttons.length - 1, index + delta))
              setTableFocus(next)
              buttons[next]?.focus()
            }
            return <button key={index} data-table-index={index} tabIndex={index === focusIndex ? 0 : -1} disabled={!!busy || retrySeconds > 0 || !name} aria-current={position.collection === name && position.schema === schema ? 'true' : undefined} className="flex h-8 w-full items-center gap-2 px-3 text-left text-xs hover:bg-fill-weak aria-current:bg-fill-weak aria-current:text-title disabled:opacity-50" onKeyDown={(event) => {
              if (event.key === 'ArrowDown') moveFocus(event, 1)
              else if (event.key === 'ArrowUp') moveFocus(event, -1)
              else if (event.key === 'Home') moveFocus(event, -tableCount)
              else if (event.key === 'End') moveFocus(event, tableCount)
            }} onClick={() => { setTableFocus(index); setTablesOpen(false); setTab('data'); setHistory([]); void load({ collection: name, schema }) }} title={schema ? `${schema}.${name}` : name}><Table2 className="size-3.5 shrink-0 text-helper" /><span className="min-w-0 flex-1 truncate">{name}</span>{schema && <span className="shrink-0 text-[10px] text-helper">{schema}</span>}</button>
          })}
          {objects?.rows.length === 0 && <p className="px-3 py-2 text-xs text-helper">{h.empty}</p>}
        </div>
        <div className={status}><span className="flex-1 truncate">{objects ? w.tablePage(objects.rows.length) : service.source.database_kind}</span>{objects && (listOffset > 0 || objects.more) && <><button className={toolButton} aria-label={h.previous} disabled={!!busy || retrySeconds > 0 || listOffset === 0} onClick={() => void load({ offset: Math.max(0, listOffset - 50) }, true)}>‹</button><button className={toolButton} aria-label={h.next} disabled={!!busy || retrySeconds > 0 || !objects.more} onClick={() => void load({ offset: listOffset + 50 }, true)}>›</button></>}</div>
  </>
  return <div ref={host} style={{ height }} className="flex min-h-80 min-w-0 flex-col overflow-hidden bg-surface shadow-sm" data-testid="database-workbench">
    <div className="grid min-h-0 flex-1 grid-cols-1 md:grid-cols-[200px_minmax(0,1fr)]">
      <aside className="hidden min-h-0 min-w-0 flex-col border-r border-border-light bg-surface-medium/50 md:flex" aria-label={w.tables}>
        {tableList}

      </aside>
      <Tabs.Root value={tab} onValueChange={(value) => setTab(value as WorkbenchTab)} className="flex min-h-0 min-w-0 flex-col">
        <div className="flex min-h-10 shrink-0 flex-wrap items-center gap-2 border-b border-border-light px-3">
          <button className={`${toolButton} md:hidden`} onClick={() => setTablesOpen(true)} aria-label={w.tables}><Table2 className="size-3.5" />{w.tables}</button>
          <Tabs.List className="flex h-10 shrink-0" aria-label={w.database}>{(['data', 'sql'] as const).map((name) => <Tabs.Trigger key={name} value={name} className="h-full border-b-2 border-transparent px-3 text-xs text-description hover:text-title aria-selected:border-title aria-selected:text-title">{w[name]}</Tabs.Trigger>)}</Tabs.List>
          <span className="min-w-0 flex-1 truncate font-mono text-xs text-description">{tab === 'data' ? position.collection : service.source.database_kind}</span>
          {tab === 'data' && position.collection && <button className={toolButton} aria-label={w.refresh} title={w.refresh} disabled={!!busy || retrySeconds > 0} onClick={() => void load(position)}><RefreshCw className={`size-3.5 ${busy === 'data' ? 'animate-spin' : ''}`} /></button>}
          {picker?.(!!busy || writeUnknown)}
          <span className="hidden truncate text-xs text-helper sm:block">{envLabel(t, environment)}</span>
          <details className="relative"><summary className="cursor-pointer list-none px-2 text-xs text-helper" aria-label={w.help}>?</summary><div className="absolute right-0 top-7 z-20 w-72 max-w-[calc(100vw-3rem)] max-h-80 overflow-auto rounded bg-surface p-3 text-xs leading-relaxed text-description shadow-lg"><p>{w.temporary}</p><p className="mt-2">{tab === 'sql' ? w.hint : h.hint}</p>{tab === 'sql' && <p className="mt-2">{w.subset}</p>}</div></details>
        </div>
        {writeUnknown && <div role="alert" className="flex shrink-0 items-center gap-3 border-b border-border-light bg-danger-bg px-3 py-2 text-xs text-danger-fg"><span className="flex-1">{w.unknown}</span><button className={toolButton} onClick={() => setWriteUnknown(false)}>{w.acknowledge}</button></div>}
        {retrySeconds > 0 && <div role="status" className="shrink-0 px-3 py-2 text-xs text-description">{w.retryIn(retrySeconds)}</div>}
        {error && <div className="shrink-0 border-b border-border-light bg-danger-bg px-3 py-2 text-xs text-danger-fg" role="alert">{error}</div>}
        {tab === 'data' ? <Tabs.Content value="data" className="flex min-h-0 min-w-0 flex-1 flex-col">
          {data ? <ResultTable columns={data.columns} rows={data.rows} /> : <div className="grid min-h-0 flex-1 place-items-center p-4 text-center text-xs text-helper">{busy ? w.loading : objects?.rows.length === 0 ? h.empty : position.collection ? h.cleared : w.choose}</div>}
          <div className={status}><span className="flex-1">{data ? `${data.rows.length} ${h.rows}` : '—'}</span><span className="text-[10px]">{w.read}</span><button className={toolButton} disabled={!!busy || retrySeconds > 0 || !history.length} onClick={() => { const p = history.at(-1)!; setHistory(history.slice(0, -1)); void load(p) }}>{h.previous}</button><span className="tabular-nums">{Math.floor((position.offset ?? 0) / 50) + 1}</span><button className={toolButton} disabled={!!busy || retrySeconds > 0 || !data?.more} onClick={() => { setHistory([...history, position]); void load({ ...position, offset: (position.offset ?? 0) + 50, cursor: data?.cursor }) }}>{h.next}</button></div>
        </Tabs.Content> : <Tabs.Content value="sql" className="flex min-h-0 min-w-0 flex-1 flex-col">
          <div className="flex min-h-9 shrink-0 flex-wrap items-center gap-x-3 gap-y-2 border-b border-border-light px-3 py-1.5">
            <button className={`${toolButton} ${writing ? 'text-danger-fg' : 'text-title'}`} disabled={!!busy || retrySeconds > 0 || !sql.trim()} onClick={requestRun}><Play className="size-3.5" />{w.run}</button>
            {busy === 'sql' && <button className={toolButton} onClick={cancel}><Square className="size-3.5" />{w.cancel}</button>}
            <span className="hidden text-[10px] text-helper sm:block">⌘ / Ctrl + Enter</span>
            {owner ? <label className="ml-auto flex items-center gap-2 text-xs"><Checkbox checked={write} disabled={!!busy || retrySeconds > 0} onChange={(event) => { setWrite(event.target.checked); resetConfirmation() }} />{w.write}</label> : <span className="ml-auto text-xs text-helper">{w.read}</span>}
          </div>
          <div className="h-[42%] min-h-24 shrink-0 overflow-hidden border-b border-border-light"><SqlEditor key={epoch} value={sql} onChange={setSql} onRun={requestRun} disabled={!!busy || retrySeconds > 0} label={w.editor} /></div>
          {result?.truncated && <div className="shrink-0 border-b border-border-light px-3 py-1 text-xs text-description">{w.truncated}</div>}
          {result && result.columns.length > 0 ? <ResultTable columns={result.columns} rows={result.rows} /> : <div className="grid min-h-0 flex-1 place-items-center p-3 text-xs text-helper" aria-live="polite">{result ? `${result.affected_rows} ${w.affected}` : w.empty}</div>}
          <div className={status} aria-live="polite"><span>{result ? `${result.rows.length} ${h.rows}` : '—'}</span>{result && <><span>{result.affected_rows} {w.affected}</span><span>{result.duration_ms} ms</span></>}<span className={`ml-auto ${writing ? 'text-danger-fg' : ''}`}>{writing ? w.write : w.read}</span></div>
        </Tabs.Content>}
      </Tabs.Root>
    </div>
    <Dialog open={tablesOpen} onOpenChange={setTablesOpen}><DialogContent title={w.tables}><div className="flex max-h-[65dvh] flex-col">{tableList}</div></DialogContent></Dialog>
    <Dialog open={confirm} onOpenChange={(open) => { if (!open) resetConfirmation() }}><DialogContent title={w.confirm} description={w.warning} footer={<><Button onClick={resetConfirmation}>{w.cancel}</Button><Button variant="danger" disabled={!accepted || (production && (confirmService !== service.name || confirmEnvironment !== environment.name))} onClick={() => void execute()}>{w.execute}</Button></>}>
      <p className="mb-3 break-all text-sm font-medium">{service.name}{databaseName && ` · ${databaseName}`} · {envLabel(t, environment)}</p><pre className="max-h-40 overflow-auto rounded-md bg-fill-weak p-3 font-mono text-xs">{sql}</pre>
      {production && <div className="mt-4 space-y-3"><p className="text-sm text-danger-fg">{w.production}</p><label className="block text-sm">{w.service}: {service.name}<Input aria-label={w.service} value={confirmService} onChange={(event) => setConfirmService(event.target.value)} autoComplete="off" /></label><label className="block text-sm">{w.environment}: {environment.name}<Input aria-label={w.environment} value={confirmEnvironment} onChange={(event) => setConfirmEnvironment(event.target.value)} autoComplete="off" /></label></div>}
      <label className="mt-4 flex items-start gap-2 text-sm"><Checkbox checked={accepted} onChange={(event) => setAccepted(event.target.checked)} />{w.accept}</label>
    </DialogContent></Dialog>
  </div>
}
