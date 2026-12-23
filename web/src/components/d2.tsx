import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { BookOpen, Ellipsis, Link2, Plus, Power, Unlink } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { D2Status, D2View, Environment } from '@/lib/types'
import { useT } from '@/i18n'
import { toastError } from './toast-error'
import { Dot, ErrorState, Segmented } from './common'
import { CodeBlock, type CodeBlockLanguage } from './code-block'
import type { DatabaseSource } from './database-workbench'
import { Button } from './ui/button'
import { Card, CardBody, CardHeader } from './ui/card'
import { Dialog, DialogContent } from './ui/dialog'
import { Callout, Skeleton } from './ui/feedback'
import { Field } from './ui/input'
import { Menu, MenuContent, MenuItem, MenuTrigger } from './ui/menu'
import { NativeSelect } from './ui/select'
import { ConfirmDialog } from './confirm'
import { d2Key } from '@/lib/d2-key'

// The workbench brings the SQL editor (CodeMirror); only the query tab needs it.
const DatabaseWorkbench = React.lazy(() => import('./database-workbench').then((m) => ({ default: m.DatabaseWorkbench })))

export type D2Tab = 'overview' | 'query' | 'docs'

const D2_TARGET = { id: 'd2', name: 'D2', source: { database_kind: 'libsql' } }

const statusTone: Record<D2Status, 'ok' | 'progress' | 'danger' | 'neutral'> = {
  ready: 'ok',
  provisioning: 'progress',
  failed: 'danger',
  disabled: 'neutral',
  deleting: 'progress',
}

/** The ⋯ menu beside the environment chip: turning D2 off deletes every environment's data. */
export function D2Actions({ onDisable }: { onDisable: () => void }) {
  const t = useT()
  return (
    <Menu>
      <MenuTrigger asChild>
        <Button size="icon-sm" variant="ghost" aria-label={t.d2.moreActions} title={t.d2.moreActions}><Ellipsis /></Button>
      </MenuTrigger>
      <MenuContent align="end">
        <MenuItem className="text-danger-fg data-[highlighted]:bg-danger-bg [&_svg]:text-danger-fg" onSelect={onDisable}><Power />{t.d2.disable}</MenuItem>
      </MenuContent>
    </Menu>
  )
}

export function D2Console({ org, project, env, tab, canWrite, owner }: { org: string; project: string; env: Environment; tab: D2Tab; canWrite: boolean; owner: boolean }) {
  const view = useQuery({ queryKey: d2Key(org, project, env.id), queryFn: () => api.d2(org, project, env.id) })
  if (tab === 'docs') return <D2Docs />
  if (view.isError) return <ErrorState error={view.error} onRetry={() => view.refetch()} />
  if (!view.data) return <Skeleton className="h-40 w-full" />
  return tab === 'query'
    ? <D2Query org={org} project={project} env={env} view={view.data} canWrite={canWrite} owner={owner} />
    : <D2Overview org={org} project={project} view={view.data} canWrite={canWrite} />
}

function D2Overview({ org, project, view, canWrite }: { org: string; project: string; view: D2View; canWrite: boolean }) {
  const t = useT()
  const qc = useQueryClient()
  const services = useQuery(q.services(org, project))
  const [binding, setBinding] = React.useState(false)
  const [removing, setRemoving] = React.useState<D2View['bindings'][number]>()
  const invalidate = () => {
    void qc.invalidateQueries({ queryKey: d2Key(org, project) })
    void qc.invalidateQueries({ queryKey: qk.services(org, project) })
  }
  const unbind = useMutation({
    mutationFn: (serviceId: string) => api.unbindD2Service(org, project, serviceId),
    onSuccess: () => { setRemoving(undefined); invalidate() },
    onError: (e) => { setRemoving(undefined); toastError(t, e) },
  })
  const bound = new Set(view.bindings.map((b) => b.service_id))
  // Database services bring their own credentials; binding D2 to them makes no sense.
  const available = (services.data?.items ?? []).filter((s) => !bound.has(s.id) && s.source.type !== 'database')

  return (
    <div className="flex flex-col gap-4" data-testid="d2-overview">
      {!canWrite && <Callout>{t.d2.readonly}</Callout>}
      {view.status === 'failed' && <Callout tone="danger" title={t.d2.status.failed}>{t.d2.failedHint}</Callout>}
      <section aria-label={t.d2.title} className="flex flex-wrap items-center gap-x-6 gap-y-2 rounded-xl border border-border-light bg-fill-weak px-4 py-3">
        <span className="flex items-center gap-2 text-base text-title" data-testid="d2-status">
          <Dot tone={statusTone[view.status]} pulse={view.status === 'provisioning' || view.status === 'deleting'} />{t.d2.status[view.status]}
        </span>
        <span className="text-sm text-description">{t.d2.isolated}</span>
      </section>
      <Card>
        <CardHeader icon={<Link2 />} title={t.d2.services.title} description={t.d2.services.hint}
          actions={canWrite && view.bindings.length > 0 && available.length > 0 && <Button size="sm" onClick={() => setBinding(true)}><Plus />{t.d2.services.add}</Button>} />
        <CardBody className="flex flex-col gap-3">
          {view.bindings.length === 0 ? (
            <div className="flex flex-col items-start gap-3 rounded-lg border border-dashed border-border px-4 py-5">
              <p className="font-desc text-sm text-description">{available.length === 0 && canWrite ? t.d2.noServices : t.d2.services.empty}</p>
              {canWrite && available.length > 0 && <Button size="sm" variant="primary" onClick={() => setBinding(true)}><Plus />{t.d2.services.add}</Button>}
            </div>
          ) : (
            <ul className="divide-y divide-border-light rounded-lg border border-border-light" data-testid="d2-bindings">
              {view.bindings.map((b) => (
                <li key={b.service_id} className="flex min-h-12 items-center justify-between gap-3 px-3 py-2 sm:px-4">
                  <span className="min-w-0 truncate text-base text-title">{b.service_name}</span>
                  {canWrite && (b.locked ? (
                    // Disabled buttons swallow hover, so the reason sits on a wrapper.
                    <span title={t.d2.services.locked}><Button size="sm" variant="ghost" disabled><Unlink />{t.d2.services.remove}</Button></span>
                  ) : (
                    <Button size="sm" variant="ghost" onClick={() => setRemoving(b)}><Unlink />{t.d2.services.remove}</Button>
                  ))}
                </li>
              ))}
            </ul>
          )}
          <div className="rounded-lg bg-fill-weak px-3 py-2.5">
            <p className="text-sm text-description">{t.d2.envKeys.hint}</p>
            <ul className="mt-2 flex flex-wrap gap-2" data-testid="d2-env-keys">
              {view.env_keys.map((k) => <li key={k}><code className="rounded-sm border border-border-light bg-surface px-1.5 py-0.5 font-mono text-xs text-title">{k}</code></li>)}
            </ul>
          </div>
        </CardBody>
      </Card>
      <BindDialog open={binding} onOpenChange={setBinding} org={org} project={project} services={available} onDone={invalidate} />
      <ConfirmDialog
        open={!!removing}
        onOpenChange={(v) => !v && setRemoving(undefined)}
        title={removing ? t.d2.services.removeTitle(removing.service_name) : ''}
        body={t.d2.services.removeBody}
        confirmLabel={t.d2.services.remove}
        danger
        loading={unbind.isPending}
        onConfirm={() => removing && unbind.mutate(removing.service_id)}
      />
    </div>
  )
}

function BindDialog({ open, onOpenChange, org, project, services, onDone }: {
  open: boolean; onOpenChange: (v: boolean) => void; org: string; project: string
  services: { id: string; name: string }[]; onDone: () => void
}) {
  const t = useT()
  const [choice, setChoice] = React.useState('')
  const selected = services.find((s) => s.id === choice)?.id ?? services[0]?.id ?? ''
  const bind = useMutation({
    mutationFn: () => api.bindD2Service(org, project, selected),
    onSuccess: () => { onOpenChange(false); setChoice(''); onDone() },
    onError: (e) => toastError(t, e),
  })
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent title={t.d2.services.add} description={t.d2.services.addHint}>
        <form className="flex flex-col gap-4" onSubmit={(e) => { e.preventDefault(); if (selected) bind.mutate() }}>
          <Field htmlFor="d2-service" label={t.d2.services.select}>
            <NativeSelect id="d2-service" value={selected} onChange={(e) => setChoice(e.target.value)}>
              {services.map((s) => <option key={s.id} value={s.id}>{s.name}</option>)}
            </NativeSelect>
          </Field>
          <div className="flex justify-end gap-2">
            <Button type="button" variant="ghost" onClick={() => onOpenChange(false)}>{t.common.cancel}</Button>
            <Button type="submit" variant="primary" disabled={!selected} loading={bind.isPending}>{t.d2.services.confirm}</Button>
          </div>
        </form>
      </DialogContent>
    </Dialog>
  )
}

function D2Query({ org, project, env, view, canWrite, owner }: { org: string; project: string; env: Environment; view: D2View; canWrite: boolean; owner: boolean }) {
  const t = useT()
  const source = React.useMemo<DatabaseSource>(() => ({
    browse: (body, signal) => api.browseD2(org, project, env.id, body, signal),
    query: (body, signal) => api.queryD2(org, project, env.id, body, signal),
  }), [org, project, env.id])
  if (!canWrite) return <Callout>{t.d2.queryMembersOnly}</Callout>
  if (view.status !== 'ready') return view.status === 'failed' ? <Callout tone="danger" title={t.d2.status.failed}>{t.d2.failedHint}</Callout> : <Callout>{t.d2.notReady}</Callout>
  return (
    <React.Suspense fallback={<Skeleton className="h-40 w-full" />}>
      <DatabaseWorkbench key={`${org}/${project}/${env.id}`} org={org} service={D2_TARGET} environment={env} owner={owner} source={source} />
    </React.Suspense>
  )
}

type Snippet = { id: string; label: string; lang: CodeBlockLanguage; install?: string; code: string }

const SNIPPETS: Snippet[] = [
  {
    id: 'ts', label: 'TypeScript / Bun', lang: 'typescript', install: 'bun add @evumi/berth @libsql/client',
    code: `import { openLibSQLDocumentStore } from '@evumi/berth/documents/libsql'

const db = await openLibSQLDocumentStore({
  url: process.env.LIBSQL_URL!,
  authToken: process.env.LIBSQL_AUTH_TOKEN,
})

const posts = db.collection<{ title: string; views: number }>('posts')
const { insertedId } = await posts.insertOne({ title: 'Hello D2', views: 0 })
await posts.updateOne({ _id: insertedId }, { $inc: { views: 1 } })
const top = await posts.find({ views: { $gte: 1 } }).sort({ views: -1 }).limit(20).toArray()`,
  },
  {
    id: 'sql', label: 'SQL', lang: 'typescript', install: 'npm install @libsql/client',
    code: `import { createClient } from '@libsql/client'

const db = createClient({
  url: process.env.LIBSQL_URL!,
  authToken: process.env.LIBSQL_AUTH_TOKEN,
})

await db.execute('CREATE TABLE IF NOT EXISTS users (id INTEGER PRIMARY KEY, email TEXT UNIQUE)')
await db.execute({ sql: 'INSERT INTO users (email) VALUES (?)', args: ['a@example.com'] })
const { rows } = await db.execute('SELECT id, email FROM users')`,
  },
  {
    id: 'python', label: 'Python', lang: 'python', install: 'pip install libsql',
    code: `import os
import libsql

conn = libsql.connect(
    database=os.environ["LIBSQL_URL"],
    auth_token=os.environ.get("LIBSQL_AUTH_TOKEN", ""),
)
conn.execute("CREATE TABLE IF NOT EXISTS users (id INTEGER PRIMARY KEY, email TEXT UNIQUE)")
conn.execute("INSERT INTO users (email) VALUES (?)", ("a@example.com",))
conn.commit()
print(conn.execute("SELECT id, email FROM users").fetchall())`,
  },
  {
    id: 'go', label: 'Go', lang: 'go', install: 'go get github.com/tursodatabase/libsql-client-go/libsql',
    code: `import (
	"database/sql"
	"os"

	_ "github.com/tursodatabase/libsql-client-go/libsql"
)

dsn := os.Getenv("LIBSQL_URL") + "?authToken=" + os.Getenv("LIBSQL_AUTH_TOKEN")
db, err := sql.Open("libsql", dsn)
if err != nil {
	return err
}
defer db.Close()
_, err = db.Exec("INSERT INTO users (email) VALUES (?)", "a@example.com")`,
  },
]

function D2Docs() {
  const t = useT()
  const [id, setId] = React.useState('ts')
  const snippet = SNIPPETS.find((s) => s.id === id) ?? SNIPPETS[0]!
  return (
    <Card data-testid="d2-docs">
      <CardHeader icon={<BookOpen />} title={t.d2.docs.title} description={t.d2.docs.body} />
      <CardBody className="flex flex-col gap-3">
        <ol className="flex list-decimal flex-col gap-1 pl-5 font-desc text-sm text-description">
          {t.d2.docs.steps.map((step) => <li key={step}>{step}</li>)}
        </ol>
        <p className="font-desc text-sm text-description">{t.d2.docs.hints[snippet.id as keyof typeof t.d2.docs.hints]}</p>
        {snippet.install && <CodeBlock code={snippet.install} language="bash" testId="d2-install" />}
        <CodeBlock
          code={snippet.code}
          language={snippet.lang}
          testId="d2-snippet"
          preClassName="max-h-[28rem] overflow-y-auto"
          tabs={<Segmented size="sm" aria-label={t.d2.docs.language} value={snippet.id} onChange={setId}
            options={SNIPPETS.map((s) => ({ value: s.id, label: s.label }))} className="border-transparent bg-transparent" />}
        />
      </CardBody>
    </Card>
  )
}
