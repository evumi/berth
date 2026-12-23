import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Globe } from 'lucide-react'
import { api } from '@/lib/api'
import { geoAPI, type GeoView, type ServiceGeoView } from '@/lib/geo'
import { q, qk } from '@/lib/queries'
import type { BerthNode } from '@/lib/types'
import { useGeoText } from '@/i18n/geo'
import { useT } from '@/i18n'
import { cn } from '@/lib/utils'
import { toastError } from './toast-error'
import { can, useOrgRole } from './shell'
import { ErrorState } from './common'
import { SettingsSkeleton } from './settings-skeleton'
import { SEC_BODY, SEC_FOOT, SEC_HEAD, SwitchRow } from './project-settings'
import { SettingsCard } from './settings-card'
import { Card, CardHeader, CardBody, CardFooter } from './ui/card'
import { Button } from './ui/button'
import { Badge } from './ui/badge'
import { Field, Input, NativeSelect } from './ui/input'
import { Callout, toast } from './ui/feedback'

export function PlatformGeoSettings() {
  const query = useQuery({
    queryKey: ['platform-geo'],
    queryFn: geoAPI.platform,
    refetchInterval: 5000,
  })
  if (query.isPending) return <SettingsSkeleton />
  if (query.isError)
    return <ErrorState error={query.error} onRetry={() => query.refetch()} />
  return <GeoForm view={query.data} />
}
function GeoForm({ view }: { view: GeoView }) {
  const t = useGeoText(),
    T = useT(),
    qc = useQueryClient(),
    nodes = useQuery(q.nodes())
  const [draft, setDraft] = React.useState(view.settings),
    previous = React.useRef(view.settings)
  React.useEffect(() => {
    const old = previous.current
    setDraft((current) =>
      JSON.stringify(current) === JSON.stringify(old) ? view.settings : current,
    )
    previous.current = view.settings
  }, [view.settings])
  const save = useMutation({
    mutationFn: () => geoAPI.putPlatform(draft),
    onSuccess: (v) => {
      qc.setQueryData(['platform-geo'], v)
      setDraft(v.settings)
      toast(t.saved)
    },
    onError: (e) => toastError(T, e),
  })
  const countryValid = (r: (typeof draft.rules)[number], i: number) =>
    /^[A-Z]{2}$/.test(r.country) &&
    !['XX', 'ZZ'].includes(r.country) &&
    draft.rules.findIndex((v) => v.country === r.country) === i
  const regionsValid = (r: (typeof draft.rules)[number]) =>
    r.regions.length > 0 &&
    r.regions.length <= 16 &&
    new Set(r.regions).size === r.regions.length &&
    r.regions.every((v) => /^[a-z][a-z0-9-]{0,31}$/.test(v))
  const valid = draft.rules.every((r, i) => countryValid(r, i) && regionsValid(r))
  return (
    <div className="flex flex-col gap-5">
      <form
        onSubmit={(e) => {
          e.preventDefault()
          if (valid) save.mutate()
        }}
      >
        <Card>
          <CardHeader
            className={SEC_HEAD}
            description={t.description}
            actions={
              <Badge tone={view.state === 'active' ? 'ok' : 'neutral'}>
                {t.state[view.state] ?? view.state}
              </Badge>
            }
          />
          <CardBody className={`${SEC_BODY} flex flex-col gap-5`}>
            <SwitchRow
              id="geo-enabled"
              label={t.enable}
              hint={t.lifecycle}
              checked={draft.enabled}
              onChange={(enabled) => setDraft({ ...draft, enabled })}
            />
            <Field label={t.defaultNode} htmlFor="geo-default" hint={t.fallback}>
              <NativeSelect
                id="geo-default"
                value={draft.default_node}
                onChange={(e) =>
                  setDraft({ ...draft, default_node: e.target.value })
                }
              >
                <option value="">{t.automaticControl}</option>
                {nodes.data?.items.map((n) => (
                  <option key={n.id} value={n.id}>
                    {n.name}
                    {n.region ? ` · ${n.region}` : ''}
                  </option>
                ))}
                {draft.default_node &&
                  !nodes.data?.items.some((n) => n.id === draft.default_node) && (
                    <option value={draft.default_node}>{t.deletedNode}</option>
                  )}
              </NativeSelect>
            </Field>
            {!draft.rules.length && (
              <p className="font-desc text-sm text-description">{t.noRules}</p>
            )}
            {draft.rules.map((r, i) => (
              <div key={i} className="grid items-start gap-3 sm:grid-cols-[8rem_1fr_auto]">
                <Field
                  label={t.country}
                  htmlFor={`geo-country-${i}`}
                  error={
                    r.country !== '' && !countryValid(r, i)
                      ? t.invalidCountry
                      : undefined
                  }
                >
                  <Input
                    id={`geo-country-${i}`}
                    maxLength={2}
                    placeholder="US"
                    className="font-mono"
                    value={r.country}
                    onChange={(e) =>
                      setDraft({
                        ...draft,
                        rules: draft.rules.map((v, j) =>
                          i === j
                            ? { ...v, country: e.target.value.toUpperCase() }
                            : v,
                        ),
                      })
                    }
                  />
                </Field>
                <Field
                  label={t.regions}
                  htmlFor={`geo-regions-${i}`}
                  error={
                    r.regions.length > 0 && !regionsValid(r)
                      ? t.invalidRegions
                      : undefined
                  }
                >
                  <Input
                    id={`geo-regions-${i}`}
                    placeholder="us-west, sg"
                    className="font-mono"
                    value={r.regions.join(',')}
                    onChange={(e) =>
                      setDraft({
                        ...draft,
                        rules: draft.rules.map((v, j) =>
                          i === j
                            ? {
                                ...v,
                                regions: e.target.value
                                  .split(',')
                                  .map((s) => s.trim()),
                              }
                            : v,
                        ),
                      })
                    }
                  />
                </Field>
                <Button
                  type="button"
                  variant="danger-ghost"
                  className="sm:mt-[26px]"
                  onClick={() =>
                    setDraft({
                      ...draft,
                      rules: draft.rules.filter((_, j) => j !== i),
                    })
                  }
                >
                  {t.remove}
                </Button>
              </div>
            ))}
            <p className="font-desc text-sm text-description">{t.regionHint}</p>
            <Button
              type="button"
              className="self-start"
              disabled={draft.rules.length >= 250}
              onClick={() =>
                setDraft({
                  ...draft,
                  rules: [...draft.rules, { country: '', regions: [] }],
                })
              }
            >
              {t.add}
            </Button>
            <SwitchRow
              id="geo-city"
              className="border-t border-border-light pt-5"
              label={t.cityEnable}
              hint={t.cityHint}
              checked={draft.city}
              onChange={(city) => setDraft({ ...draft, city })}
            />
            {!valid && <Callout tone="warn">{t.invalid}</Callout>}
            {view.error && <Callout tone="warn">{view.error}</Callout>}
          </CardBody>
          <CardFooter className={cn(SEC_FOOT, 'justify-end')}>
            <Button
              type="submit"
              variant="primary"
              disabled={!valid}
              loading={save.isPending}
            >
              {t.save}
            </Button>
          </CardFooter>
        </Card>
      </form>
      <Card className="border-t border-border-light pt-6">
        <CardHeader
          className={SEC_HEAD}
          title={view.settings.city ? t.cityDatabase : t.database}
          description={view.settings.city ? undefined : view.database_version}
        />
        <CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
          {!view.nodes.length ? (
            <p className="font-desc text-sm text-description">{t.noNodes}</p>
          ) : (
            <ul className="divide-y divide-border-light border-t border-border-light">
              {view.nodes.map((n) => (
                <li key={n.node} className="py-3 last:pb-0">
                  <div className="flex items-center justify-between gap-3">
                    <span className="text-sm font-medium text-title" title={n.node}>
                      {n.name}
                      {n.region ? ` · ${n.region}` : ''}
                    </span>
                    <Badge tone={n.state === 'failed' ? 'warn' : 'neutral'}>
                      {t.state[n.state] ?? n.state}
                    </Badge>
                  </div>
                  {n.bytes > 0 && (
                    <p className="mt-1 font-desc text-sm tabular-nums text-description">
                      {(n.bytes / 1048576).toFixed(1)} MiB · {n.database || n.version}
                    </p>
                  )}
                  {n.city_database && n.city_database !== n.database && (
                    <p className="mt-0.5 font-desc text-sm tabular-nums text-description">
                      {((n.city_bytes ?? 0) / 1048576).toFixed(1)} MiB · {n.city_database}
                    </p>
                  )}
                  {view.settings.city && n.state === 'ready' && !n.city && (
                    <p className="mt-0.5 font-desc text-sm text-description">{t.cityOnly}</p>
                  )}
                  {n.error && <p className="mt-0.5 font-desc text-sm text-danger-fg">{n.error}</p>}
                </li>
              ))}
            </ul>
          )}
          <div className="flex flex-wrap items-center gap-x-3 gap-y-1 font-desc text-sm text-subtitle">
            <a
              href="https://db-ip.com"
              target="_blank"
              rel="noopener noreferrer"
              className="underline decoration-border underline-offset-4 hover:text-title hover:decoration-current"
            >
              {t.source}
            </a>
            <a
              href="https://creativecommons.org/licenses/by/4.0/"
              target="_blank"
              rel="noopener noreferrer"
              className="text-xs text-description underline decoration-border underline-offset-4 hover:text-title hover:decoration-current"
            >
              CC BY 4.0
            </a>
          </div>
        </CardBody>
      </Card>
    </div>
  )
}
export function NodeRegionEditor({ node }: { node: BerthNode }) {
  const t = useGeoText(),
    T = useT(),
    qc = useQueryClient(),
    [value, setValue] = React.useState(node.region ?? '')
  React.useEffect(() => setValue(node.region ?? ''), [node.region])
  const save = useMutation({
    mutationFn: () => api.patchNode(node.id, { region: value }),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.nodes })
      void qc.invalidateQueries({ queryKey: ['platform-geo'] })
      toast(t.saved)
    },
    onError: (e) => toastError(T, e),
  })
  const valid = value === '' || /^[a-z][a-z0-9-]{0,31}$/.test(value)
  return (
    <form
      className="flex flex-col gap-4"
      onSubmit={(e) => {
        e.preventDefault()
        if (valid && value !== (node.region ?? '') && !save.isPending) save.mutate()
      }}
    >
      <Field
        label={t.nodeRegion}
        htmlFor={`region-${node.id}`}
        hint={t.regionExample}
      >
        <Input
          id={`region-${node.id}`}
          value={value}
          maxLength={32}
          onChange={(e) => setValue(e.target.value)}
        />
      </Field>
      <p className="font-desc text-xs text-description">{t.regionManual}</p>
      <div className="flex justify-end border-t border-border-light pt-4">
        <Button
          type="submit"
          variant="primary"
          disabled={!valid || value === (node.region ?? '')}
          loading={save.isPending}
        >
          {t.save}
        </Button>
      </div>
    </form>
  )
}
export function ServiceGeoSettings({
  org,
  service,
}: {
  org: string
  service: string
}) {
  const query = useQuery({
    queryKey: ['service-geo', org, service],
    queryFn: () => geoAPI.service(org, service),
    refetchInterval: 10000,
  })
  if (query.isPending) return <SettingsSkeleton />
  if (query.isError)
    return <ErrorState error={query.error} onRetry={() => query.refetch()} />
  return <ServiceGeoForm org={org} service={service} view={query.data} />
}
function ServiceGeoForm({
  org,
  service,
  view,
}: {
  org: string
  service: string
  view: ServiceGeoView
}) {
  const t = useGeoText(),
    T = useT(),
    qc = useQueryClient(),
    writable = can(useOrgRole(org), 'member')
  const [draft, setDraft] = React.useState(view.settings),
    previous = React.useRef(view.settings)
  React.useEffect(() => {
    const old = previous.current
    setDraft((current) =>
      JSON.stringify(current) === JSON.stringify(old) ? view.settings : current,
    )
    previous.current = view.settings
  }, [view.settings])
  const save = useMutation({
    mutationFn: () => geoAPI.putService(org, service, draft),
    onSuccess: (v) => {
      qc.setQueryData(['service-geo', org, service], v)
      setDraft(v.settings)
      toast(t.saved)
    },
    onError: (e) => toastError(T, e),
  })
  return (
    <form
      onSubmit={(e) => {
        e.preventDefault()
        save.mutate()
      }}
    >
      <SettingsCard
        icon={<Globe />}
        title={t.service}
        description={t.serviceHint}
        footer={
          <>
            <span className="hidden sm:block" />
            <Button
              type="submit"
              variant="primary"
              disabled={!writable}
              loading={save.isPending}
            >
              {t.save}
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-4">
          <div className="divide-y divide-border-light rounded-lg bg-fill-weak [&>*]:px-3.5 [&>*]:py-3">
            <SwitchRow
              id="geo-production"
              label={t.production}
              checked={draft.production}
              disabled={!writable}
              onChange={(production) => setDraft({ ...draft, production })}
            />
            <SwitchRow
              id="geo-previews"
              label={t.previews}
              checked={draft.previews}
              disabled={!writable}
              onChange={(previews) => setDraft({ ...draft, previews })}
            />
          </div>
          {view.platform_state !== 'active' && <Callout>{t.pending}</Callout>}
        </div>
      </SettingsCard>
    </form>
  )
}
