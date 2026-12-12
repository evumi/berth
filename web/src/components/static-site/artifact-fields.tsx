import { StaticAnalyticsFields } from './traffic'
import { useQuery } from '@tanstack/react-query'
import { Database, LayoutGrid, Plus, Route, Trash2 } from 'lucide-react'
import { useArtifacts } from '@/i18n/artifacts'
import { useT } from '@/i18n'
import { kinds } from '@/lib/artifacts'
import { q } from '@/lib/queries'
import type { Service, StaticProxyRoute } from '@/lib/types'
import { artifactTags, type ArtifactForm } from '../static-site-fields'
import { SettingsCard } from '../settings-card'
import { Button } from '../ui/button'
import { Field, Input, NativeSelect, Textarea } from '../ui/input'
import { Switch } from '../ui/menu'
import { Callout } from '../ui/feedback'
import { ErrorState } from '../common'

export function ArtifactFields({
  org,
  svc,
  value,
  onChange,
  disabled,
}: {
  org: string
  svc: Service
  value: ArtifactForm
  onChange: (v: ArtifactForm) => void
  disabled: boolean
}) {
  const a = useArtifacts()
  const t = useT()
  const { routes } = value
  const services = useQuery(q.services(org, svc.project_id))
  const capabilities = useQuery(q.capabilities(org, svc.project_id))
  const kv = !!capabilities.data?.kv?.enabled
  const targets =
    services.data?.items.filter(
      (s) =>
        s.id !== svc.id &&
        s.project_id === svc.project_id &&
        s.org_id === org &&
        (s.kind ?? 'http') === 'http' &&
        s.source.type !== 'database',
    ) ?? []
  const tags = artifactTags(value.tags)
  const invalid = tags.length > 10 || tags.some((tag) => Array.from(tag).length > 64)
  function update(fields: Partial<ArtifactForm>) {
    onChange({ ...value, ...fields })
  }
  function change(i: number, fields: Partial<StaticProxyRoute>) {
    update({ routes: routes.map((route, index) => (i === index ? { ...route, ...fields } : route)) })
  }
  return (
    <>
      <SettingsCard icon={<LayoutGrid />} title={a.metadata}>
        <div className="grid gap-4 sm:grid-cols-2">
          <Field htmlFor="artifact-kind" label={a.kind}>
            <NativeSelect
              id="artifact-kind"
              aria-label={a.kind}
              disabled={disabled}
              value={value.kind}
              onChange={(e) => update({ kind: e.target.value as ArtifactForm['kind'] })}
            >
              <option value="">{a.auto}</option>
              {kinds.map((k) => (
                <option key={k} value={k}>
                  {a[k]}
                </option>
              ))}
            </NativeSelect>
          </Field>
          <Field htmlFor="artifact-title" label={a.title}>
            <Input
              id="artifact-title"
              disabled={disabled}
              maxLength={120}
              value={value.title}
              placeholder={svc.name}
              onChange={(e) => update({ title: e.target.value })}
            />
          </Field>
          <Field className="sm:col-span-2" htmlFor="artifact-description" label={a.description}>
            <Textarea
              id="artifact-description"
              rows={3}
              disabled={disabled}
              maxLength={500}
              value={value.description}
              onChange={(e) => update({ description: e.target.value })}
            />
          </Field>
          <Field
            className="sm:col-span-2"
            htmlFor="artifact-tags"
            label={a.tags}
            hint={a.tagHint}
            error={invalid ? a.tagHint : undefined}
          >
            <Input
              id="artifact-tags"
              disabled={disabled}
              value={value.tags}
              onChange={(e) => update({ tags: e.target.value })}
              ref={(el) => {
                el?.setCustomValidity(invalid ? a.tagHint : '')
              }}
            />
          </Field>
        </div>
      </SettingsCard>
      <SettingsCard title={t.service.tabs.analytics}>
        <StaticAnalyticsFields
          org={org}
          project={svc.project_id}
          service={svc.id}
          disabled={disabled}
          value={value.autoEvumi}
          onChange={(autoEvumi) => update({ autoEvumi })}
        />
      </SettingsCard>
      <SettingsCard icon={<Route />} title={a.proxy} description={a.proxyHint}>
        {services.error && <ErrorState error={services.error} onRetry={() => void services.refetch()} />}
        {routes.map((route, i) => {
          const duplicate = routes.some((r, index) => i !== index && r.prefix === route.prefix)
          const invalidPrefix =
            duplicate ||
            !/^\/(?:[a-zA-Z0-9_~.-]+\/)+$/.test(route.prefix) ||
            /^\/_berth\//i.test(route.prefix) ||
            /\/\.\.?\//.test(route.prefix)
          const id = 'artifact-proxy-' + i
          return (
            <div
              key={i}
              className="grid min-w-0 items-end gap-3 rounded-lg bg-fill-weak p-3 md:grid-cols-[minmax(0,1fr)_minmax(0,1fr)_auto_auto]"
            >
              <Field
                label={a.prefix}
                htmlFor={id + '-prefix'}
                error={route.prefix && invalidPrefix ? a.proxyInvalid : undefined}
              >
                <Input
                  id={id + '-prefix'}
                  required
                  maxLength={256}
                  placeholder="/api/"
                  disabled={disabled}
                  value={route.prefix}
                  onChange={(e) => change(i, { prefix: e.target.value })}
                  ref={(el) => {
                    el?.setCustomValidity(invalidPrefix ? a.proxyInvalid : '')
                  }}
                />
              </Field>
              <Field label={a.target} htmlFor={id + '-target'}>
                <NativeSelect
                  id={id + '-target'}
                  required
                  disabled={disabled}
                  value={route.service_id}
                  onChange={(e) => change(i, { service_id: e.target.value })}
                >
                  <option value="">{a.target}</option>
                  {targets.map((s) => (
                    <option key={s.id} value={s.id}>
                      {s.name}
                    </option>
                  ))}
                </NativeSelect>
              </Field>
              <label className="flex min-h-10 items-center gap-2 text-sm text-body">
                <Switch
                  disabled={disabled}
                  checked={!!route.strip_prefix}
                  onCheckedChange={(checked) => change(i, { strip_prefix: checked })}
                />
                {a.strip}
              </label>
              <Button
                type="button"
                variant="danger-ghost"
                disabled={disabled}
                size="icon"
                aria-label={t.common.delete}
                onClick={() => update({ routes: routes.filter((_, index) => index !== i) })}
              >
                <Trash2 />
              </Button>
            </div>
          )
        })}
        <Button
          type="button"
          className="self-start"
          variant="outline"
          disabled={disabled || routes.length >= 10 || !targets.length}
          onClick={() =>
            update({ routes: [...routes, { prefix: routes.length ? '' : '/api/', service_id: targets[0]!.id }] })
          }
        >
          <Plus />
          {a.addProxy}
        </Button>
      </SettingsCard>
      <SettingsCard icon={<Database />} title={a.kv} description={a.kvHint}>
        {capabilities.error ? (
          <ErrorState error={capabilities.error} onRetry={() => void capabilities.refetch()} />
        ) : (
          !kv && !capabilities.isPending && <Callout>{a.enableKV}</Callout>
        )}
        <div className="flex items-center justify-between gap-3">
          <code className="min-w-0 text-sm text-subtitle [overflow-wrap:anywhere]">
            /_berth/state/&#123;key&#125;
          </code>
          <Switch
            aria-label={a.kv}
            disabled={disabled || (!kv && !value.state)}
            checked={value.state}
            onCheckedChange={(state) => update({ state, publicWrite: false })}
          />
        </div>
        {value.state && (
          <>
            <label className="flex items-center justify-between gap-3 text-sm text-body">
              {a.publicWrite}
              <Switch
                disabled={disabled || !kv}
                checked={value.publicWrite}
                onCheckedChange={(publicWrite) => update({ publicWrite })}
              />
            </label>
            {value.publicWrite && <Callout tone="warn">{a.publicWarning}</Callout>}
          </>
        )}
      </SettingsCard>
    </>
  )
}
