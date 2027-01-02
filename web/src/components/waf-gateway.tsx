import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Plus, Trash2 } from 'lucide-react'
import { relTime, useLang, useT } from '@/i18n'
import { q as queries } from '@/lib/queries'
import { wafAPI } from '@/lib/waf'
import { WAF_MAX_GATEWAY_KEYS, type WAFGatewayKey } from '@/lib/waf-traffic'
import { CopyButton, ErrorState } from './common'
import { ConfirmDialog } from './confirm'
import { toastError } from './toast-error'
import { visibleEnvs } from './preview'
import { Button } from './ui/button'
import { Skeleton, toast } from './ui/feedback'
import { Field, NativeSelect } from './ui/input'
import { Tooltip } from './ui/menu'

/** Keys a customer's own gateway signs the visitor's address with. */
export function WAFGatewayKeys({ org, project, writable }: { org: string; project: string; writable: boolean }) {
  const T = useT(), t = T.extensions.waf.traffic.gateway, w = T.extensions.waf.project, lang = useLang(), qc = useQueryClient()
  const key = ['waf-gateway-keys', org, project]
  const keys = useQuery({ queryKey: key, queryFn: () => wafAPI.gatewayKeys(org, project) })
  const envs = useQuery(queries.environments(org, project))
  const services = useQuery(queries.services(org, project))
  const live = visibleEnvs(envs.data?.items ?? [])
  const [chosenEnv, setEnv] = React.useState(''), [chosenService, setService] = React.useState('')
  const env = live.find((e) => e.id === chosenEnv) ?? live.find((e) => e.kind === 'production') ?? live[0]
  const service = services.data?.items.find((s) => s.id === chosenService) ?? services.data?.items[0]
  // Values live here only, until the tab is left.
  const [made, setMade] = React.useState<Record<string, string>>({})
  const [removing, setRemoving] = React.useState<WAFGatewayKey | null>(null)
  const refresh = () => void qc.invalidateQueries({ queryKey: key })
  const create = useMutation({ mutationFn: (v: { env: string; service: string }) => wafAPI.createGatewayKey(org, project, v.env, v.service), gcTime: 0, onSuccess: (k) => setMade((m) => ({ ...m, [k.id]: k.key ?? '' })), onError: (e) => toastError(T, e), onSettled: refresh })
  const remove = useMutation({
    mutationFn: (k: WAFGatewayKey) => wafAPI.deleteGatewayKey(org, project, k.id),
    onSuccess: (_, k) => { toast(t.removed); setMade(({ [k.id]: _gone, ...rest }) => rest) },
    onError: (e) => toastError(T, e),
    onSettled: () => { setRemoving(null); refresh() },
  })
  const items = keys.data?.items ?? []
  const full = !!env && !!service && items.filter((k) => k.environment_id === env.id && k.service_id === service.id).length >= WAF_MAX_GATEWAY_KEYS
  const envName = (id: string) => envs.data?.items.find((e) => e.id === id)?.name ?? (envs.data ? w.unknown : id)
  const serviceName = (id: string) => services.data?.items.find((s) => s.id === id)?.name ?? (services.data ? w.unknown : id)

  return <div className="flex flex-col gap-4">
    <p className="font-desc text-sm text-description">{t.explain} <a href="/docs/platform/waf-sources#gateway" target="_blank" rel="noreferrer" className="text-title underline decoration-border underline-offset-2">{t.docs}</a></p>
    {writable && <div className="flex flex-col gap-2">
      <div className="grid items-end gap-3 sm:grid-cols-[1fr_1fr_auto]">
        <Field label={t.environment} htmlFor="waf-gateway-env">
          <NativeSelect id="waf-gateway-env" value={env?.id ?? ''} onChange={(e) => setEnv(e.target.value)}>{live.map((e) => <option key={e.id} value={e.id}>{e.name}</option>)}</NativeSelect>
        </Field>
        <Field label={t.service} htmlFor="waf-gateway-service">
          <NativeSelect id="waf-gateway-service" value={service?.id ?? ''} onChange={(e) => setService(e.target.value)}>{services.data?.items.map((s) => <option key={s.id} value={s.id}>{s.name}</option>)}</NativeSelect>
        </Field>
        <Button type="button" variant="primary" disabled={!env || !service || full || keys.isPending} loading={create.isPending} onClick={() => env && service && create.mutate({ env: env.id, service: service.id })}><Plus />{t.create}</Button>
      </div>
      {full && <p className="font-desc text-xs text-description">{t.full}</p>}
    </div>}
    {keys.isError && !keys.data ? <ErrorState error={keys.error} onRetry={() => keys.refetch()} />
      : keys.isPending ? <Skeleton className="h-10 w-full rounded" />
        : items.length === 0 ? <p className="font-desc text-sm text-description">{t.empty}</p>
          : <ul className="divide-y divide-border-light rounded-lg border border-border-light" data-testid="waf-gateway-keys">{items.map((k) => <li key={k.id} className="flex flex-col gap-1.5 px-3 py-2">
            <div className="flex items-center gap-3 text-sm">
              <div className="min-w-0 flex-1">
                <p className="truncate font-mono text-title">{k.id}</p>
                <p className="break-words font-desc text-xs text-description">{serviceName(k.service_id)} · {envName(k.environment_id)} · {t.at(relTime(lang, k.created_at))}</p>
              </div>
              {writable && <Tooltip content={t.remove}><Button type="button" size="icon-sm" variant="ghost" aria-label={`${t.remove} ${k.id}`} onClick={() => setRemoving(k)}><Trash2 /></Button></Tooltip>}
            </div>
            {made[k.id] && <div className="flex flex-col gap-1.5 pb-1">
              <div className="flex items-center gap-2"><code className="min-w-0 flex-1 truncate rounded bg-surface-strong px-2 py-1 font-mono text-xs text-body">{made[k.id]}</code><CopyButton value={made[k.id]!} /></div>
              <p className="font-desc text-xs text-description">{t.created}</p>
            </div>}
          </li>)}</ul>}
    <ConfirmDialog open={!!removing} onOpenChange={(v) => { if (!v) setRemoving(null) }} title={t.removeTitle} body={t.removeBody} confirmLabel={t.remove} danger loading={remove.isPending}
      onConfirm={() => removing && remove.mutate(removing)} />
  </div>
}
