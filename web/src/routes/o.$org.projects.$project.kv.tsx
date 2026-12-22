import * as React from 'react'
import { createFileRoute, useNavigate } from '@tanstack/react-router'
import { useInfiniteQuery, useMutation, useQuery, useQueryClient, useSuspenseQuery } from '@tanstack/react-query'
import { KeyRound, Pencil, Plus, Search, Trash2 } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { Environment, KvEncoding, KvItem, ProjectCapabilities } from '@/lib/types'
import { RegionSwitcher } from '@/components/region-switcher'
import { KV_SNIPPETS, base64ToUtf8, expires, isBase64, parseTtl, utf8ToBase64, type KvSnippetId } from '@/lib/capabilities'
import { isRegional, resolveRegion, sameQueryOtherCell, selectedCell } from '@/lib/valkey-cells'
import { fmtBytes } from '@/lib/utils'
import { errorText, pickLang, useLang, useT } from '@/i18n'
import type { Messages } from '@/i18n/zh'
import { toastError } from '@/components/toast-error'
import { can, useOrgRole } from '@/components/shell'
import { pageDefaults } from '@/components/route-defaults'
import { ErrorState, PageHeader, Segmented } from '@/components/common'
import { CapabilityViews } from '@/components/capability-views'
import { CapabilityEnvTabs as EnvTabs, capabilityEnvironments } from '@/components/capability-env-tabs'
import { CapabilityGate } from '@/components/capabilities'
import { ConfirmDialog } from '@/components/confirm'
import { SEC_BODY, SEC_HEAD } from '@/components/project-settings'
import { Badge } from '@/components/ui/badge'
import { Button, Spinner } from '@/components/ui/button'
import { Card, CardBody, CardHeader } from '@/components/ui/card'
import { DataTable, TableSkeleton, columnHelper } from '@/components/ui/data-table'
import { Pagination, useCursorPagination } from '@/components/ui/pagination'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Callout, EmptyState, Skeleton, toast } from '@/components/ui/feedback'
import { Field, IconInput, Input } from '@/components/ui/input'
import { CodeEditor } from '@/components/code-editor'
import { CodeBlock } from '@/components/code-block'
import { looksLikeJson } from '@/lib/code-edit'

export const Route = createFileRoute('/o/$org/projects/$project/kv')({
  validateSearch: (s: Record<string, unknown>): { env?: string; region?: string } => ({
    ...(typeof s.env === 'string' ? { env: s.env } : {}),
    ...(typeof s.region === 'string' && s.region ? { region: s.region } : {}),
  }),
  loader: ({ context: { queryClient: qc }, params: { org, project } }) =>
    Promise.all([qc.ensureQueryData(q.project(org, project)), qc.ensureQueryData(q.environments(org, project))]),
  ...pageDefaults,
  component: KvPage,
})

const PAGE = 50

function KvPage() {
  const t = useT()
  const { org, project } = Route.useParams()
  const { data } = useSuspenseQuery(q.project(org, project))
  const canWrite = can(useOrgRole(org), 'member')
  return (
    <>
      <PageHeader title={t.capPage.kv.title} description={t.kv.description} />
      <CapabilityGate org={org} project={project} projectName={data.name} tab="kv" canWrite={canWrite}>
        {(caps) => <KvView org={org} project={project} caps={caps} canWrite={canWrite} />}
      </CapabilityGate>
    </>
  )
}

function KvView({ org, project, caps, canWrite }: { org: string; project: string; caps: ProjectCapabilities; canWrite: boolean }) {
  const t = useT()
  const search = Route.useSearch()
  const navigate = useNavigate({ from: Route.fullPath })
  const { data: envs } = useSuspenseQuery(q.environments(org, project))
  const shown = capabilityEnvironments(envs.items)
  const prod = shown.find((e) => e.kind === 'production')
  const env = shown.find((e) => e.id === (envs.items.some((old) => old.id === search.env && old.kind === 'preview') ? 'preview' : search.env)) ?? prod
  // The region stays in the URL, so a reload and back/forward land on the same cell. Previews use the home cell only.
  const regional = isRegional(caps.valkey)
  const region = regional && env?.kind !== 'preview' ? resolveRegion(caps.valkey, search.region) : ''
  const cell = regional ? selectedCell(caps.valkey, region) : undefined
  const select = (id: string) => navigate({ search: { ...(id === prod?.id ? {} : { env: id }), ...(search.region ? { region: search.region } : {}) }, replace: true })
  const selectRegion = (next: string) => navigate({ search: (prev) => ({ ...prev, region: next || undefined }) })
  const [view, setView] = React.useState<'data' | 'connect'>('data')
  const st = cell?.status ?? caps.valkey.status
  const [fetching, setFetching] = React.useState(false)
  return (
    <>
      <EnvTabs
        reset={{ org, project, capability: 'kv' }}
        envs={shown}
        current={env?.id}
        onSelect={select}
        actions={regional && view === 'data' ? env?.kind === 'preview' ? <span className="font-desc text-sm text-description">{t.kvCells.noPreviewRegions}</span> : <RegionSwitcher valkey={caps.valkey} value={region} onChange={selectRegion} label={t.kvCells.switcherKv} loading={fetching} /> : undefined}
      />
      <CapabilityViews value={view} onChange={setView} label={t.capPage.kv.title} options={[
        { value: 'data', label: t.capabilityViews.data },
        { value: 'connect', label: t.capabilityViews.connect },
      ]}>
      {view === 'data' && <>
      {!canWrite && <Callout>{t.kv.viewerHint}</Callout>}
      {st === 'provisioning' || st === 'none' ? (
        <Callout title={t.caps.valkeyStatus.provisioning} action={<Spinner />}>
          {cell && regional ? t.kvCells.cellNotReady(cell.region) : t.kv.provisioning}
        </Callout>
      ) : st === 'deleting' ? (
        <Callout tone="warn">{t.kv.deleting}</Callout>
      ) : st === 'failed' ? (
        <Callout tone="danger" title={t.kv.failedTitle}>
          {(cell?.error ?? caps.valkey.error) && <span className="block break-words font-mono text-sm">{cell?.error ?? caps.valkey.error}</span>}
          <span className="mt-1 block">{t.caps.failedHint}</span>
        </Callout>
      ) : (
        env && <KvBrowser key={JSON.stringify([org, project, env.id])} org={org} project={project} env={env} region={region} canWrite={canWrite} onFetching={setFetching} />
      )}
      </>}
      {view === 'connect' && <KvConnect />}
      </CapabilityViews>
    </>
  )
}

function fmtTtl(t: Messages, s: number): string {
  if (s < 60) return t.common.seconds(s)
  if (s < 3600) return t.common.minutes(Math.round(s / 60))
  if (s < 86400) return t.common.hours(Math.round(s / 3600))
  return t.common.days(Math.round(s / 86400))
}

const col = columnHelper<KvItem>()

function KvBrowser({ org, project, env, region, canWrite, onFetching }: { org: string; project: string; env: Environment; region: string; canWrite: boolean; onFetching: (v: boolean) => void }) {
  const t = useT()
  const qc = useQueryClient()
  const [input, setInput] = React.useState('')
  const [prefix, setPrefix] = React.useState('')
  React.useEffect(() => {
    const id = setTimeout(() => setPrefix(input), 250)
    return () => clearTimeout(id)
  }, [input])
  const [editing, setEditing] = React.useState<KvItem | 'new'>()
  const [deleting, setDeleting] = React.useState<KvItem>()
  const cellKey = qk.kvCell(org, project, env.id, region)
  const queryKey = [...cellKey, 'keys', prefix]
  const keys = useInfiniteQuery({
    queryKey,
    queryFn: async ({ pageParam }) => {
      const batch = pageParam.buffered.length
        ? { items: pageParam.buffered, next: pageParam.cursor }
        : await api.kvKeys(org, project, env.id, { prefix, cursor: pageParam.cursor || undefined, limit: PAGE, region })
      // SCAN's COUNT is a hint: preserve oversized batches without rendering over 50 rows.
      const buffered = batch.items.slice(PAGE)
      return { items: batch.items.slice(0, PAGE), next: buffered.length ? 'buffered' : batch.next, cursor: batch.next, buffered }
    },
    initialPageParam: { cursor: '', buffered: [] as KvItem[] },
    getNextPageParam: (last) => last.next ? { cursor: last.cursor, buffered: last.buffered } : undefined,
    retry: false,
    // Switching region keeps the previous cell's keys on screen until the next cell's arrive.
    placeholderData: (prev, prevQuery) => (prevQuery && sameQueryOtherCell(prevQuery.queryKey, queryKey) ? prev : undefined),
  })
  // Switched off elsewhere meanwhile: let the page fall back to its "turn on" view.
  React.useEffect(() => {
    if (keys.error instanceof ApiError && keys.error.code === 'capability_disabled') void qc.invalidateQueries({ queryKey: qk.capabilities(org, project) })
  }, [keys.error, qc, org, project])
  const pagination = useCursorPagination(keys, JSON.stringify([org, project, env.id, region, prefix]))
  const { items } = pagination
  const switching = keys.isPlaceholderData
  React.useEffect(() => onFetching(switching), [onFetching, switching])
  const del = useMutation({
    mutationFn: (key: string) => api.kvDelete(org, project, env.id, key, region),
    onSuccess: () => {
      setDeleting(undefined)
      toast(t.kv.deleted)
      void qc.invalidateQueries({ queryKey: cellKey })
      void qc.invalidateQueries({ queryKey: qk.capabilities(org, project) })
    },
    onError: (e) => {
      setDeleting(undefined)
      toastError(t, e)
    },
  })
  const columns = React.useMemo(
    () => [
      col.accessor('key', {
        header: t.kv.columns.key,
        cell: (c) => (
          <span className="block max-w-[min(56vw,32rem)] truncate font-mono text-sm text-title" title={c.getValue()}>
            {c.getValue()}
          </span>
        ),
      }),
      col.accessor('type', { header: t.kv.columns.type, cell: (c) => <Badge tone="outline" className="font-mono">{c.getValue()}</Badge> }),
      col.accessor('size', { header: t.kv.columns.size, cell: (c) => <span className="whitespace-nowrap text-sm tabular-nums text-description">{fmtBytes(c.getValue())}</span> }),
      col.accessor('ttl_seconds', {
        header: t.kv.columns.ttl,
        cell: (c) => {
          const v = c.getValue()
          return <span className="whitespace-nowrap text-sm tabular-nums text-description">{expires(v) ? t.kv.ttlIn(fmtTtl(t, v)) : t.kv.noExpiry}</span>
        },
      }),
      ...(canWrite
        ? [
            col.display({
              id: 'actions',
              header: () => <span className="sr-only">{t.common.edit}</span>,
              cell: (c) => (
                <div className="flex justify-end gap-0.5" onClick={(e) => e.stopPropagation()}>
                  <Button size="icon-sm" variant="ghost" aria-label={`${t.kv.edit} ${c.row.original.key}`} title={t.kv.edit} onClick={() => setEditing(c.row.original)}>
                    <Pencil />
                  </Button>
                  <Button size="icon-sm" variant="danger-ghost" aria-label={`${t.common.delete} ${c.row.original.key}`} title={t.common.delete} onClick={() => setDeleting(c.row.original)}>
                    <Trash2 />
                  </Button>
                </div>
              ),
            }),
          ]
        : []),
    ],
    [t, canWrite],
  )

  return (
    <section className="flex flex-col gap-3" aria-label={t.capPage.kv.title}>
      <div className="flex items-center gap-2">
        <IconInput
          icon={<Search />}
          value={input}
          onChange={(e) => setInput(e.target.value)}
          placeholder={t.kv.search}
          aria-label={t.kv.search}
          wrapperClassName="flex-1"
          className="font-mono text-sm placeholder:font-sans"
          spellCheck={false}
          autoComplete="off"
        />
        {canWrite && (
          <Button variant="primary" onClick={() => setEditing('new')} className="shrink-0">
            <Plus />
            <span className="max-sm:sr-only">{t.kv.add}</span>
          </Button>
        )}
      </div>
      <Card data-testid="kv-keys" aria-busy={switching || undefined} className={switching ? 'opacity-60 transition-opacity duration-100' : 'transition-opacity duration-100'}>
        {keys.isError && !(keys.error instanceof ApiError && keys.error.code === 'capability_disabled') && (
          <ErrorState error={keys.error} onRetry={() => keys.isFetchNextPageError ? keys.fetchNextPage() : keys.refetch()} />
        )}
        {keys.isPending ? (
          <TableSkeleton rows={6} />
        ) : items.length === 0 ? (
          !keys.isError && (pagination.hasPrevious || pagination.hasNext ? (
            <p className="px-4 py-10 text-center font-desc text-base text-description">{t.common.pagination.emptyPage}</p>
          ) : prefix ? (
            <p className="px-4 py-10 text-center font-desc text-base text-description">{t.kv.noMatch(prefix)}</p>
          ) : (
            <EmptyState icon={KeyRound} title={t.kv.empty} body={t.kv.emptyHint} />
          ))
        ) : (
          <DataTable
            columns={columns}
            data={items}
            getRowId={(k) => k.key}
            onRowClick={canWrite ? (k) => setEditing(k) : undefined}
            meta={{
              key: { className: 'w-full max-w-0' },
              type: { hideOnMobile: true },
              size: { hideOnMobile: true, className: 'text-right' },
              ttl_seconds: { className: 'w-0' },
              actions: { className: 'w-0' },
            }}
          />
        )}
        {keys.data && <Pagination {...pagination} loading={keys.isFetching || del.isPending || input !== prefix} onPrevious={pagination.previous} onNext={pagination.next} />}
      </Card>
      {editing && (
        <KvKeyDialog
          org={org}
          project={project}
          env={env}
          region={region}
          item={editing === 'new' ? undefined : editing}
          onClose={() => setEditing(undefined)}
        />
      )}
      <ConfirmDialog
        open={!!deleting}
        onOpenChange={(v) => !v && setDeleting(undefined)}
        title={deleting ? t.kv.deleteTitle(deleting.key) : ''}
        body={t.kv.deleteBody}
        confirmLabel={t.common.delete}
        danger
        loading={del.isPending}
        onConfirm={() => deleting && del.mutate(deleting.key)}
      />
    </section>
  )
}

/** View and edit one key (members), or add a new one. Only string keys can be written. */
function KvKeyDialog({ org, project, env, region, item, onClose }: { org: string; project: string; env: Environment; region: string; item?: KvItem; onClose: () => void }) {
  const t = useT()
  const qc = useQueryClient()
  const isNew = !item
  const current = useQuery({
    queryKey: [...qk.kvCell(org, project, env.id, region), 'value', item?.key ?? ''],
    queryFn: () => api.kvGet(org, project, env.id, item!.key, region),
    enabled: !isNew,
    retry: false,
    staleTime: 0,
    gcTime: 0,
  })
  const [key, setKey] = React.useState('')
  const [value, setValue] = React.useState('')
  const [encoding, setEncoding] = React.useState<KvEncoding>('utf8')
  const [ttl, setTtl] = React.useState('')
  const [loaded, setLoaded] = React.useState(isNew)
  const [error, setError] = React.useState<{ field: 'key' | 'value' | 'ttl' | 'form'; text: string }>()
  if (!loaded && current.data) {
    setLoaded(true)
    setValue(current.data.value)
    setEncoding(current.data.encoding)
    setTtl(expires(current.data.ttl_seconds) ? String(current.data.ttl_seconds) : '')
  }
  const editable = isNew || item.type === 'string'
  const switchEncoding = (next: KvEncoding) => {
    if (next === encoding) return
    if (next === 'base64') setValue(utf8ToBase64(value))
    else {
      const text = base64ToUtf8(value)
      // Bytes that are not text stay base64.
      if (text === undefined) {
        setError({ field: 'value', text: t.kv.badBase64 })
        return
      }
      setValue(text)
    }
    setError(undefined)
    setEncoding(next)
  }
  const save = useMutation({
    mutationFn: async () => {
      const k = isNew ? key.trim() : item.key
      const secs = parseTtl(ttl)!
      if (isNew) {
        // Adding never overwrites: an existing key is edited from the list.
        const exists = await api.kvGet(org, project, env.id, k, region).then(
          () => true,
          (e) => {
            if (e instanceof ApiError && e.status === 404 && e.code === 'not_found') return false
            throw e
          },
        )
        if (exists) throw new KeyExists()
      }
      return api.kvPut(org, project, env.id, k, { value: encoding === 'base64' ? value.replace(/\s+/g, '') : value, encoding, ttl_seconds: secs }, region)
    },
    onSuccess: () => {
      toast(t.kv.saved)
      void qc.invalidateQueries({ queryKey: qk.kvCell(org, project, env.id, region) })
      void qc.invalidateQueries({ queryKey: qk.capabilities(org, project) })
      onClose()
    },
    onError: (e) => {
      if (e instanceof KeyExists) setError({ field: 'key', text: t.kv.keyExists })
      else setError({ field: 'form', text: errorText(t, e) })
    },
  })
  const submit = () => {
    if (isNew && !key.trim()) return setError({ field: 'key', text: t.kv.keyRequired })
    if (encoding === 'base64' && !isBase64(value)) return setError({ field: 'value', text: t.kv.badBase64 })
    if (parseTtl(ttl) === undefined) return setError({ field: 'ttl', text: t.kv.badTtl })
    setError(undefined)
    save.mutate()
  }
  const errFor = (f: 'key' | 'value' | 'ttl') => (error?.field === f ? error.text : undefined)
  const title = isNew ? t.kv.addTitle : editable ? t.kv.editTitle(item.key) : t.kv.viewTitle(item.key)
  return (
    <Dialog open onOpenChange={(v) => !v && onClose()}>
      <DialogContent
        title={title}
        className="sm:max-w-[600px]"
        footer={
          editable && (
            <>
              <Button onClick={onClose}>{t.common.cancel}</Button>
              <Button variant="primary" loading={save.isPending} disabled={!loaded} onClick={submit}>
                {t.common.save}
              </Button>
            </>
          )
        }
      >
        {current.isError ? (
          <ErrorState error={current.error} onRetry={() => current.refetch()} />
        ) : !loaded ? (
          <div className="flex flex-col gap-3">
            <Skeleton className="h-4 w-24" />
            <Skeleton className="h-40 w-full rounded-lg" />
          </div>
        ) : (
          <form
            className="flex flex-col gap-4"
            onSubmit={(e) => {
              e.preventDefault()
              if (editable) submit()
            }}
          >
            {!editable && <Callout>{t.kv.notString(item!.type)}</Callout>}
            {isNew && (
              <Field label={t.kv.key} htmlFor="kv-key" hint={t.kv.keyHint} error={errFor('key')}>
                <Input id="kv-key" value={key} onChange={(e) => setKey(e.target.value)} className="font-mono text-sm" autoComplete="off" spellCheck={false} autoFocus />
              </Field>
            )}
            <div className="flex flex-col gap-1.5">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <label htmlFor="kv-value" className="text-base font-medium text-title">
                  {t.kv.value}
                </label>
                {editable && (
                  <Segmented<KvEncoding>
                    size="sm"
                    value={encoding}
                    onChange={switchEncoding}
                    options={[
                      { value: 'utf8', label: t.kv.utf8 },
                      { value: 'base64', label: t.kv.base64 },
                    ]}
                  />
                )}
              </div>
              <CodeEditor
                id="kv-value"
                value={value}
                readOnly={!editable}
                onChange={setValue}
                language={encoding === 'utf8' && looksLikeJson(value) ? 'json' : 'plain'}
                autoClose={false}
                minLines={8}
                maxLines={18}
                invalid={!!errFor('value')}
                testId="kv-value"
              />
              {errFor('value') && (
                <p className="font-desc text-xs text-danger-fg" role="alert">
                  {errFor('value')}
                </p>
              )}
            </div>
            {editable && (
              <Field label={t.kv.ttl} htmlFor="kv-ttl" hint={t.kv.ttlHint} error={errFor('ttl')}>
                <Input id="kv-ttl" inputMode="numeric" value={ttl} onChange={(e) => setTtl(e.target.value)} placeholder="0" className="w-40 tabular-nums" />
              </Field>
            )}
            {error?.field === 'form' && <Callout tone="danger">{error.text}</Callout>}
          </form>
        )}
      </DialogContent>
    </Dialog>
  )
}

class KeyExists extends Error {}

function KvConnect() {
  const t = useT()
  const locale = useLang()
  const [lang, setLang] = React.useState<KvSnippetId>('node-redis')
  const snippet = KV_SNIPPETS.find((s) => s.id === lang) ?? KV_SNIPPETS[0]
  return (
    <Card data-testid="kv-connect">
      <CardHeader className={SEC_HEAD} description={t.kv.connectBody} />
      <CardBody className={`${SEC_BODY} flex flex-col gap-3`}>
        <dl className="grid min-w-0 grid-cols-[repeat(auto-fit,minmax(min(100%,20rem),1fr))] gap-4 rounded-lg bg-fill-weak p-4">
          <div className="min-w-0"><dt className="whitespace-nowrap font-mono text-sm text-title">BERTH_KV_URL</dt><dd className="mt-2 font-desc text-sm leading-relaxed text-description">{pickLang(locale, {
            zh: 'Redis 连接地址，包含当前环境的认证信息。由平台在部署时注入。',
            en: 'Redis connection URL with credentials for this environment, injected at deployment.',
            ja: '現在の環境の認証情報を含む Redis 接続 URL です。デプロイ時にプラットフォームが注入します。',
            es: 'URL de conexión de Redis con credenciales para este entorno, inyectada durante el despliegue.',
          })}</dd></div>
          <div className="min-w-0"><dt className="whitespace-nowrap font-mono text-sm text-title">BERTH_KV_PREFIX</dt><dd className="mt-2 font-desc text-sm leading-relaxed text-description">{t.kv.prefixNote}</dd></div>
        </dl>
        <CodeBlock
          code={snippet.code}
          language={snippet.lang}
          testId="kv-snippet"
          tabs={<Segmented<KvSnippetId> size="sm" value={lang} onChange={setLang} options={KV_SNIPPETS.map((s) => ({ value: s.id, label: s.label }))} className="border-transparent bg-transparent" />}
        />
        <p className="font-desc text-sm text-description">{t.kv.viewerHint} {t.kv.ttlHint}</p>
      </CardBody>
    </Card>
  )
}
