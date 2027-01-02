import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Check, Pencil, Plus, Trash2, X } from 'lucide-react'
import { relTime, useLang, useT } from '@/i18n'
import { q as queries } from '@/lib/queries'
import { wafAPI, type WAFProjectView } from '@/lib/waf'
import {
  RouteGoneError, WAF_MAX_API_ROUTES, WAF_ROUTE_METHODS, blankRoute, canMakeRoute, normalizeRoute, writeRouteChange, parseContentTypes, routeErrors, routeFromObserved,
  type RouteChange, type WAFAPIRoute, type WAFAPIRoutePreview, type WAFPreviewInput, type WAFRouteMatch, type WAFRouteScope,
} from '@/lib/waf-traffic'
import { ErrorState, Segmented } from './common'
import { ConfirmDialog } from './confirm'
import { SwitchRow } from './project-settings'
import { toastError } from './toast-error'
import { Badge, Chip } from './ui/badge'
import { Button } from './ui/button'
import { Dialog, DialogContent } from './ui/dialog'
import { Callout, Skeleton, toast } from './ui/feedback'
import { Checkbox, Field, Input, NativeSelect } from './ui/input'
import { Switch, Tooltip } from './ui/menu'
import { TabCount } from './ui/tabs'

type Editing = { route: WAFAPIRoute; cut?: boolean }

function useServiceName(org: string, project: string) {
  const T = useT()
  const services = useQuery(queries.services(org, project))
  return { services: services.data?.items ?? [], loaded: !!services.data, name: (id: string) => services.data?.items.find((s) => s.id === id)?.name ?? (services.data ? T.extensions.waf.project.unknown : id) }
}

/** The project's API routes and what the log suggests. Every change saves at once. */
export function WAFAPIRoutes({ org, project, view, writable }: { org: string; project: string; view: WAFProjectView; writable: boolean }) {
  const T = useT(), t = T.extensions.waf.traffic, r = t.routes, qc = useQueryClient()
  const routes = view.settings.api_routes ?? []
  const service = useServiceName(org, project)
  const [tab, setTab] = React.useState<'list' | 'observed'>('list')
  const [editing, setEditing] = React.useState<Editing | null>(null)
  const [removing, setRemoving] = React.useState<WAFAPIRoute | null>(null)
  const observed = useQuery({ queryKey: ['waf-observed-routes', org, project], queryFn: () => wafAPI.observedRoutes(org, project), refetchInterval: 30000 })
  const save = useMutation({
    mutationFn: ({ change }: { change: RouteChange; done: string }) => writeRouteChange(
      async () => (await wafAPI.project(org, project)).settings.api_routes ?? [],
      (next) => wafAPI.putProject(org, project, { api_routes: next }),
      change,
    ),
    onSuccess: (v, { done }) => {
      qc.setQueryData(['project-waf', org, project], v)
      void qc.invalidateQueries({ queryKey: ['waf-observed-routes', org, project] })
      toast(v.routes_warning || done)
      setEditing(null)
      setRemoving(null)
    },
    onError: (e) => {
      if (!(e instanceof RouteGoneError)) { toastError(T, e); return }
      toast(r.gone, 'info')
      setEditing(null)
      setRemoving(null)
      void qc.invalidateQueries({ queryKey: ['project-waf', org, project] })
    },
  })
  const full = routes.length >= WAF_MAX_API_ROUTES
  const pending = observed.data?.items.filter((o) => !o.covered).length

  return <div className="flex flex-col gap-4">
    <p className="font-desc text-sm text-description">{r.intro}</p>
    {view.settings.api_compat && <Callout>{r.projectWide}</Callout>}
    <div className="flex flex-wrap items-center gap-2">
      <Segmented size="sm" aria-label={t.tabs.routes} value={tab} onChange={setTab} options={[
        { value: 'list', label: <>{r.views.list} <TabCount>{routes.length}</TabCount></> },
        { value: 'observed', label: <>{r.views.observed} <TabCount>{pending ?? '—'}</TabCount></> },
      ]} />
      {writable && <Button type="button" size="sm" variant="primary" className="ml-auto" disabled={full} onClick={() => setEditing({ route: blankRoute() })}><Plus />{r.add}</Button>}
    </div>
    {full && writable && <p className="font-desc text-xs text-description">{r.limit}</p>}

    {tab === 'list' && (routes.length === 0
      ? <p className="font-desc text-sm text-description">{r.empty}</p>
      : <ul className="divide-y divide-border-light border-t border-border-light" data-testid="waf-api-routes">{routes.map((route) => <li key={route.id} className="flex items-start gap-3 py-3">
        <Switch className="mt-0.5 shrink-0" checked={route.enabled} disabled={!writable || save.isPending} aria-label={r.enable(route.path)}
          onCheckedChange={(enabled) => save.mutate({ change: { toggle: route.id!, enabled }, done: r.saved })} />
        <div className="flex min-w-0 flex-1 flex-col gap-1.5">
          <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
            <code className={`break-all font-mono text-sm font-medium ${route.enabled ? 'text-title' : 'text-description'}`}>{route.path}</code>
            <span className="font-desc text-xs text-description">{r.match[route.match]}</span>
            {!route.enabled && <Badge tone="outline">{T.extensions.waf.rules.disabled}</Badge>}
          </div>
          <div className="flex flex-wrap items-center gap-1.5">
            {route.methods.map((m) => <Chip key={m} mono>{m}</Chip>)}
            {route.content_types?.map((c) => <Chip key={c} mono>{c}</Chip>)}
            {route.body === 'json' && <Badge>{r.json}</Badge>}
          </div>
          <p className="break-words font-desc text-xs text-description">
            {route.service_id ? service.name(route.service_id) : r.allServices} · {T.extensions.waf.rules.scope[route.scope]}{route.note ? ` · ${route.note}` : ''}
          </p>
        </div>
        {writable && <div className="flex shrink-0 gap-1">
          <Tooltip content={T.extensions.waf.rules.edit}><Button type="button" size="icon-sm" variant="ghost" aria-label={r.edit(route.path)} onClick={() => setEditing({ route })}><Pencil /></Button></Tooltip>
          <Tooltip content={T.extensions.waf.rules.remove}><Button type="button" size="icon-sm" variant="ghost" aria-label={r.remove(route.path)} onClick={() => setRemoving(route)}><Trash2 /></Button></Tooltip>
        </div>}
      </li>)}</ul>)}

    {tab === 'observed' && <Observed query={observed} serviceName={service.name} writable={writable && !full} onMake={(o) => setEditing(routeFromObserved(o))} />}

    {editing && <RouteDialog org={org} project={project} routes={routes} services={service.services} servicesLoaded={service.loaded} editing={editing}
      saving={save.isPending} onClose={() => setEditing(null)}
      onSave={(route) => save.mutate({ change: { save: route }, done: r.saved })} />}
    <ConfirmDialog open={!!removing} onOpenChange={(v) => { if (!v) setRemoving(null) }} title={r.removeTitle} body={removing ? r.removeBody(removing.path) : null}
      confirmLabel={T.extensions.waf.rules.remove} danger loading={save.isPending}
      onConfirm={() => removing && save.mutate({ change: { remove: removing.id! }, done: r.removed })} />
  </div>
}

function Observed({ query, serviceName, writable, onMake }: {
  query: ReturnType<typeof useQuery<Awaited<ReturnType<typeof wafAPI.observedRoutes>>>>
  serviceName: (id: string) => string
  writable: boolean
  onMake: (o: Awaited<ReturnType<typeof wafAPI.observedRoutes>>['items'][number]) => void
}) {
  const t = useT().extensions.waf.traffic.observed, lang = useLang()
  if (query.isPending) return <Skeleton className="h-24 w-full rounded" />
  if (query.isError && !query.data) return <ErrorState error={query.error} onRetry={() => query.refetch()} />
  const items = query.data?.items ?? []
  return <div className="flex flex-col gap-2">
    <p className="font-desc text-xs text-description">{t.intro}</p>
    {items.length === 0 ? <p className="font-desc text-sm text-description">{t.empty}</p>
      : <ul className="divide-y divide-border-light border-t border-border-light" data-testid="waf-observed">{items.map((o) => <li key={`${o.service_id} ${o.environment_id} ${o.method} ${o.route} ${o.content_type}`} className="flex flex-wrap items-center gap-x-3 gap-y-2 py-2.5">
        <div className="min-w-0 flex-1 basis-56">
          <p className="flex flex-wrap items-center gap-x-2 gap-y-1"><span className="font-mono text-sm font-medium text-title">{o.method}</span><code className="break-all font-mono text-sm text-title">{o.route}</code></p>
          <p className="break-words font-desc text-xs text-description"><span className="font-mono">{o.content_type || t.noType}</span> · {serviceName(o.service_id)} · {t.counts(o.events, o.requests)} · {relTime(lang, o.last)}</p>
        </div>
        {o.covered ? <Badge tone="ok"><Check />{t.covered}</Badge>
          : writable && canMakeRoute(o) && <Button type="button" size="sm" onClick={() => onMake(o)}>{t.make}</Button>}
      </li>)}</ul>}
    {query.data?.truncated && <p className="font-desc text-xs text-description">{t.truncated}</p>}
  </div>
}

function RouteDialog({ org, project, routes, services, servicesLoaded, editing, saving, onClose, onSave }: {
  org: string; project: string; routes: WAFAPIRoute[]; services: { id: string; name: string }[]; servicesLoaded: boolean
  editing: Editing; saving: boolean; onClose: () => void; onSave: (r: WAFAPIRoute) => void
}) {
  const T = useT(), t = T.extensions.waf.traffic, e = t.editor
  const [form, setForm] = React.useState(editing.route)
  const [types, setTypes] = React.useState((editing.route.content_types ?? []).join(', '))
  const [show, setShow] = React.useState(false)
  const draft = normalizeRoute({ ...form, content_types: parseContentTypes(types) })
  const errors = routeErrors(draft)
  const valid = Object.keys(errors).length === 0
  const patch = (p: Partial<WAFAPIRoute>) => setForm((f) => ({ ...f, ...p }))
  const id = React.useId()
  const err = (k?: string) => (show && k ? e.errors[k] : undefined)

  return <Dialog open onOpenChange={(v) => { if (!v && !saving) onClose() }}>
    <DialogContent className="sm:max-w-[600px]" title={editing.route.id ? e.titleEdit : e.titleNew}
      footer={<>
        <Button type="button" disabled={saving} onClick={onClose}>{T.common.cancel}</Button>
        <Button type="button" variant="primary" loading={saving} onClick={() => { if (valid) onSave(draft); else setShow(true) }}>{e.save}</Button>
      </>}>
      <div className="flex flex-col gap-4">
        {editing.cut && <Callout tone="warn">{e.cut}</Callout>}
        <div className="grid gap-3 sm:grid-cols-[2fr_1fr]">
          <Field label={e.path} htmlFor={`${id}-path`} hint={e.pathHint} error={err(errors.path)}>
            <Input id={`${id}-path`} className="font-mono" placeholder="/api/events" value={form.path} aria-invalid={(show && !!errors.path) || undefined} onChange={(ev) => patch({ path: ev.target.value })} />
          </Field>
          <Field label={e.matchLabel} htmlFor={`${id}-match`}>
            <NativeSelect id={`${id}-match`} value={form.match} onChange={(ev) => patch({ match: ev.target.value as WAFRouteMatch })}>
              <option value="exact">{t.routes.match.exact}</option><option value="segment">{t.routes.match.segment}</option>
            </NativeSelect>
          </Field>
        </div>
        <fieldset className="min-w-0">
          <legend className="mb-1.5 text-base font-medium text-title">{e.methods}</legend>
          <div className="flex flex-wrap gap-x-4 gap-y-2">{WAF_ROUTE_METHODS.map((m) => <label key={m} className="flex items-center gap-2 font-mono text-sm text-body">
            <Checkbox checked={form.methods.includes(m)} onChange={(ev) => patch({ methods: ev.target.checked ? [...form.methods, m] : form.methods.filter((x) => x !== m) })} />{m}
          </label>)}</div>
          {err(errors.methods) && <p role="alert" className="mt-1 font-desc text-xs text-danger-fg">{err(errors.methods)}</p>}
        </fieldset>
        <Field label={e.contentTypes} htmlFor={`${id}-types`} hint={e.contentTypesHint} error={err(errors.content_types)}>
          <Input id={`${id}-types`} className="font-mono" placeholder="application/json" value={types} aria-invalid={(show && !!errors.content_types) || undefined} onChange={(ev) => setTypes(ev.target.value)} />
        </Field>
        <SwitchRow id={`${id}-json`} label={e.json} hint={e.jsonHint} checked={form.body === 'json'} onChange={(on) => patch({ body: on ? 'json' : '' })} />
        <div className="grid gap-3 sm:grid-cols-2">
          <Field label={e.scope} htmlFor={`${id}-scope`}>
            <NativeSelect id={`${id}-scope`} value={form.scope} onChange={(ev) => patch({ scope: ev.target.value as WAFRouteScope })}>
              {(['all', 'production', 'previews'] as const).map((s) => <option key={s} value={s}>{T.extensions.waf.rules.scope[s]}</option>)}
            </NativeSelect>
          </Field>
          <Field label={e.service} htmlFor={`${id}-service`}>
            <NativeSelect id={`${id}-service`} value={form.service_id ?? ''} onChange={(ev) => patch({ service_id: ev.target.value })}>
              <option value="">{t.routes.allServices}</option>
              {services.map((s) => <option key={s.id} value={s.id}>{s.name}</option>)}
              {servicesLoaded && form.service_id && !services.some((s) => s.id === form.service_id) && <option value={form.service_id}>{e.deletedService}</option>}
            </NativeSelect>
          </Field>
        </div>
        <Field label={e.note} htmlFor={`${id}-note`} error={err(errors.note)}>
          <Input id={`${id}-note`} value={form.note ?? ''} onChange={(ev) => patch({ note: ev.target.value })} />
        </Field>
        <TryIt org={org} project={project} routes={routes} draft={draft} valid={valid} />
      </div>
    </DialogContent>
  </Dialog>
}

/** Asks the panel what a request would get with the routes as filled in. */
function TryIt({ org, project, routes, draft, valid }: { org: string; project: string; routes: WAFAPIRoute[]; draft: WAFAPIRoute; valid: boolean }) {
  const T = useT(), t = T.extensions.waf.traffic, p = t.tryIt
  const id = React.useId()
  const [method, setMethod] = React.useState<string>()
  const [path, setPath] = React.useState<string>()
  const [type, setType] = React.useState<string>()
  const [kind, setKind] = React.useState<'production' | 'previews'>()
  // Untouched fields follow the route.
  const input = {
    method: method ?? draft.methods[0] ?? 'POST', path: path ?? draft.path, content_type: type ?? draft.content_types?.[0] ?? '',
    kind: kind ?? (draft.scope === 'previews' ? 'previews' as const : 'production' as const), service_id: draft.service_id ?? '',
  }
  const draftID = draft.id || 'draft'
  const body: WAFPreviewInput = { ...input, api_routes: [...routes.filter((r) => r.id !== draft.id), { ...draft, id: draftID, enabled: true }] }
  const asked = JSON.stringify(body)
  const check = useMutation({ mutationFn: async () => ({ asked, result: await wafAPI.previewRoute(org, project, body) }), onError: (e) => toastError(T, e) })
  const result = check.data?.asked === asked ? check.data.result : undefined

  return <section className="flex flex-col gap-3 rounded-lg border border-border-light p-3" aria-label={p.title}>
    <div><p className="text-base font-medium text-title">{p.title}</p><p className="font-desc text-xs text-description">{p.hint}</p></div>
    <div className="grid gap-3 sm:grid-cols-2">
      <Field label={p.method} htmlFor={`${id}-m`}>
        <NativeSelect id={`${id}-m`} value={input.method} onChange={(e) => setMethod(e.target.value)}>{WAF_ROUTE_METHODS.map((m) => <option key={m} value={m}>{m}</option>)}</NativeSelect>
      </Field>
      <Field label={p.env} htmlFor={`${id}-k`}>
        <NativeSelect id={`${id}-k`} value={input.kind} onChange={(e) => setKind(e.target.value as 'production' | 'previews')}>
          <option value="production">{T.extensions.waf.project.production}</option><option value="previews">{T.extensions.waf.project.previews}</option>
        </NativeSelect>
      </Field>
      <Field label={p.path} htmlFor={`${id}-p`}><Input id={`${id}-p`} className="font-mono" value={input.path} onChange={(e) => setPath(e.target.value)} /></Field>
      <Field label={p.contentType} htmlFor={`${id}-c`}><Input id={`${id}-c`} className="font-mono" value={input.content_type} onChange={(e) => setType(e.target.value)} /></Field>
    </div>
    <Button type="button" size="sm" className="self-start" disabled={!valid || !input.path.startsWith('/')} loading={check.isPending} onClick={() => check.mutate()}>{p.run}</Button>
    {result && <PreviewResult result={result} routes={routes} draftID={draftID} off={!draft.enabled} />}
  </section>
}

function PreviewResult({ result, routes, draftID, off }: { result: WAFAPIRoutePreview; routes: WAFAPIRoute[]; draftID: string; off: boolean }) {
  const p = useT().extensions.waf.traffic.tryIt
  const ok = result.method_allowed && result.type_allowed
  const by = result.by === draftID ? p.by.this : result.by === 'default' ? p.by.default : result.by === 'api_compat' ? p.by.api_compat
    : p.by.other(routes.find((r) => r.id === result.by)?.path ?? result.by ?? '')
  // The answer lands below the button, at the foot of a scrolling dialog.
  return <div ref={(el) => el?.scrollIntoView({ block: 'nearest' })} className="flex flex-col gap-1" role="status" data-testid="waf-route-preview">
    <p className={`flex items-center gap-1.5 text-sm font-medium ${ok ? 'text-success-fg' : 'text-danger-fg'}`}>
      {ok ? <Check className="size-4" /> : <X className="size-4" />}{ok ? p.allowed : p.refused}
    </p>
    <p className="font-desc text-xs text-body">
      {ok ? `${by}${result.as_json ? ` ${p.asJson}` : ''}` : [!result.method_allowed && p.refusedMethod, !result.type_allowed && p.refusedType].filter(Boolean).join(' ')}
    </p>
    <p className="font-desc text-xs text-description">{p.still}{off ? ` ${p.off}` : ''}</p>
  </div>
}
