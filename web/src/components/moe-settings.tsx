import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Code2, Webhook } from 'lucide-react'
import { relTime, useLang, useT } from '@/i18n'
import { moeAPI, type ScriptKind, type ScriptSettings, type ScriptWebhook } from '@/lib/moe'
import { SCRIPT_EXAMPLES, SCRIPT_FIELDS, signingSnippets } from '@/lib/moe-examples'
import { NOTIFY_EVENTS } from '@/lib/types'
import { q as queries } from '@/lib/queries'
import { toastError } from './toast-error'
import { can, useOrgRole } from './shell'
import { SEC_HEAD, SEC_BODY, SwitchRow } from './project-settings'
import { Card, CardHeader, CardBody } from './ui/card'
import { Button } from './ui/button'
import { Badge } from './ui/badge'
import { Field, Input, NativeSelect } from './ui/input'
import { Callout, Skeleton, toast } from './ui/feedback'
import { CodeEditor } from './code-editor'
import { CodeBlock } from './code-block'
import { CopyButton, ErrorState, Segmented } from './common'
import { ConfirmDialog } from './confirm'
import { TabCount, tabCls, tabListCls } from './ui/tabs'

const PROJECT_KINDS = ['request', 'webhook', 'deploy'] as const
const scriptsKey = (org: string, project: string) => ['moe-scripts', org, project]
const pretty = (v: unknown) => JSON.stringify(v, null, 2)

export function stateTone(state: string) {
  return state === 'running' ? 'ok' : state === 'failed' ? 'danger' : state === 'installing' || state === 'starting' ? 'progress' : 'outline'
}

export function PlatformMoeSettings() {
  const T = useT(), t = T.extensions.moe.platform, states = T.extensions.moe.state
  const q = useQuery({ queryKey: ['moe-platform'], queryFn: moeAPI.platform, refetchInterval: 15000 })
  const nodes = useQuery(queries.nodes())
  const qc = useQueryClient()
  const save = useMutation({
    mutationFn: (enabled: boolean) => moeAPI.putPlatform({ ...q.data!.settings, enabled }),
    onSuccess: v => qc.setQueryData(['moe-platform'], v),
    onError: () => toast(t.saveFailed, 'danger'),
  })
  const settings = q.data?.settings
  return <Card>
    <CardHeader className={SEC_HEAD} description={t.description} />
    <CardBody className={`${SEC_BODY} flex flex-col gap-5`}>
      <SwitchRow id="moe-enabled" label={t.enable} hint={t.enableHint} checked={settings?.enabled ?? false} disabled={!settings || save.isPending} onChange={enabled => save.mutate(enabled)} />
      {q.isPending && <p role="status" className="font-desc text-sm text-description">{t.loading}</p>}
      {q.isError && <ErrorState error={q.error} onRetry={() => q.refetch()} />}
      {settings && <div className="flex flex-wrap items-start justify-between gap-3 font-desc text-sm text-description">
        <span>{settings.enabled ? t.on : t.off}</span>
        <details className="max-w-md"><summary className="cursor-pointer">{t.limits}</summary><p className="mt-2">{t.limitsBody(settings.cpu, settings.memory_mb)}</p><p className="mt-1">{t.limitsShared}</p></details>
      </div>}
      {settings && q.data?.nodes.length === 0 && <p className="font-desc text-sm text-description">{t.noNodes}</p>}
      {!!q.data?.nodes.length && <ul className="divide-y divide-border-light">{q.data.nodes.map(n => <li key={n.node} className="flex flex-wrap items-center justify-between gap-3 py-3">
        <span className="break-words text-sm font-medium text-title" title={n.node}>{nodes.data?.items.find(node => node.id === n.node)?.name || n.node}</span>
        <span className="flex flex-wrap items-center gap-3 font-desc text-sm text-description">
          <Badge tone={stateTone(n.state)}>{states[n.state] ?? n.state}</Badge>
          <span>{t.nodeCounts(n.inspections, n.failures)}</span>
        </span>
        {n.error && <p className="basis-full font-desc text-sm text-danger-fg">{n.error}</p>}
      </li>)}</ul>}
    </CardBody>
  </Card>
}

export function ProjectMoeSettings({ org, project }: { org: string; project: string }) {
  const t = useT().extensions.moe
  const owner = can(useOrgRole(org), 'owner')
  const q = useQuery({ queryKey: scriptsKey(org, project), queryFn: () => moeAPI.project(org, project) })
  const [kind, setKind] = React.useState<ScriptKind>('request')
  const converter = q.data?.bindings.some(b => b.kind === 'webhook' && b.version_id)
  // The page header carries the title and what extensions are for.
  return <div className="flex flex-col gap-8">
    <Card>
      <CardBody className="flex flex-col gap-5 py-0">
        <div role="tablist" aria-label={t.kindsLabel} className={tabListCls}>
          {PROJECT_KINDS.map(k => <button type="button" role="tab" key={k} aria-selected={kind === k} className={tabCls(kind === k)} onClick={() => setKind(k)}>{t.kinds[k]}</button>)}
        </div>
        {!owner && <Callout>{t.project.readOnly}</Callout>}
        <Scripts key={kind} org={org} project={project} kind={kind} owner={owner} query={q} />
      </CardBody>
    </Card>
    {kind === 'webhook' && <WebhookEndpoints org={org} project={project} owner={owner} converter={!!converter} />}
  </div>
}

export function NotificationMoeSettings({ org }: { org: string }) {
  const t = useT().extensions.moe
  const owner = can(useOrgRole(org), 'owner')
  const q = useQuery({ queryKey: scriptsKey(org, ''), queryFn: () => moeAPI.project(org, '') })
  return <Card>
    <CardHeader className={SEC_HEAD} icon={<Code2 />} title={t.notification.title} description={t.notification.description} />
    <CardBody className={`${SEC_BODY} flex flex-col gap-6`}>
      <Scripts org={org} project="" kind="notification" owner={owner} query={q} />
    </CardBody>
  </Card>
}

type ScriptsQuery = { data?: ScriptSettings; isPending: boolean; isError: boolean; error: unknown; refetch: () => unknown }

function Scripts({ query, ...props }: { org: string; project: string; kind: ScriptKind; owner: boolean; query: ScriptsQuery }) {
  if (query.isPending) return <div className="flex flex-col gap-3" aria-hidden><Skeleton className="w-2/3" /><Skeleton className="h-40" /><Skeleton className="h-64" /></div>
  if (query.isError || !query.data) return <ErrorState error={query.error} onRetry={() => query.refetch()} />
  return <ScriptPanel {...props} settings={query.data} />
}

function FieldList({ title, names, docs, optional, optionalLabel }: { title: string; names: string[]; docs: Record<string, string>; optional: string[]; optionalLabel: string }) {
  return <div className="min-w-0">
    <p className="mb-1 text-sm font-medium text-subtitle">{title}</p>
    <dl className="divide-y divide-border-light">{names.map(n => <div key={n} className="py-2.5">
      <dt className="font-mono text-sm text-title">{n}{optional.includes(n) && <span className="ml-2 font-desc text-xs text-description">{optionalLabel}</span>}</dt>
      <dd className="mt-0.5 font-desc text-sm text-description">{docs[n]}</dd>
    </div>)}</dl>
  </div>
}

function ScriptPanel({ org, project, kind, owner, settings }: { org: string; project: string; kind: ScriptKind; owner: boolean; settings: ScriptSettings }) {
  const T = useT(), t = T.extensions.moe, lang = useLang(), qc = useQueryClient()
  const examples = SCRIPT_EXAMPLES[kind], first = examples[0]!
  const [example, setExample] = React.useState(first.id)
  const shown = examples.find(e => e.id === example) ?? first
  const [name, setName] = React.useState(t.examples[first.id] ?? t.defaultName[kind])
  const [source, setSource] = React.useState(first.source)
  const formatting = React.useRef<AbortController | null>(null)
  const [formatPending, setFormatPending] = React.useState(false)
  const [input, setInput] = React.useState(pretty(first.input))
  const [result, setResult] = React.useState<string>()
  const [confirmOff, setConfirmOff] = React.useState(false)
  const [view, setView] = React.useState<'docs' | 'examples' | 'editor' | 'versions'>(() => owner && settings.versions.some(v => v.kind === kind) ? 'editor' : 'docs')
  React.useEffect(() => () => { formatting.current?.abort() }, [source, org, project, kind, view])
  const binding = settings.bindings.find(b => b.kind === kind)
  const versions = settings.versions.filter(v => v.kind === kind)
  const active = binding?.version_id ? versions.find(v => v.id === binding.version_id) : undefined
  const [closed, setClosed] = React.useState(binding?.fail_closed ?? false)
  React.useEffect(() => { setClosed(binding?.fail_closed ?? false) }, [binding?.revision, binding?.fail_closed])
  const refresh = () => qc.invalidateQueries({ queryKey: scriptsKey(org, project) })
  const nameId = React.useId()
  const fields = SCRIPT_FIELDS[kind], docs = t.fields[kind]

  const test = useMutation({
    mutationFn: async () => {
      let parsed: unknown
      try { parsed = JSON.parse(input) } catch { throw new Error(t.editor.invalidJSON) }
      return moeAPI.test(org, project, { kind, source, input: parsed })
    },
    onMutate: () => setResult(undefined),
    onSuccess: r => setResult(pretty(r)),
    onError: e => toastError(T, e),
  })
  const save = useMutation({
    mutationFn: () => moeAPI.create(org, project, { kind, name: name.trim() || t.defaultName[kind], source }),
    onSuccess: async v => { toast(t.editor.saved(v.name)); await refresh() },
    onError: e => toastError(T, e),
  })
  const bind = useMutation({
    mutationFn: (version_id: string) => moeAPI.bind(org, project, { project_id: project, kind, version_id, fail_closed: closed, revision: binding?.revision ?? 0 }),
    onSuccess: async (_, id) => {
      setConfirmOff(false)
      toast(id ? t.versions.activated(versions.find(v => v.id === id)?.name ?? id) : t.versions.disabled)
      await refresh()
    },
    onError: e => toastError(T, e),
  })
  const format = async () => {
    formatting.current?.abort()
    const request = new AbortController()
    formatting.current = request
    setFormatPending(true)
    try {
      const { formatScript } = await import('@/lib/worker-language/client')
      const formatted = await formatScript(source, request.signal)
      if (!request.signal.aborted) setSource(current => current === source ? formatted : current)
    } catch (e) { if (!request.signal.aborted) toastError(T, e) }
    finally {
      if (formatting.current === request) { formatting.current = null; setFormatPending(false) }
    }
  }
  const load = (code: string, title: string, sample?: unknown) => {
    setSource(code); setName(title); setResult(undefined)
    if (sample !== undefined) setInput(pretty(sample))
  }

  return <>
    <div className="flex flex-wrap items-center justify-between gap-3">
      <div className="min-w-0">
        <p className="font-desc text-sm text-description">{t.active}</p>
        <p className="font-medium text-title">{active ? t.activeVersion(active.name, relTime(lang, active.created_at)) : binding?.version_id || t.activeNone}</p>
      </div>
      {owner && binding?.version_id && <Button size="sm" variant="danger-ghost" onClick={() => setConfirmOff(true)}>{t.versions.disable}</Button>}
    </div>

    <div className="-mx-1 overflow-x-auto px-1 scrollbar-none">
      <Segmented aria-label={t.views.label} value={view} onChange={setView} options={[
        { value: 'docs', label: t.views.docs },
        { value: 'examples', label: t.views.examples },
        { value: 'editor', label: t.views.editor },
        { value: 'versions', label: <>{t.views.versions} <TabCount>{versions.length}</TabCount></> },
      ]} />
    </div>

    {view === 'docs' && <div className="flex flex-col gap-4">
      <p className="max-w-[70ch] font-desc text-sm text-description">{t.when[kind]} {t.docs.contract}</p>
      <div className="grid gap-x-8 gap-y-4 sm:grid-cols-2">
        <FieldList title={t.docs.input} names={fields.in} docs={docs.in} optional={[]} optionalLabel={t.docs.optional} />
        <FieldList title={t.docs.output} names={fields.out} docs={docs.out} optional={fields.optional} optionalLabel={t.docs.optional} />
      </div>
      {kind === 'notification' && <div className="min-w-0">
        <p className="mb-1 text-sm font-medium text-subtitle">{t.events.title}</p>
        <p className="mb-2 max-w-[70ch] font-desc text-sm text-description">{t.events.hint}</p>
        {/* Columns follow the room this list has, not the window: a second column appears only
            when each can hold an event name and its label side by side. */}
        <dl className="grid gap-x-8 grid-cols-[repeat(auto-fill,minmax(min(22rem,100%),1fr))]">{NOTIFY_EVENTS.map(e => <div key={e} className="flex items-baseline justify-between gap-3 border-b border-border-light py-2">
          <dt className="shrink-0 font-mono text-sm text-title">{e}</dt><dd className="min-w-0 text-right font-desc text-sm text-description">{T.notify.events[e] ?? e}</dd>
        </div>)}</dl>
      </div>}
    </div>}

    {view === 'examples' && <div className="grid gap-4 md:grid-cols-[minmax(0,13rem)_minmax(0,1fr)]">
      <ul role="listbox" aria-label={t.docs.examples} className="flex flex-col gap-0.5 max-md:flex-row max-md:overflow-x-auto">
        {examples.map(e => <li key={e.id} className="shrink-0"><button type="button" role="option" aria-selected={e.id === shown.id} onClick={() => setExample(e.id)}
          className={`w-full rounded-md px-2.5 py-2 text-left text-sm transition-colors hover:bg-fill-weak ${e.id === shown.id ? 'bg-fill-weak font-medium text-title' : 'text-subtitle'}`}>{t.examples[e.id] ?? e.id}</button></li>)}
      </ul>
      <div className="flex min-w-0 flex-col gap-3">
        <div className="flex flex-wrap items-start justify-between gap-3">
          <p className="min-w-0 max-w-[60ch] flex-1 font-desc text-sm text-description">{t.exampleUses[shown.id]}</p>
          {owner && <Button size="sm" className="shrink-0" onClick={() => { load(shown.source, t.examples[shown.id] ?? t.defaultName[kind], shown.input); setView('editor') }}>{t.docs.useExample}</Button>}
        </div>
        <CodeBlock code={shown.source} language="javascript" label={`${kind}.js`} />
      </div>
    </div>}

    {view === 'editor' && <div className="flex flex-col gap-4">
      {owner && <Field label={t.editor.name} htmlFor={nameId}><Input id={nameId} value={name} maxLength={100} onChange={e => setName(e.target.value)} /></Field>}
      <CodeEditor title={t.editor.source} filename={`${kind}.js`} language="javascript" value={source} onChange={setSource} readOnly={!owner} minLines={10} maxLines={28}
        headerActions={owner && <Button size="xs" loading={formatPending} onClick={() => void format()}>{t.editor.format}</Button>} />
      {owner && <>
        <CodeEditor title={t.editor.testInput} filename="input.json" language="json" value={input} onChange={setInput} minLines={4} maxLines={16}
          headerActions={<Button size="xs" onClick={() => { try { setInput(pretty(JSON.parse(input))) } catch { toast(t.editor.invalidJSON, 'danger') } }}>{t.editor.format}</Button>} />
        <p className="max-w-[70ch] font-desc text-sm text-description">{t.editor.testHint}</p>
        <div className="flex flex-wrap gap-2">
          <Button loading={test.isPending} onClick={() => test.mutate()}>{t.editor.test}</Button>
          <Button variant="primary" loading={save.isPending} onClick={() => save.mutate()}>{t.editor.save}</Button>
        </div>
        {result && <CodeBlock code={result} language="json" label={t.editor.result} />}
      </>}
    </div>}

    {view === 'versions' && <div className="flex flex-col gap-4">
      {kind === 'request' && <SwitchRow id={`moe-fail-closed-${project}`} label={t.editor.failClosed} hint={t.editor.failClosedHint} checked={closed} disabled={!owner} onChange={setClosed} />}
      {kind === 'request' && owner && binding?.version_id && closed !== binding.fail_closed && <Button className="self-start" size="sm" loading={bind.isPending} onClick={() => bind.mutate(binding.version_id)}>{t.editor.failClosedSave}</Button>}
      {versions.length === 0 ? <p className="font-desc text-sm text-description">{t.versions.empty}</p> : <ul className="divide-y divide-border-light">{versions.map(v => {
        const inUse = v.id === binding?.version_id
        return <li key={v.id} className="flex flex-wrap items-center justify-between gap-3 py-3 first:pt-0">
          <div className="min-w-0">
            <p className="flex flex-wrap items-center gap-2 font-medium text-title">{v.name}{inUse && <Badge tone="ok">{t.versions.active}</Badge>}</p>
            <p className="mt-0.5 flex flex-wrap gap-x-3 font-desc text-xs text-description"><span>{relTime(lang, v.created_at)}</span><span className="font-mono">{v.sha256.slice(0, 12)}</span></p>
          </div>
          <div className="flex gap-2">
            <Button size="sm" variant="ghost" onClick={() => { load(v.source, v.name); setView('editor') }}>{t.versions.load}</Button>
            {owner && !inUse && <Button size="sm" disabled={bind.isPending} loading={bind.isPending && bind.variables === v.id} onClick={() => bind.mutate(v.id)}>{t.versions.activate}</Button>}
          </div>
        </li>
      })}</ul>}
    </div>}

    <ConfirmDialog open={confirmOff} onOpenChange={setConfirmOff} title={t.versions.disableTitle} body={t.versions.disableBody} confirmLabel={t.versions.disable} danger loading={bind.isPending} onConfirm={() => bind.mutate('')} />
  </>
}

function randomSecret() {
  const bytes = new Uint8Array(32)
  crypto.getRandomValues(bytes)
  return Array.from(bytes, b => b.toString(16).padStart(2, '0')).join('')
}

function WebhookEndpoints({ org, project, owner, converter }: { org: string; project: string; owner: boolean; converter: boolean }) {
  const T = useT(), t = T.extensions.moe.webhooks, lang = useLang(), qc = useQueryClient()
  const key = ['moe-webhooks', org, project]
  const hooks = useQuery({ queryKey: key, queryFn: () => moeAPI.webhooks(org, project) })
  const services = useQuery(queries.services(org, project))
  const envs = useQuery(queries.environments(org, project))
  const allServices = services.data?.items ?? [], allEnvs = envs.data?.items ?? []
  const gitServices = allServices.filter(s => s.source.type === 'git')
  const prodEnvs = allEnvs.filter(e => e.kind === 'production')
  const [service, setService] = React.useState('')
  const [environment, setEnvironment] = React.useState('')
  const [secret, setSecret] = React.useState('')
  const [created, setCreated] = React.useState<string>()
  const [revoking, setRevoking] = React.useState<ScriptWebhook>()
  const [snippet, setSnippet] = React.useState<'curl' | 'node'>('curl')
  const [picked, setPicked] = React.useState<'list' | 'create' | 'signing'>()
  const svc = service || gitServices[0]?.id || '', env = environment || prodEnvs[0]?.id || ''
  const origin = typeof window === 'undefined' ? '' : window.location.origin
  const ids = { service: React.useId(), environment: React.useId(), secret: React.useId() }
  const create = useMutation({
    mutationFn: () => moeAPI.webhook(org, project, { service_id: svc, environment_id: env, secret }),
    onSuccess: async r => { setSecret(''); setCreated(origin + r.path); setPicked('list'); await qc.invalidateQueries({ queryKey: key }) },
    onError: e => toastError(T, e),
  })
  const revoke = useMutation({
    mutationFn: (id: string) => moeAPI.revokeWebhook(org, project, id),
    onSuccess: async (_, id) => { setRevoking(undefined); if (created?.endsWith('/' + id)) setCreated(undefined); toast(t.revoked); await qc.invalidateQueries({ queryKey: key }) },
    onError: e => toastError(T, e),
  })
  const nameOf = (list: { id: string; name: string }[], id: string) => list.find(x => x.id === id)?.name ?? t.deleted
  const items = hooks.data?.webhooks ?? []
  const exampleURL = created ?? (items[0] ? origin + items[0].path : `${origin}/api/v1/script-webhooks/${org}/jwh_…`)
  const code = signingSnippets(exampleURL)
  const secretOK = secret.length >= 32 && secret.length <= 256

  type View = 'list' | 'create' | 'signing'
  const view: View = picked ?? (items.length || hooks.isPending || !owner ? 'list' : 'create')
  return <Card>
    <CardHeader className={SEC_HEAD} icon={<Webhook />} title={t.title} description={t.description} />
    <CardBody className={`${SEC_BODY} flex flex-col gap-5`}>
      {!converter && <Callout tone="warn">{t.needsScript}</Callout>}
      <div className="-mx-1 overflow-x-auto px-1 scrollbar-none">
        <Segmented<View> aria-label={t.views.label} value={view} onChange={setPicked} options={[
          { value: 'list', label: <>{t.views.list} <TabCount>{items.length}</TabCount></> },
          ...(owner ? [{ value: 'create' as const, label: t.views.create }] : []),
          { value: 'signing', label: t.views.signing },
        ]} />
      </div>

      {view === 'list' && <div className="flex flex-col gap-3">
        {created && <Callout tone="ok" title={t.created}><span className="flex min-w-0 items-center gap-2"><code className="min-w-0 break-all font-mono text-xs">{created}</code><CopyButton value={created} className="shrink-0" /></span></Callout>}
        {hooks.isPending ? <Skeleton className="h-16" /> : hooks.isError ? <ErrorState error={hooks.error} onRetry={() => hooks.refetch()} /> : items.length === 0
          ? <p className="font-desc text-sm text-description">{t.empty}</p>
          : <ul className="divide-y divide-border-light">{items.map(h => {
            const url = origin + h.path
            return <li key={h.id} className="flex flex-col gap-1.5 py-3 first:pt-0">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <p className="flex flex-wrap items-baseline gap-x-2 font-medium text-title">{nameOf(allServices, h.service_id)}<span className="font-desc text-sm font-normal text-description">{nameOf(allEnvs, h.environment_id)}</span></p>
                {owner && <Button size="sm" variant="danger-ghost" onClick={() => setRevoking(h)}>{t.revoke}</Button>}
              </div>
              <div className="flex min-w-0 items-center gap-2"><code className="min-w-0 truncate font-mono text-xs text-description" title={url}>{url}</code><CopyButton value={url} ariaLabel={`${T.common.copy} ${t.url}`} className="shrink-0" /></div>
              <p className="font-desc text-xs text-description">{t.createdAt(relTime(lang, h.created_at))}</p>
            </li>
          })}</ul>}
      </div>}

      {view === 'create' && owner && (services.isSuccess && envs.isSuccess && (!gitServices.length || !prodEnvs.length) ? <p className="font-desc text-sm text-description">{t.noTargets}</p> : <form className="flex flex-col gap-4" onSubmit={e => { e.preventDefault(); if (secretOK && svc && env) create.mutate() }}>
        <div className="grid gap-4 sm:grid-cols-2">
          <Field label={t.service} htmlFor={ids.service}><NativeSelect id={ids.service} value={svc} onChange={e => setService(e.target.value)}>{gitServices.map(s => <option key={s.id} value={s.id}>{s.source.branch ? `${s.name} (${s.source.branch})` : s.name}</option>)}</NativeSelect></Field>
          <Field label={t.environment} htmlFor={ids.environment}><NativeSelect id={ids.environment} value={env} onChange={e => setEnvironment(e.target.value)}>{prodEnvs.map(e => <option key={e.id} value={e.id}>{e.name}</option>)}</NativeSelect></Field>
        </div>
        <Field label={t.secret} hint={t.secretHint} htmlFor={ids.secret}>
          <div className="flex gap-2">
            <Input id={ids.secret} type="password" autoComplete="new-password" spellCheck={false} className="font-mono" minLength={32} maxLength={256} value={secret} onChange={e => setSecret(e.target.value)} />
            {secret && <CopyButton value={secret} ariaLabel={`${T.common.copy} ${t.secret}`} className="shrink-0" />}
            <Button type="button" className="shrink-0" onClick={() => setSecret(randomSecret())}>{t.generate}</Button>
          </div>
        </Field>
        <Button type="submit" variant="primary" className="self-start" disabled={!secretOK || !svc || !env} loading={create.isPending}>{t.create}</Button>
      </form>)}

      {view === 'signing' && <div className="flex flex-col gap-3">
        <p className="max-w-[70ch] font-desc text-sm text-description">{t.signingBody}</p>
        <CodeBlock code={code[snippet]} language={snippet === 'curl' ? 'bash' : 'javascript'} tabs={<Segmented size="sm" aria-label={t.signing} value={snippet} onChange={setSnippet} options={[{ value: 'curl', label: 'curl' }, { value: 'node', label: 'Node.js' }]} className="border-transparent bg-transparent" />} />
        <p className="max-w-[70ch] font-desc text-sm text-description">{t.responses}</p>
      </div>}

      <ConfirmDialog open={!!revoking} onOpenChange={v => !v && setRevoking(undefined)} title={t.revokeTitle} body={t.revokeBody} confirmLabel={t.revoke} danger loading={revoke.isPending} onConfirm={() => revoking && revoke.mutate(revoking.id)} />
    </CardBody>
  </Card>
}
