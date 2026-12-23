import * as React from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { Pause, Play } from 'lucide-react'
import { api } from '@/lib/api'
import { qk } from '@/lib/queries'
import type { Service } from '@/lib/types'
import { useT } from '@/i18n'
import { toastError } from '@/components/toast-error'
import { ConfirmDialog } from '@/components/confirm'
import { SettingsCard } from '@/components/settings-card'
import { Button } from '@/components/ui/button'
import { toast } from '@/components/ui/feedback'

/** Pause and resume of one service; both refresh everything that shows whether it runs. */
export function useServicePause(org: string, svc: Service) {
  const t = useT()
  const qc = useQueryClient()
  const done = (next: Service, message: string, tone?: 'warn') => {
    qc.setQueryData(qk.service(org, svc.id), next)
    // The service key prefixes its deployments, instances and status queries.
    void qc.invalidateQueries({ queryKey: qk.service(org, svc.id) })
    void qc.invalidateQueries({ queryKey: qk.services(org, svc.project_id) })
    toast(message, tone)
  }
  const pause = useMutation({
    mutationFn: () => api.pauseService(org, svc.id),
    onSuccess: (r) => done(r.service, t.settings.pauseOk),
    onError: (e) => toastError(t, e),
  })
  const resume = useMutation({
    mutationFn: () => api.resumeService(org, svc.id),
    // Resumed, but some environments could not be started: say which, they need a deployment.
    onSuccess: (r) => (r.not_started?.length ? done(r.service, t.settings.resumePartial(r.not_started.map((e) => e.name).join(', ')), 'warn') : done(r.service, t.settings.resumeOk)),
    onError: (e) => toastError(t, e),
  })
  return { pause, resume }
}

/** The service header's primary action while the service is paused. */
export function ResumeServiceButton({ org, svc }: { org: string; svc: Service }) {
  const t = useT()
  const { resume } = useServicePause(org, svc)
  return (
    <Button variant="primary" loading={resume.isPending} onClick={() => resume.mutate()} data-testid="service-resume">
      {!resume.isPending && <Play />}
      {t.settings.resumeService}
    </Button>
  )
}

/** Settings → Danger zone: pause the service, or resume it while it is paused. */
export function ServicePauseCard({ org, svc }: { org: string; svc: Service }) {
  const t = useT()
  const { pause, resume } = useServicePause(org, svc)
  const [open, setOpen] = React.useState(false)
  // Platform services (the project's Valkey, D2, object storage) follow their capability.
  const managed = !!svc.d2
  if (svc.paused) {
    return (
      <SettingsCard
        icon={<Play />}
        title={t.settings.resumeService}
        description={t.settings.resumeServiceHint}
        footer={
          <>
            <span className="hidden sm:block" />
            <Button type="button" variant="primary" loading={resume.isPending} onClick={() => resume.mutate()} data-testid="settings-resume">
              {t.settings.resumeService}
            </Button>
          </>
        }
      >
        {null}
      </SettingsCard>
    )
  }
  return (
    <>
      <SettingsCard
        icon={<Pause />}
        title={t.settings.pauseService}
        description={managed ? t.settings.pauseUnavailable : t.settings.pauseServiceHint}
        footer={
          <>
            <span className="hidden sm:block" />
            <Button type="button" disabled={managed} onClick={() => setOpen(true)} data-testid="settings-pause">
              {t.settings.pauseService}
            </Button>
          </>
        }
      >
        {null}
      </SettingsCard>
      <ConfirmDialog
        open={open}
        onOpenChange={setOpen}
        title={t.settings.pauseConfirmTitle(svc.name)}
        body={t.settings.pauseConfirmBody}
        confirmLabel={t.settings.pauseService}
        loading={pause.isPending}
        onConfirm={() => pause.mutate(undefined, { onSettled: () => setOpen(false) })}
      />
    </>
  )
}
