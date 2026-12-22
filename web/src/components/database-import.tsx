import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { DatabaseZap, Link2, TriangleAlert, Upload } from 'lucide-react'
import { fmtDateTime, relTime, useLang, useT } from '@/i18n'
import { useDbImportText } from '@/i18n/db-import'
import { q } from '@/lib/queries'
import { ACCEPT, importApi, isFinished, progressRatio, resumable, uploadFile, type DatabaseImport, type ImportOptions } from '@/lib/db-import'
import type { Environment, Service } from '@/lib/types'
import { cn, fmtBytes } from '@/lib/utils'
import { toastError } from './toast-error'
import { Mono, Segmented } from './common'
import { ConfirmDialog } from './confirm'
import { StatusPill, type StatusTone } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardBody, CardHeader } from './ui/card'
import { Dialog, DialogContent } from './ui/dialog'
import { Callout, toast } from './ui/feedback'
import { Checkbox, Field, Input, NativeSelect } from './ui/input'

const tone: Record<string, StatusTone> = {
  uploading: 'pending', downloading: 'pending', ready: 'pending', running: 'building', succeeded: 'live', failed: 'failed', canceled: 'idle',
}

const key = (org: string, service: string) => ['org', org, 'service', service, 'imports'] as const

/** The Import card of a database's data page: start an import, follow it, read the history. */
export function DatabaseImportCard({ org, service, environment, owner }: { org: string; service: Service; environment: Environment; owner: boolean }) {
  const x = useDbImportText()
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()
  const [open, setOpen] = React.useState<DatabaseImport | 'new' | null>(null)
  const [stop, setStop] = React.useState<DatabaseImport | null>(null)
  const list = useQuery({
    queryKey: key(org, service.id),
    queryFn: () => importApi.list(org, service.id),
    refetchInterval: (query) => query.state.data?.items.some((i) => !isFinished(i.status)) ? 2000 : false,
  })
  const members = useQuery({ ...q.members(org), enabled: (list.data?.items.length ?? 0) > 0 })
  const who = (id?: string) => members.data?.items.find((m) => m.user.id === id)?.user.name || id || ''
  const items = (list.data?.items ?? []).filter((i) => i.environment_id === environment.id)
  const pending = items.find((i) => !isFinished(i.status))
  const refresh = () => void qc.invalidateQueries({ queryKey: key(org, service.id) })
  const cancel = useMutation({
    mutationFn: (i: DatabaseImport) => importApi.cancel(org, service.id, i.id),
    onSuccess: () => { setStop(null); refresh() },
    onError: (e) => toastError(t, e),
  })
  return (
    <Card>
      <CardHeader icon={<DatabaseZap />} title={x.title} description={x.description}
        actions={owner ? <Button variant="primary" size="sm" disabled={!!pending && pending.status === 'running'} onClick={() => setOpen(pending && pending.status !== 'running' ? pending : 'new')}>{pending && pending.status !== 'running' ? x.continueImport : x.start}</Button> : undefined} />
      <CardBody className="flex min-w-0 flex-col gap-3">
        {!owner && <p className="font-desc text-xs text-description">{x.ownerOnly}</p>}
        {pending && <ActiveImport imp={pending} owner={owner} onOpen={() => setOpen(pending)} onStop={() => setStop(pending)} />}
        <div className="flex min-w-0 flex-col gap-1">
          <h4 className="text-sm font-medium text-title">{x.history}</h4>
          {items.filter((i) => isFinished(i.status)).length === 0 && <p className="font-desc text-xs text-description">{x.empty}</p>}
          <ul className="flex min-w-0 flex-col divide-y divide-border-light">
            {items.filter((i) => isFinished(i.status)).map((i) => (
              <li key={i.id} className="flex min-w-0 flex-col gap-1 py-2">
                <div className="flex min-w-0 flex-wrap items-center gap-2">
                  <StatusPill tone={tone[i.status] ?? 'idle'}>{x.states[i.status] ?? i.status}</StatusPill>
                  <Mono className="min-w-0 break-all text-xs text-subtitle">{i.filename}</Mono>
                  <span className="text-xs text-description">{fmtBytes(i.size_bytes)}</span>
                  {i.format && <span className="text-xs text-description">{x.formats[i.format] ?? i.format}</span>}
                  <span className="text-xs text-description" title={fmtDateTime(lang, i.finished_at || i.created_at)}>{relTime(lang, i.finished_at || i.created_at)}</span>
                  {(i.started_by || i.created_by) && <span className="text-xs text-description">{x.by(who(i.started_by || i.created_by))}</span>}
                </div>
                {i.source_url && <Mono className="break-all text-xs text-description">{i.source_url}</Mono>}
                {i.backup_id && <span className="text-xs text-description">{x.backupRef(i.backup_id)}</span>}
                {i.error && <p className="text-xs text-danger-fg [overflow-wrap:anywhere]">{i.error}</p>}
                {i.log && <LogView text={i.log} />}
              </li>
            ))}
          </ul>
        </div>
      </CardBody>
      {open && <ImportDialog org={org} service={service} environment={environment} existing={open === 'new' ? undefined : open}
        history={list.data?.items ?? []} onClose={() => { setOpen(null); refresh() }} />}
      <ConfirmDialog open={!!stop} onOpenChange={(v) => { if (!v) setStop(null) }} title={x.cancelRun} body={x.cancelConfirm} danger
        loading={cancel.isPending} confirmLabel={x.cancelRun} onConfirm={() => stop && cancel.mutate(stop)} />
    </Card>
  )
}

function LogView({ text }: { text: string }) {
  const x = useDbImportText()
  return (
    <details className="min-w-0">
      <summary className="cursor-pointer text-xs text-description">{x.log}</summary>
      <pre className="mt-1 max-h-64 overflow-auto whitespace-pre-wrap break-all rounded-md bg-fill-weak p-2 font-mono text-xs text-body">{text || x.noLog}</pre>
    </details>
  )
}

function Bar({ ratio }: { ratio: number | null }) {
  return (
    <div className="h-1.5 w-full overflow-hidden rounded-full bg-fill-weak" role="progressbar" aria-valuemin={0} aria-valuemax={100} aria-valuenow={ratio === null ? undefined : Math.round(ratio * 100)}>
      <div className={cn('h-full rounded-full bg-primary transition-[width]', ratio === null && 'w-1/3 animate-pulse')} style={ratio === null ? undefined : { width: `${ratio * 100}%` }} />
    </div>
  )
}

function ActiveImport({ imp, owner, onOpen, onStop }: { imp: DatabaseImport; owner: boolean; onOpen: () => void; onStop: () => void }) {
  const x = useDbImportText()
  const p = imp.progress
  const done = imp.status === 'running' ? p?.delivered_bytes ?? 0 : p?.received_bytes ?? 0
  const logRef = React.useRef<HTMLPreElement>(null)
  React.useEffect(() => { if (logRef.current) logRef.current.scrollTop = logRef.current.scrollHeight }, [imp.log])
  return (
    <div className="flex min-w-0 flex-col gap-2 rounded-lg border border-border-light p-3" data-testid="active-import">
      <div className="flex min-w-0 flex-wrap items-center gap-2">
        <StatusPill tone={tone[imp.status] ?? 'pending'}>{(p?.phase && x.phases[p.phase]) || x.states[imp.status]}</StatusPill>
        <Mono className="min-w-0 break-all text-xs text-subtitle">{imp.filename}</Mono>
        {p && p.total_bytes > 0 && <span className="text-xs text-description">{x.bytes(fmtBytes(done), fmtBytes(p.total_bytes))}</span>}
        <span className="flex-1" />
        {owner && imp.status === 'running' && p?.phase !== 'canceling' && <Button size="sm" variant="outline" onClick={onStop}>{x.cancelRun}</Button>}
        {owner && imp.status !== 'running' && <Button size="sm" variant="outline" onClick={onOpen}>{x.continueImport}</Button>}
      </div>
      {imp.status !== 'ready' && <Bar ratio={p?.phase === 'backup' ? null : progressRatio(imp)} />}
      {imp.status === 'running' && <pre ref={logRef} className="max-h-64 min-h-12 overflow-auto whitespace-pre-wrap break-all rounded-md bg-fill-weak p-2 font-mono text-xs text-body">{imp.log || x.noLog}</pre>}
    </div>
  )
}

type Step = 'source' | 'staging' | 'preflight'

function ImportDialog({ org, service, environment, existing, history, onClose }: {
  org: string; service: Service; environment: Environment; existing?: DatabaseImport; history: DatabaseImport[]; onClose: () => void
}) {
  const x = useDbImportText()
  const t = useT()
  const kind = service.source.database_kind ?? ''
  const [imp, setImp] = React.useState<DatabaseImport | undefined>(existing)
  const [step, setStep] = React.useState<Step>(existing?.status === 'ready' ? 'preflight' : existing ? 'staging' : 'source')
  const [source, setSource] = React.useState<'upload' | 'url'>(existing?.source ?? 'upload')
  const [file, setFile] = React.useState<File | null>(null)
  const [url, setUrl] = React.useState('')
  const [headerName, setHeaderName] = React.useState('')
  const [headerValue, setHeaderValue] = React.useState('')
  const [sent, setSent] = React.useState(0)
  const [format, setFormat] = React.useState('')
  const [opts, setOpts] = React.useState<ImportOptions>({ backup_first: true })
  const abort = React.useRef<AbortController | null>(null)
  React.useEffect(() => () => abort.current?.abort(), [])
  const resume = file ? resumable(history, file, environment.id) : undefined
  const needsFile = existing?.status === 'uploading' && !file
  // Resuming needs the same file: the panel holds its first bytes already.
  const mismatch = !!existing && existing.status === 'uploading' && !!file && (file.size !== existing.size_bytes)

  const stage = useMutation({
    mutationFn: async () => {
      let cur = imp ?? resume
      if (!cur) {
        cur = await importApi.create(org, service.id, source === 'upload'
          ? { environment_id: environment.id, source, filename: file!.name, size_bytes: file!.size }
          : { environment_id: environment.id, source, url, header_name: headerValue ? headerName || undefined : undefined, header_value: headerValue || undefined })
        setHeaderValue('') // the secret leaves component state as soon as it is sent
      }
      setImp(cur)
      setStep('staging')
      if (cur.source === 'upload' && cur.status === 'uploading') {
        abort.current = new AbortController()
        setSent(cur.progress?.received_bytes ?? 0)
        cur = await uploadFile(org, service.id, cur, file!, setSent, abort.current.signal)
      }
      while (cur.status === 'downloading' || cur.status === 'uploading') {
        await new Promise((r) => setTimeout(r, 1000))
        cur = await importApi.get(org, service.id, cur.id)
        setImp(cur)
      }
      return cur
    },
    onSuccess: (cur) => {
      setImp(cur)
      if (cur.status === 'ready') setStep('preflight')
    },
    onError: (e) => { if (!(e instanceof DOMException && e.name === 'AbortError')) toastError(t, e) },
  })
  // Follow a download (or an upload another tab runs) that was already under way.
  React.useEffect(() => {
    if (existing && existing.status === 'downloading') stage.mutate()
  }, []) // eslint-disable-line react-hooks/exhaustive-deps

  const start = useMutation({
    mutationFn: () => importApi.start(org, service.id, imp!.id, { format: format || undefined, options: clean(kind, format || imp!.format || '', opts) }),
    onSuccess: () => { toast(x.started); onClose() },
    onError: (e) => toastError(t, e),
  })
  const discard = useMutation({
    mutationFn: () => imp ? importApi.cancel(org, service.id, imp.id) : Promise.resolve(undefined),
    onSuccess: onClose,
    onError: (e) => toastError(t, e),
  })

  const busy = stage.isPending || start.isPending || discard.isPending
  const fmt = format || imp?.format || ''
  const restore = fmt === 'pg_custom' || fmt === 'pg_tar'
  const footer = (
    <>
      {imp && !isFinished(imp.status) && <Button disabled={busy} onClick={() => { abort.current?.abort(); discard.mutate() }}>{x.discard}</Button>}
      <Button disabled={busy && !stage.isPending} onClick={() => { abort.current?.abort(); onClose() }}>{t.common.cancel}</Button>
      {step !== 'preflight'
        ? <Button variant="primary" loading={stage.isPending} disabled={busy || mismatch || (source === 'upload' ? !file : !url.trim())} onClick={() => stage.mutate()}>{x.next}</Button>
        : <Button variant="primary" loading={start.isPending} disabled={busy || !fmt} onClick={() => start.mutate()}>{x.confirm}</Button>}
    </>
  )
  return (
    <Dialog open onOpenChange={(v) => { if (!v && !start.isPending) { abort.current?.abort(); onClose() } }}>
      <DialogContent title={x.dialogTitle} footer={footer} className="sm:max-w-xl">
        <div className="flex min-w-0 flex-col gap-4">
          {step !== 'preflight' && (!imp || existing?.status === 'uploading') && (
            <>
              {!imp && <Segmented size="sm" value={source} onChange={setSource} options={[{ value: 'upload', label: x.sourceFile }, { value: 'url', label: x.sourceURL }]} />}
              {source === 'upload' ? (
                <Field label={x.file} hint={resume || needsFile ? x.resume(fmtBytes((resume ?? imp)?.progress?.received_bytes ?? 0), fmtBytes((resume ?? imp)!.size_bytes)) : x.fileHint} htmlFor="import-file">
                  <label className="flex min-h-16 cursor-pointer items-center justify-center gap-2 rounded-lg border border-dashed border-border px-3 py-3 text-sm text-subtitle hover:bg-fill-weak">
                    <Upload className="size-4" />
                    <span className="min-w-0 break-all">{file ? `${file.name} · ${fmtBytes(file.size)}` : x.chooseFile}</span>
                    <input id="import-file" type="file" className="sr-only" accept={ACCEPT} disabled={busy} onChange={(e) => setFile(e.target.files?.[0] ?? null)} />
                  </label>
                </Field>
              ) : (
                <>
                  <Field label={x.url} hint={x.urlHint} htmlFor="import-url">
                    <Input id="import-url" type="url" inputMode="url" placeholder="https://" value={url} disabled={busy} onChange={(e) => setUrl(e.target.value)} spellCheck={false} />
                  </Field>
                  <div className="grid min-w-0 gap-3 sm:grid-cols-[minmax(0,2fr)_minmax(0,3fr)]">
                    <Field label={x.headerName} htmlFor="import-header-name">
                      <Input id="import-header-name" placeholder="Authorization" value={headerName} disabled={busy} onChange={(e) => setHeaderName(e.target.value)} spellCheck={false} autoComplete="off" />
                    </Field>
                    <Field label={x.headerValue} hint={x.headerHint} htmlFor="import-header-value">
                      <Input id="import-header-value" type="password" autoComplete="off" value={headerValue} disabled={busy} onChange={(e) => setHeaderValue(e.target.value)} spellCheck={false} />
                    </Field>
                  </div>
                </>
              )}
            </>
          )}
          {step === 'staging' && imp && (
            <div className="flex min-w-0 flex-col gap-2">
              <div className="flex min-w-0 items-center gap-2 text-sm text-subtitle">
                {imp.source === 'url' ? <Link2 className="size-4 shrink-0" /> : <Upload className="size-4 shrink-0" />}
                <span>{imp.source === 'url' ? x.downloading : x.uploading}</span>
                <Mono className="min-w-0 truncate text-xs">{imp.filename}</Mono>
              </div>
              <Bar ratio={imp.source === 'upload' && imp.size_bytes > 0 ? Math.min(1, sent / imp.size_bytes) : progressRatio(imp)} />
              <span className="text-xs text-description">
                {imp.source === 'upload' ? x.bytes(fmtBytes(sent), fmtBytes(imp.size_bytes)) : fmtBytes(imp.progress?.received_bytes ?? 0)}
              </span>
              {imp.error && <Callout tone="danger">{imp.error}</Callout>}
            </div>
          )}
          {step === 'preflight' && imp && (
            <Preflight imp={imp} kind={kind} environment={environment} format={fmt} setFormat={setFormat} opts={opts} setOpts={setOpts} restore={restore} />
          )}
        </div>
      </DialogContent>
    </Dialog>
  )
}

/** Only the options that apply to the chosen format go to the server. */
function clean(kind: string, format: string, o: ImportOptions): ImportOptions {
  const restore = format === 'pg_custom' || format === 'pg_tar'
  return {
    backup_first: o.backup_first,
    database: kind === 'mongodb' ? undefined : o.database?.trim() || undefined,
    clean: restore || kind === 'mongodb' ? o.clean : undefined,
    no_owner: restore ? o.no_owner : undefined,
    no_privileges: restore ? o.no_privileges : undefined,
    schema: restore ? o.schema?.trim() || undefined : undefined,
    disable_foreign_keys: kind === 'mysql' ? o.disable_foreign_keys : undefined,
  }
}

function Preflight({ imp, kind, environment, format, setFormat, opts, setOpts, restore }: {
  imp: DatabaseImport; kind: string; environment: Environment; format: string; setFormat: (f: string) => void
  opts: ImportOptions; setOpts: (o: ImportOptions) => void; restore: boolean
}) {
  const x = useDbImportText()
  const p = imp.preflight
  const set = (patch: Partial<ImportOptions>) => setOpts({ ...opts, ...patch })
  const rows: [string, React.ReactNode][] = [
    [x.file, <Mono className="break-all">{imp.filename}{p.inner_name ? ` → ${p.inner_name}` : ''}</Mono>],
    [x.size, fmtBytes(imp.size_bytes)],
    [x.detected, p.detected_format ? x.formats[p.detected_format] ?? p.detected_format : x.unknown],
    [x.compression, p.compression ?? 'none'],
    [x.sourceVersion, p.source_version ? `${p.source_version}${p.flavor ? ` (${p.flavor})` : ''}` : x.unknown],
    [x.serverVersion, p.server_version || x.unknown],
    [x.environment, environment.name],
    ...(kind !== 'mongodb' ? [[x.targetDb, <Mono>{opts.database?.trim() || p.database || x.unknown}</Mono>] as [string, React.ReactNode]] : []),
  ]
  const check = (id: string, label: string, value: boolean | undefined, onChange: (v: boolean) => void) => (
    <label htmlFor={id} className="flex items-start gap-2 text-sm text-body">
      <Checkbox id={id} checked={!!value} onChange={(e) => onChange(e.target.checked)} className="mt-0.5" />
      <span>{label}</span>
    </label>
  )
  return (
    <div className="flex min-w-0 flex-col gap-4" data-testid="import-preflight">
      <dl className="grid min-w-0 grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-1.5 text-sm">
        {rows.map(([k, v]) => <React.Fragment key={k}><dt className="text-description">{k}</dt><dd className="min-w-0 text-body">{v}</dd></React.Fragment>)}
      </dl>
      {(p.warnings ?? []).map((w) => (
        <Callout key={w} tone="warn">{x.warnings[w]?.(p.source_version ?? '', p.server_version ?? '') ?? w}</Callout>
      ))}
      {(p.notes ?? []).filter((n) => x.notes[n]).map((n) => <p key={n} className="flex items-start gap-1.5 font-desc text-xs text-description"><TriangleAlert className="mt-px size-3.5 shrink-0" />{x.notes[n]}</p>)}
      <Field label={x.format} hint={x.formatHint} htmlFor="import-format">
        <NativeSelect id="import-format" value={format} onChange={(e) => setFormat(e.target.value)}>
          {!format && <option value="">{x.unknown}</option>}
          {imp.formats.map((f) => <option key={f} value={f}>{x.formats[f] ?? f}</option>)}
        </NativeSelect>
      </Field>
      <div className="flex min-w-0 flex-col gap-2">
        <span className="text-base font-medium text-title">{x.options}</span>
        {kind !== 'mongodb' && (
          <Field label={x.database} hint={x.databaseHint(p.database ?? '')} htmlFor="import-database">
            <Input id="import-database" value={opts.database ?? ''} placeholder={p.database} onChange={(e) => set({ database: e.target.value })} spellCheck={false} />
          </Field>
        )}
        {restore && check('import-clean', x.clean, opts.clean, (v) => set({ clean: v }))}
        {kind === 'mongodb' && check('import-clean', x.cleanMongo, opts.clean, (v) => set({ clean: v }))}
        {restore && check('import-no-owner', x.noOwner, opts.no_owner, (v) => set({ no_owner: v }))}
        {restore && check('import-no-privileges', x.noPrivileges, opts.no_privileges, (v) => set({ no_privileges: v }))}
        {restore && (
          <Field label={x.schema} htmlFor="import-schema">
            <Input id="import-schema" value={opts.schema ?? ''} onChange={(e) => set({ schema: e.target.value })} spellCheck={false} />
          </Field>
        )}
        {kind === 'mysql' && check('import-fk', x.disableFk, opts.disable_foreign_keys, (v) => set({ disable_foreign_keys: v }))}
        {check('import-backup', x.backupFirst, opts.backup_first, (v) => set({ backup_first: v }))}
        <p className="font-desc text-xs text-description">{x.backupHint}</p>
      </div>
      <p className="font-desc text-xs text-description">{kind === 'postgres' ? x.atomicPg : x.notAtomic}</p>
    </div>
  )
}
