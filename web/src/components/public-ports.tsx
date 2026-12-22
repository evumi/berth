import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Network, Plus, Trash2 } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { PublicPortInput, PublicPortMode, PublicPortProtocol, PublicPortView, Service } from '@/lib/types'
import { useT } from '@/i18n'
import { toastError } from '@/components/toast-error'
import { CopyButton, ErrorState } from '@/components/common'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardFooter, CardHeader } from '@/components/ui/card'
import { Field, Input, NativeSelect } from '@/components/ui/input'
import { Callout, EmptyState, Skeleton, toast } from '@/components/ui/feedback'
import { Switch } from '@/components/ui/menu'
import { SEC_BODY, SEC_FOOT, SEC_HEAD } from '@/components/project-settings'

interface DraftPort {
  key: string
  id?: string
  container_port: string
  protocol: PublicPortProtocol
  mode: PublicPortMode
  host_port: string
  allow_cidrs: string
  proxy_protocol: boolean
  listener_node_id: string
  rate_limit_pps: string
}

function toDraft(p: PublicPortView, idx: number): DraftPort {
  return {
    key: p.id || `p_${idx}`,
    id: p.id,
    container_port: String(p.container_port),
    protocol: p.protocol,
    mode: p.mode,
    host_port: String(p.requested_port || 0),
    allow_cidrs: (p.allow_cidrs ?? []).join(', '),
    proxy_protocol: !!p.proxy_protocol,
    listener_node_id: p.listener_node_id ?? '',
    rate_limit_pps: String(p.rate_limit_pps || 0),
  }
}

function parseDrafts(drafts: DraftPort[]): PublicPortInput[] {
  return drafts.map((d) => ({
    ...(d.id ? { id: d.id } : {}),
    container_port: Number(d.container_port) || 0,
    protocol: d.protocol,
    mode: d.protocol === 'udp' ? 'direct' : d.mode,
    host_port: Number(d.host_port) || 0,
    allow_cidrs: d.allow_cidrs
      .split(',')
      .map((s) => s.trim())
      .filter(Boolean),
    proxy_protocol: d.protocol === 'tcp' && d.mode === 'forwarded' ? d.proxy_protocol : false,
    ...(d.mode === 'forwarded' && d.listener_node_id ? { listener_node_id: d.listener_node_id } : {}),
    ...(d.protocol === 'udp' && Number(d.rate_limit_pps) > 0 ? { rate_limit_pps: Number(d.rate_limit_pps) } : {}),
  }))
}

export function PublicPortsCard({ org, svc, production, canWrite }: { org: string; svc: Service; production: boolean; canWrite: boolean }) {
  const t = useT()
  const pp = t.publicPorts
  const qc = useQueryClient()
  const query = useQuery({ ...q.publicPorts(org, svc.id), enabled: production })
  const [drafts, setDrafts] = React.useState<DraftPort[]>([])
  const [dirty, setDirty] = React.useState(false)

  React.useEffect(() => {
    if (query.data && !dirty) {
      setDrafts(query.data.ports.map(toDraft))
    }
  }, [query.data, dirty])

  const save = useMutation({
    mutationFn: () => api.putPublicPorts(org, svc.id, parseDrafts(drafts)),
    onSuccess: (res) => {
      qc.setQueryData(qk.publicPorts(org, svc.id), res)
      void qc.invalidateQueries({ queryKey: qk.quota(org) })
      setDrafts(res.ports.map(toDraft))
      setDirty(false)
      toast(res.redeploy_queued ? pp.savedRedeploy : pp.saved)
    },
    onError: (e) => toastError(t, e),
  })

  if (!production) {
    return (
      <Card>
        <CardHeader className="pt-5" icon={<Network />} title={pp.title} description={pp.subtitle} />
        <CardBody className="pb-5">
          <Callout>{pp.previewOnly}</Callout>
        </CardBody>
      </Card>
    )
  }

  if (query.isPending) {
    return (
      <Card>
        <CardHeader className="pt-5" icon={<Network />} title={pp.title} description={pp.subtitle} />
        <CardBody className="space-y-3 pb-5">
          <Skeleton className="h-5 w-72 max-w-full" />
          <Skeleton className="h-5 w-56" />
        </CardBody>
      </Card>
    )
  }

  if (query.isError) {
    return (
      <Card>
        <CardHeader className="pt-5" icon={<Network />} title={pp.title} description={pp.subtitle} />
        <CardBody className="pb-5">
          <ErrorState error={query.error} onRetry={() => query.refetch()} />
        </CardBody>
      </Card>
    )
  }

  const data = query.data
  if (!data.available) {
    return (
      <Card>
        <CardHeader className="pt-5" icon={<Network />} title={pp.title} description={pp.subtitle} />
        <CardBody className="pb-5">
          <Callout>{data.unavailable_reason}</Callout>
        </CardBody>
      </Card>
    )
  }

  const addDraft = () => {
    const defaultMode: PublicPortMode = data.listener_nodes.length > 0 ? 'forwarded' : 'direct'
    setDrafts((prev) => [
      ...prev,
      {
        key: `new_${Date.now()}_${prev.length}`,
        container_port: String(svc.port || 25565),
        protocol: 'tcp',
        mode: defaultMode,
        host_port: '0',
        allow_cidrs: '',
        proxy_protocol: false,
        listener_node_id: '',
        rate_limit_pps: '0',
      },
    ])
    setDirty(true)
  }

  const updateDraft = (key: string, patch: Partial<DraftPort>) => {
    setDrafts((prev) =>
      prev.map((d) => {
        if (d.key !== key) return d
        const next = { ...d, ...patch }
        if (next.protocol === 'udp') {
          next.mode = 'direct'
          next.proxy_protocol = false
        }
        if (next.mode === 'direct') {
          next.proxy_protocol = false
        }
        return next
      }),
    )
    setDirty(true)
  }

  const removeDraft = (key: string) => {
    setDrafts((prev) => prev.filter((d) => d.key !== key))
    setDirty(true)
  }

  const hasDirect = drafts.some((d) => d.mode === 'direct' || d.protocol === 'udp')
  const hasOpenToAll = drafts.some((d) => {
    const tokens = d.allow_cidrs
      .split(/[\s,]+/)
      .map((s) => s.trim())
      .filter(Boolean)
    return tokens.length === 0 || tokens.some((tok) => tok === '0.0.0.0/0' || tok === '::/0')
  })

  return (
    <Card>
      <CardHeader
        className="pt-5"
        icon={<Network />}
        title={pp.title}
        description={pp.subtitle}
        actions={
          canWrite ? (
            <Button type="button" size="sm" variant="secondary" disabled={drafts.length >= data.max_per_service} onClick={addDraft}>
              <Plus className="size-3.5" />
              {pp.addPort}
            </Button>
          ) : undefined
        }
      />
      <CardBody className="flex flex-col gap-4 pb-5">
        <div className="flex flex-wrap items-center justify-between gap-2 font-desc text-xs text-description">
          <span>{pp.quota(data.org_used, data.org_limit)}</span>
          <span>{pp.hostPortHint(data.auto_min, data.auto_max, data.allowed_custom_public_ports)}</span>
        </div>

        {data.ports.length > 0 && (
          <ul className="divide-y divide-border-light rounded-lg bg-fill-weak">
            {data.ports.map((p) => (
              <li key={p.id} className="flex flex-wrap items-center justify-between gap-3 px-4 py-3">
                <div className="min-w-0 flex-1 space-y-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="font-mono text-sm font-medium text-title">
                      {p.protocol.toUpperCase()} :{p.host_port || '?'} → :{p.container_port}
                    </span>
                    <Badge tone={p.state === 'serving' || p.state === 'active' ? 'ok' : p.state === 'withheld' || p.state === 'offline' ? 'danger' : 'warn'}>
                      {p.state}
                    </Badge>
                    <Badge tone="neutral">{p.mode}</Badge>
                    {p.proxy_protocol && <Badge tone="accent">PROXY v2</Badge>}
                    {p.open_to_all && <Badge tone="warn">{pp.openToAllBadge}</Badge>}
                  </div>
                  <div className="flex flex-wrap items-center gap-3 font-mono text-xs text-description">
                    {p.address && (
                      <span className="inline-flex items-center gap-1">
                        <span>{p.address}</span>
                        <CopyButton value={p.address} label={pp.copyAddr} />
                      </span>
                    )}
                    {p.dns_address && (
                      <span className="inline-flex items-center gap-1">
                        <span>{p.dns_address}</span>
                        <CopyButton value={p.dns_address} label={pp.copyDns} />
                      </span>
                    )}
                  </div>
                  {p.allowlist_enforced === false && p.allowlist_error && (
                    <p className="font-desc text-xs text-danger-fg">{p.allowlist_error}</p>
                  )}
                </div>
              </li>
            ))}
          </ul>
        )}

        {data.closing_ports.length > 0 && (
          <Callout tone="warn">
            {pp.closingPorts(data.closing_ports.map((c) => `${c.host_port}/${c.protocol}`).join(', '))}
          </Callout>
        )}

        {drafts.length === 0 ? (
          <EmptyState icon={Network} title={pp.emptyTitle} body={pp.emptyBody} className="py-6" />
        ) : (
          <div className="flex flex-col gap-3">
            {drafts.map((d) => (
              <div key={d.key} className="rounded-lg bg-fill-weak p-4">
                <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
                  <Field label={pp.containerPort}>
                    <Input
                      type="number"
                      min={1}
                      max={65535}
                      disabled={!canWrite}
                      value={d.container_port}
                      onChange={(e) => updateDraft(d.key, { container_port: e.target.value })}
                    />
                  </Field>
                  <Field label={pp.protocol}>
                    <NativeSelect
                      disabled={!canWrite}
                      value={d.protocol}
                      onChange={(e) => updateDraft(d.key, { protocol: e.target.value as PublicPortProtocol })}
                    >
                      <option value="tcp">TCP</option>
                      <option value="udp">UDP</option>
                    </NativeSelect>
                  </Field>
                  <Field label={pp.mode}>
                    <NativeSelect
                      disabled={!canWrite || d.protocol === 'udp'}
                      value={d.protocol === 'udp' ? 'direct' : d.mode}
                      onChange={(e) => updateDraft(d.key, { mode: e.target.value as PublicPortMode })}
                    >
                      {d.protocol === 'tcp' && <option value="forwarded">{pp.modeForwarded}</option>}
                      <option value="direct">{pp.modeDirect}</option>
                    </NativeSelect>
                  </Field>
                  <Field label={pp.hostPort}>
                    <Input
                      type="number"
                      min={0}
                      max={65535}
                      disabled={!canWrite}
                      value={d.host_port}
                      onChange={(e) => updateDraft(d.key, { host_port: e.target.value })}
                    />
                  </Field>
                </div>

                <div className="mt-3 grid gap-3 sm:grid-cols-2">
                  <Field label={pp.allowCidrs}>
                    <Input
                      disabled={!canWrite}
                      placeholder={pp.allowCidrsPlaceholder}
                      value={d.allow_cidrs}
                      onChange={(e) => updateDraft(d.key, { allow_cidrs: e.target.value })}
                    />
                  </Field>
                  {d.protocol === 'tcp' && d.mode === 'forwarded' && data.listener_nodes.length > 0 && (
                    <Field label={pp.listenerNode}>
                      <NativeSelect
                        disabled={!canWrite}
                        value={d.listener_node_id}
                        onChange={(e) => updateDraft(d.key, { listener_node_id: e.target.value })}
                      >
                        <option value="">{pp.listenerNodeAuto}</option>
                        {data.listener_nodes.map((n) => (
                          <option key={n.node_id} value={n.node_id}>
                            {n.name}{n.region ? ` (${n.region})` : ''}{n.host ? ` · ${n.host}` : ''}
                          </option>
                        ))}
                      </NativeSelect>
                    </Field>
                  )}
                  {d.protocol === 'udp' && (
                    <Field label={pp.udpRateLimit}>
                      <Input
                        type="number"
                        min={0}
                        max={10000}
                        disabled={!canWrite}
                        value={d.rate_limit_pps}
                        onChange={(e) => updateDraft(d.key, { rate_limit_pps: e.target.value })}
                      />
                    </Field>
                  )}
                </div>

                <div className="mt-3 flex flex-wrap items-center justify-between gap-3">
                  {d.protocol === 'tcp' && d.mode === 'forwarded' ? (
                    <label className="flex items-center gap-2 font-desc text-xs text-body">
                      <Switch
                        checked={d.proxy_protocol}
                        disabled={!canWrite}
                        onCheckedChange={(v) => updateDraft(d.key, { proxy_protocol: v })}
                        aria-label={pp.proxyProtocol}
                      />
                      <span>{pp.proxyProtocol}</span>
                    </label>
                  ) : (
                    <span />
                  )}
                  {canWrite && (
                    <Button type="button" size="sm" variant="danger-ghost" onClick={() => removeDraft(d.key)}>
                      <Trash2 className="size-3.5" />
                      {pp.remove}
                    </Button>
                  )}
                </div>
              </div>
            ))}
          </div>
        )}

        {data.ports.length > 0 && <p className="font-desc text-xs text-description">{pp.stateHint}</p>}
        {drafts.length > 0 && hasOpenToAll && (
          <Callout tone="warn" title={pp.openWarningTitle}>
            {pp.openWarningBody}
          </Callout>
        )}
        {drafts.length > 0 && hasDirect && (
          <Callout tone="warn" title={pp.directWarningTitle}>
            {pp.directWarningBody}
          </Callout>
        )}
        {drafts.length > 0 && (
          <Callout tone="info">
            {pp.firewallNote}
          </Callout>
        )}
      </CardBody>
      {canWrite && (
        <CardFooter className={SEC_FOOT}>
          <span className="font-desc text-xs text-description">{pp.quota(data.org_used, data.org_limit)}</span>
          <div className="flex shrink-0 gap-2">
            <Button
              type="button"
              size="sm"
              variant="ghost"
              disabled={!dirty}
              onClick={() => {
                setDrafts(data.ports.map(toDraft))
                setDirty(false)
              }}
            >
              {t.common.cancel}
            </Button>
            <Button type="button" size="sm" variant="primary" disabled={!dirty} loading={save.isPending} onClick={() => save.mutate()}>
              {pp.save}
            </Button>
          </div>
        </CardFooter>
      )}
    </Card>
  )
}

export function PlatformPublicPortsSection() {
  const t = useT()
  const pp = t.publicPorts
  const qc = useQueryClient()
  const query = useQuery(q.platformPublicPorts())
  const [custom, setCustom] = React.useState('')
  const [udpRate, setUdpRate] = React.useState('0')
  const [dirty, setDirty] = React.useState(false)

  React.useEffect(() => {
    if (query.data && !dirty) {
      setCustom(query.data.allowed_custom_public_ports)
      setUdpRate(String(query.data.default_udp_rate_limit_pps || 0))
    }
  }, [query.data, dirty])

  const save = useMutation({
    mutationFn: () =>
      api.putPlatformPublicPorts({
        allowed_custom_public_ports: custom.trim(),
        default_udp_rate_limit_pps: Number(udpRate) || 0,
      }),
    onSuccess: (res) => {
      qc.setQueryData(qk.platformPublicPorts, res)
      setCustom(res.allowed_custom_public_ports)
      setUdpRate(String(res.default_udp_rate_limit_pps || 0))
      setDirty(false)
      toast(pp.platformSaved)
    },
    onError: (e) => toastError(t, e),
  })

  if (query.isPending) {
    return (
      <Card>
        <CardHeader className={SEC_HEAD} description={pp.platformSubtitle} />
        <CardBody className={SEC_BODY}>
          <Skeleton className="h-9 w-full" />
        </CardBody>
      </Card>
    )
  }
  if (query.isError) {
    return <ErrorState error={query.error} onRetry={() => query.refetch()} />
  }
  const data = query.data

  return (
    <Card>
      <CardHeader className={SEC_HEAD} description={pp.platformSubtitle} />
      <CardBody className={SEC_BODY}>
        <Field label={pp.allowedCustomLabel} htmlFor="pp-custom" hint={pp.allowedCustomHint(data.auto_min, data.auto_max)}>
          <Input
            id="pp-custom"
            placeholder="1883,25565,19132"
            value={custom}
            onChange={(e) => {
              setCustom(e.target.value)
              setDirty(true)
            }}
          />
        </Field>
        <Field label={pp.defaultUdpRateLabel} htmlFor="pp-udp-rate" hint={pp.defaultUdpRateHint}>
          <Input
            id="pp-udp-rate"
            type="number"
            min={0}
            max={10000}
            value={udpRate}
            onChange={(e) => {
              setUdpRate(e.target.value)
              setDirty(true)
            }}
          />
        </Field>
        <div className="font-desc text-xs text-description">
          <span className="font-medium text-body">{pp.reservedLabel}: </span>
          <span className="font-mono">&lt;1024, {data.reserved_ports.join(', ')}, 32768–60999</span>
        </div>
      </CardBody>
      <CardFooter className={SEC_FOOT}>
        <span />
        <div className="flex shrink-0 gap-2">
          <Button
            type="button"
            size="sm"
            variant="ghost"
            disabled={!dirty}
            onClick={() => {
              setCustom(data.allowed_custom_public_ports)
              setUdpRate(String(data.default_udp_rate_limit_pps || 0))
              setDirty(false)
            }}
          >
            {t.common.cancel}
          </Button>
          <Button type="button" size="sm" variant="primary" disabled={!dirty} loading={save.isPending} onClick={() => save.mutate()}>
            {t.common.save}
          </Button>
        </div>
      </CardFooter>
    </Card>
  )
}
