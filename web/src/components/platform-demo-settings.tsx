import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Clock, ShieldCheck, Sparkles, Trash2 } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { fmtDateTime, useLang, useT } from '@/i18n'
import { useDemoText } from '@/i18n/demo'
import { toastError } from '@/components/toast-error'
import { CopyButton, ErrorState, Mono } from '@/components/common'
import { ConfirmDialog } from '@/components/confirm'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { SEC_BODY, SEC_FOOT, SEC_HEAD } from '@/components/project-settings'
import { Badge, StatusPill } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardFooter, CardHeader } from '@/components/ui/card'
import { Field, Input } from '@/components/ui/input'
import { Callout, toast } from '@/components/ui/feedback'
import { Switch } from '@/components/ui/menu'

const PRESET_HOURS = [3, 4, 5] as const

export function PlatformDemoSettingsSection() {
  const t = useT()
  const d = useDemoText()
  const lang = useLang()
  const qc = useQueryClient()
  const query = useQuery(q.platformDemo())
  const [hours, setHours] = React.useState('4')
  const [confirmClean, setConfirmClean] = React.useState(false)

  React.useEffect(() => {
    if (query.data?.ttl_seconds) {
      setHours(String(Math.max(1, Math.round(query.data.ttl_seconds / 3600))))
    }
  }, [query.data?.ttl_seconds])

  const init = useMutation({
    mutationFn: api.initPlatformDemo,
    onSuccess: (st) => {
      qc.setQueryData(qk.platformDemo, st)
      void qc.invalidateQueries({ queryKey: qk.me })
      toast(d.initDone)
    },
    onError: (e) => toastError(t, e),
  })

  const orgsQ = useQuery({ ...q.platformOrgs(), enabled: query.data?.enabled === true })
  const exempt = useMutation({
    mutationFn: ({ id, on }: { id: string; on: boolean }) => api.setOrgDemoSandboxExemption(id, on),
    onSuccess: (_r, { on }) => {
      void qc.invalidateQueries({ queryKey: qk.platformOrgs })
      toast(d.exemptSaved(on))
    },
    onError: (e) => toastError(t, e),
  })

  const parsedHours = Number.parseInt(hours, 10)
  const validHours = Number.isInteger(parsedHours) && parsedHours >= 1 && parsedHours <= 24
  const currentHours = query.data ? Math.round(query.data.ttl_seconds / 3600) : 4
  const ttlDirty = validHours && parsedHours !== currentHours

  const saveTTL = useMutation({
    mutationFn: (h: number) => api.updatePlatformDemo(h * 3600),
    onSuccess: (st) => {
      qc.setQueryData(qk.platformDemo, st)
      void qc.invalidateQueries({ queryKey: qk.me })
      toast(d.ttlSaved(Math.round(st.ttl_seconds / 3600)))
    },
    onError: (e) => toastError(t, e),
  })

  const cleanup = useMutation({
    mutationFn: api.cleanupPlatformDemo,
    onSuccess: (rep) => {
      setConfirmClean(false)
      void qc.invalidateQueries({ queryKey: qk.platformDemo })
      if (query.data?.org_id) {
        void qc.invalidateQueries({ queryKey: qk.projects(query.data.org_id) })
      }
      toast(d.cleanupDone(rep.projects_deleted, rep.services_deleted))
    },
    onError: (e) => {
      setConfirmClean(false)
      toastError(t, e)
    },
  })

  if (query.isPending) return <SettingsSkeleton />
  if (query.isError) return <ErrorState error={query.error} onRetry={() => void query.refetch()} />

  const st = query.data
  if (!st.enabled) {
    return (
      <Card>
        <CardHeader className={SEC_HEAD} title={d.disabledTitle} description={d.disabledBody} />
        <CardBody className={SEC_BODY}>
          <div className="flex items-center gap-2 rounded-md border border-border-light bg-surface-medium px-3 py-2">
            <Mono className="flex-1 text-sm">{d.disabledCmd}</Mono>
            <CopyButton value={d.disabledCmd} />
          </div>
        </CardBody>
      </Card>
    )
  }

  return (
    <div className="flex flex-col gap-6">
      <Card>
        <CardHeader
          className={SEC_HEAD}
          title={
            <span className="inline-flex items-center gap-2">
              <Sparkles aria-hidden className="size-4 text-title" />
              {d.workspaceTitle}
              <StatusPill tone="live">{d.statusActive}</StatusPill>
            </span>
          }
          description={d.workspaceHint}
        />
        <CardBody className={SEC_BODY}>
          {!st.initialized ? (
            <Callout>{d.notInitialized}</Callout>
          ) : (
            <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-3">
              <div className="rounded-md border border-border-light bg-surface-medium p-3">
                <div className="font-desc text-xs text-description">{d.orgLabel}</div>
                <div className="mt-1 truncate text-base font-medium text-title">{st.org_name}</div>
                <Mono className="mt-0.5 text-xs text-description">{st.org_slug}</Mono>
              </div>
              <div className="rounded-md border border-border-light bg-surface-medium p-3">
                <div className="font-desc text-xs text-description">{d.userLabel}</div>
                <div className="mt-1 truncate font-mono text-sm text-title">{st.user_email}</div>
                <Badge className="mt-1.5">eng</Badge>
              </div>
              <div className="rounded-md border border-border-light bg-surface-medium p-3">
                <div className="flex items-center justify-between font-desc text-xs text-description">
                  <span className="inline-flex items-center gap-1"><ShieldCheck aria-hidden className="size-3.5" />{d.protectedCount}</span>
                  <span className="font-mono text-sm font-medium text-title tabular-nums">{st.protected_projects}</span>
                </div>
                <div className="mt-1.5 flex items-center justify-between font-desc text-xs text-description">
                  <span>{d.tempProjectsCount}</span>
                  <span className="font-mono text-sm font-medium text-title tabular-nums">{st.temporary_projects}</span>
                </div>
                <div className="mt-1.5 flex items-center justify-between font-desc text-xs text-description">
                  <span>{d.tempServicesCount}</span>
                  <span className="font-mono text-sm font-medium text-title tabular-nums">{st.temporary_services}</span>
                </div>
              </div>
            </div>
          )}
          {st.last_sweep && (
            <p className="mt-4 font-desc text-xs text-description">
              {d.lastSweepLabel}: {fmtDateTime(lang, st.last_sweep.ran_at)} · {d.lastSweepSummary(st.last_sweep.projects_deleted, st.last_sweep.services_deleted)}
            </p>
          )}
        </CardBody>
        {!st.initialized && (
          <CardFooter className={SEC_FOOT}>
            <span />
            <Button variant="primary" size="sm" loading={init.isPending} onClick={() => init.mutate()}>
              {d.initButton}
            </Button>
          </CardFooter>
        )}
      </Card>

      <form
        onSubmit={(e) => {
          e.preventDefault()
          if (validHours) saveTTL.mutate(parsedHours)
        }}
      >
        <Card>
          <CardHeader
            className={SEC_HEAD}
            title={
              <span className="inline-flex items-center gap-2">
                <Clock aria-hidden className="size-4 text-description" />
                {d.ttlTitle}
              </span>
            }
            description={d.ttlHint}
          />
          <CardBody className={SEC_BODY}>
            <div className="flex flex-wrap items-end gap-3">
              <Field label={d.ttlHoursLabel} htmlFor="demo-ttl-hours" className="w-48">
                <Input
                  id="demo-ttl-hours"
                  type="number"
                  min={1}
                  max={24}
                  value={hours}
                  onChange={(e) => setHours(e.target.value)}
                />
              </Field>
              <div className="flex gap-1.5 pb-0.5">
                {PRESET_HOURS.map((h) => (
                  <Button
                    key={h}
                    type="button"
                    size="sm"
                    variant={parsedHours === h ? 'primary' : 'outline'}
                    onClick={() => setHours(String(h))}
                  >
                    {h}h
                  </Button>
                ))}
              </div>
            </div>
          </CardBody>
          <CardFooter className={SEC_FOOT}>
            <span className="font-desc text-xs text-description">
              {currentHours}h
            </span>
            <Button type="submit" size="sm" variant="primary" disabled={!ttlDirty} loading={saveTTL.isPending}>
              {t.common.save}
            </Button>
          </CardFooter>
        </Card>
      </form>

      <Card>
        <CardHeader className={SEC_HEAD} title={d.exemptTitle} description={d.exemptHint} />
        <CardBody className={SEC_BODY}>
          {orgsQ.isError ? (
            <ErrorState error={orgsQ.error} onRetry={() => void orgsQ.refetch()} />
          ) : (
            <ul className="divide-y divide-border-light">
              {(orgsQ.data?.items ?? []).filter((o) => o.id !== st.org_id).map((o) => (
                <li key={o.id} className="flex items-center justify-between gap-4 py-2.5 first:pt-0 last:pb-0">
                  <span className="min-w-0">
                    <span className="block truncate text-base font-medium text-title">{o.name}</span>
                    <Mono className="text-xs text-description">{o.slug}</Mono>
                  </span>
                  <Switch
                    aria-label={`${d.exemptTitle}: ${o.name}`}
                    checked={o.demo_sandbox_exempt === true}
                    disabled={exempt.isPending}
                    onCheckedChange={(on) => exempt.mutate({ id: o.id, on })}
                  />
                </li>
              ))}
            </ul>
          )}
        </CardBody>
      </Card>

      <Card>
        <CardHeader className={SEC_HEAD} title={d.cleanupTitle} description={d.cleanupHint} />
        <CardFooter className={SEC_FOOT}>
          <span className="font-desc text-xs text-description">
            {d.tempProjectsCount}: {st.temporary_projects} · {d.tempServicesCount}: {st.temporary_services}
          </span>
          <Button
            variant="danger"
            size="sm"
            disabled={!st.initialized}
            loading={cleanup.isPending}
            onClick={() => setConfirmClean(true)}
          >
            <Trash2 aria-hidden />
            {d.cleanupButton}
          </Button>
        </CardFooter>
      </Card>

      <ConfirmDialog
        open={confirmClean}
        onOpenChange={setConfirmClean}
        danger
        title={d.cleanupConfirmTitle}
        body={d.cleanupConfirmBody}
        confirmLabel={d.cleanupConfirmLabel}
        loading={cleanup.isPending}
        onConfirm={() => cleanup.mutate()}
      />
    </div>
  )
}
