import * as React from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { Moon, Play } from 'lucide-react'
import { useT } from '@/i18n'
import { useScaleToZeroText } from '@/i18n/scale-to-zero'
import { api } from '@/lib/api'
import { qk } from '@/lib/queries'
import type { Service } from '@/lib/types'
import { SEC_BODY, SEC_FOOT, SEC_HEAD, SwitchRow } from '@/components/project-settings'
import { toastError } from '@/components/toast-error'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardFooter, CardHeader } from '@/components/ui/card'
import { Callout, toast } from '@/components/ui/feedback'
import { Field, Input } from '@/components/ui/input'

function isScaleToZeroEligible(svc: Service): boolean {
  if (svc.source.type === 'database' || svc.source.type === 'worker') return false
  if (svc.kind && svc.kind !== 'http') return false
  if (!svc.public || svc.port <= 0) return false
  if (svc.stateful || (svc.volumes?.length ?? 0) > 0 || svc.duckdb != null) return false
  return true
}

export function WakeServiceButton({ org, svc }: { org: string; svc: Service }) {
  const T = useT()
  const t = useScaleToZeroText()
  const qc = useQueryClient()
  const wake = useMutation({
    mutationFn: () => api.wakeService(org, svc.id),
    onSuccess: (res) => {
      qc.setQueryData(qk.service(org, svc.id), res.service)
      void qc.invalidateQueries({ queryKey: ['org', org, 'service', svc.id] })
      void qc.invalidateQueries({ queryKey: qk.services(org, svc.project_id) })
      toast(t.woke)
    },
    onError: (e) => toastError(T, e),
  })
  return (
    <Button type="button" variant="outline" className="bg-surface" loading={wake.isPending} onClick={() => wake.mutate()} data-testid="wake-service-button">
      {!wake.isPending && <Play />}
      {t.wakeNow}
    </Button>
  )
}

export function ScaleToZeroCard({ org, svc, canWrite }: { org: string; svc: Service; canWrite: boolean }) {
  const T = useT()
  const t = useScaleToZeroText()
  const qc = useQueryClient()
  const eligible = isScaleToZeroEligible(svc)

  const [enabled, setEnabled] = React.useState(!!svc.scale_to_zero?.enabled)
  const [idleMinutes, setIdleMinutes] = React.useState(String(svc.scale_to_zero?.idle_minutes || 15))
  const [wakeTimeout, setWakeTimeout] = React.useState(String(svc.scale_to_zero?.wake_timeout_seconds || 60))

  React.useEffect(() => {
    setEnabled(!!svc.scale_to_zero?.enabled)
    setIdleMinutes(String(svc.scale_to_zero?.idle_minutes || 15))
    setWakeTimeout(String(svc.scale_to_zero?.wake_timeout_seconds || 60))
  }, [svc.id, svc.scale_to_zero])

  const parsedIdle = Math.max(5, Math.min(1440, Math.trunc(Number(idleMinutes) || 15)))
  const parsedWake = Math.max(5, Math.min(180, Math.trunc(Number(wakeTimeout) || 60)))
  const dirty =
    enabled !== !!svc.scale_to_zero?.enabled ||
    (enabled &&
      (parsedIdle !== (svc.scale_to_zero?.idle_minutes || 15) ||
        parsedWake !== (svc.scale_to_zero?.wake_timeout_seconds || 60)))

  const save = useMutation({
    mutationFn: () =>
      api.updateService(org, svc.id, {
        scale_to_zero: enabled
          ? { enabled: true, idle_minutes: parsedIdle, wake_timeout_seconds: parsedWake }
          : { enabled: false },
      }),
    onSuccess: (s) => {
      qc.setQueryData(qk.service(org, svc.id), s)
      void qc.invalidateQueries({ queryKey: qk.services(org, svc.project_id) })
      toast(t.saved)
    },
    onError: (e) => toastError(T, e),
  })

  const sleep = useMutation({
    mutationFn: () => api.sleepService(org, svc.id),
    onSuccess: (res) => {
      qc.setQueryData(qk.service(org, svc.id), res.service)
      void qc.invalidateQueries({ queryKey: ['org', org, 'service', svc.id] })
      void qc.invalidateQueries({ queryKey: qk.services(org, svc.project_id) })
      toast(t.slept)
    },
    onError: (e) => toastError(T, e),
  })

  const wake = useMutation({
    mutationFn: () => api.wakeService(org, svc.id),
    onSuccess: (res) => {
      qc.setQueryData(qk.service(org, svc.id), res.service)
      void qc.invalidateQueries({ queryKey: ['org', org, 'service', svc.id] })
      void qc.invalidateQueries({ queryKey: qk.services(org, svc.project_id) })
      toast(t.woke)
    },
    onError: (e) => toastError(T, e),
  })

  const badgeTone = svc.sleeping ? 'warn' : svc.scale_to_zero?.enabled ? 'ok' : 'neutral'
  const badgeText = svc.sleeping ? t.statusSleeping : svc.scale_to_zero?.enabled ? t.statusAwake : t.statusOff

  return (
    <Card>
      <CardHeader
        className={SEC_HEAD}
        icon={<Moon />}
        title={t.title}
        description={t.description}
        actions={<Badge tone={badgeTone}>{badgeText}</Badge>}
      />
      <CardBody className={`${SEC_BODY} flex flex-col gap-4`}>
        {!eligible && <Callout tone="info">{t.ineligible}</Callout>}
        {eligible && svc.paused && <Callout tone="warn">{t.pausedNote}</Callout>}
        <SwitchRow
          id="s2z-enabled"
          label={t.enable}
          hint={t.enableHint}
          checked={enabled}
          disabled={!canWrite || !eligible}
          onChange={setEnabled}
        />
        {enabled && eligible && (
          <div className="grid gap-4 sm:grid-cols-2">
            <Field label={t.idleMinutes} htmlFor="s2z-idle" hint={t.idleHint}>
              <Input
                id="s2z-idle"
                type="number"
                min={5}
                max={1440}
                className="font-mono"
                disabled={!canWrite}
                value={idleMinutes}
                onChange={(e) => setIdleMinutes(e.target.value)}
              />
            </Field>
            <Field label={t.wakeTimeout} htmlFor="s2z-wake" hint={t.wakeTimeoutHint}>
              <Input
                id="s2z-wake"
                type="number"
                min={5}
                max={180}
                className="font-mono"
                disabled={!canWrite}
                value={wakeTimeout}
                onChange={(e) => setWakeTimeout(e.target.value)}
              />
            </Field>
          </div>
        )}
      </CardBody>
      {canWrite && eligible && (
        <CardFooter className={`${SEC_FOOT} justify-between`}>
          <div className="flex flex-wrap items-center gap-2">
            {svc.scale_to_zero?.enabled && !svc.paused && !svc.sleeping && (
              <Button type="button" size="sm" loading={sleep.isPending} onClick={() => sleep.mutate()}>
                <Moon />
                {t.sleepNow}
              </Button>
            )}
            {svc.sleeping && !svc.paused && (
              <Button type="button" size="sm" variant="primary" loading={wake.isPending} onClick={() => wake.mutate()}>
                <Play />
                {t.wakeNow}
              </Button>
            )}
          </div>
          <Button type="button" variant="primary" disabled={!dirty} loading={save.isPending} onClick={() => save.mutate()}>
            {T.common.save}
          </Button>
        </CardFooter>
      )}
    </Card>
  )
}
