import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Plus, Trash2, Webhook } from 'lucide-react'
import { api } from '@/lib/api'
import { qk } from '@/lib/queries'
import type { DeployHook, DeployHookCreated, DeployHookMode, Service } from '@/lib/types'
import { errorText, relTime, useLang, useT } from '@/i18n'
import { useCIText } from '@/i18n/ci'
import { toastError } from '@/components/toast-error'
import { CopyButton, ErrorState, Mono } from '@/components/common'
import { ConfirmDialog } from '@/components/confirm'
import { SettingsCard } from '@/components/settings-card'
import { Badge, Chip } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Field, Input, NativeSelect } from '@/components/ui/input'
import { Switch } from '@/components/ui/menu'
import { Callout, toast } from '@/components/ui/feedback'

export function ServiceDeployHooks({ org, svc, canWrite }: { org: string; svc: Service; canWrite: boolean }) {
  const h = useCIText().hooks
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()

  const hooks = useQuery({
    queryKey: qk.deployHooks(org, svc.id),
    queryFn: () => api.deployHooks(org, svc.id),
  })

  const [creating, setCreating] = React.useState(false)
  // One-time token + URL live strictly in temporary component state.
  const [created, setCreated] = React.useState<DeployHookCreated | null>(null)
  const [deleting, setDeleting] = React.useState<DeployHook | null>(null)

  const del = useMutation({
    mutationFn: (hookId: string) => api.deleteDeployHook(org, svc.id, hookId),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: qk.deployHooks(org, svc.id) })
      toast(h.deleted)
      setDeleting(null)
    },
    onError: (e) => toastError(t, e),
  })

  const items = hooks.data?.items ?? []
  const origin = typeof window === 'undefined' ? '' : window.location.origin
  const fullUrl = (url: string) => (url.startsWith('http://') || url.startsWith('https://') ? url : `${origin}${url}`)

  return (
    <>
      <SettingsCard
        icon={<Webhook />}
        title={h.title}
        description={h.description}
        footer={
          canWrite ? (
            <>
              <span className="font-desc text-xs text-description">{h.productionNote}</span>
              <Button type="button" size="sm" variant="primary" disabled={items.length >= 10} onClick={() => setCreating(true)}>
                <Plus />
                {h.create}
              </Button>
            </>
          ) : undefined
        }
      >
        {hooks.isPending ? (
          <p className="font-desc text-sm text-description">{t.common.loading}</p>
        ) : hooks.isError ? (
          <ErrorState error={hooks.error} onRetry={() => hooks.refetch()} />
        ) : items.length === 0 ? (
          <p className="font-desc text-sm text-description">{h.emptyHint}</p>
        ) : (
          <ul className="divide-y divide-border-light border-t border-border-light">
            {items.map((hk) => (
              <li key={hk.id} className="flex flex-wrap items-center justify-between gap-3 py-3 last:pb-0">
                <div className="min-w-0 space-y-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="font-medium text-title">{hk.name}</span>
                    <Badge tone="outline">{hk.mode}</Badge>
                    {hk.allow_ref_override && <Chip>{h.refBadge}</Chip>}
                    <Mono className="text-xs text-description">bdh_…{hk.token_last4}</Mono>
                  </div>
                  <div className="flex flex-wrap gap-x-4 gap-y-0.5 font-desc text-xs text-description">
                    <span>{h.triggers(hk.trigger_count)}</span>
                    <span>
                      {h.lastTriggered}: {hk.last_triggered_at ? relTime(lang, hk.last_triggered_at) : h.neverTriggered}
                    </span>
                  </div>
                </div>
                {canWrite && (
                  <Button
                    type="button"
                    size="icon-sm"
                    variant="danger-ghost"
                    aria-label={`${t.common.delete} ${hk.name}`}
                    onClick={() => setDeleting(hk)}
                  >
                    <Trash2 />
                  </Button>
                )}
              </li>
            ))}
          </ul>
        )}
      </SettingsCard>

      {creating && (
        <CreateDeployHookDialog
          org={org}
          svc={svc}
          onClose={() => setCreating(false)}
          onCreated={(res) => {
            setCreating(false)
            setCreated(res)
            void qc.invalidateQueries({ queryKey: qk.deployHooks(org, svc.id) })
          }}
        />
      )}

      {created && (
        <Dialog open onOpenChange={(open) => { if (!open) setCreated(null) }}>
          <DialogContent
            title={h.createdTitle}
            description={created.hook.name}
            className="sm:max-w-lg"
            footer={
              <Button variant="primary" onClick={() => setCreated(null)}>
                {h.done}
              </Button>
            }
          >
            <div className="space-y-4">
              <Callout tone="warn">
                {h.createdHint}
              </Callout>
              <Field label={h.urlLabel}>
                <div className="flex gap-2">
                  <Input className="font-mono text-xs" readOnly value={fullUrl(created.url)} onFocus={(e) => e.target.select()} />
                  <CopyButton value={fullUrl(created.url)} label={h.copyUrl} />
                </div>
              </Field>
              <Field label={h.tokenLabel}>
                <div className="flex gap-2">
                  <Input className="font-mono text-xs" readOnly value={created.token} onFocus={(e) => e.target.select()} />
                  <CopyButton value={created.token} label={h.copyToken} />
                </div>
              </Field>
              <Field label={h.curlLabel}>
                <div className="flex gap-2">
                  <Input
                    className="font-mono text-xs"
                    readOnly
                    value={`curl -X POST ${fullUrl('/api/v1/deploy-hooks')} -H "Authorization: Bearer ${created.token}"`}
                    onFocus={(e) => e.target.select()}
                  />
                  <CopyButton
                    value={`curl -X POST ${fullUrl('/api/v1/deploy-hooks')} -H "Authorization: Bearer ${created.token}"`}
                    label={h.copyCurl}
                  />
                </div>
              </Field>
            </div>
          </DialogContent>
        </Dialog>
      )}

      {deleting && (
        <ConfirmDialog
          open
          onOpenChange={(open) => { if (!open) setDeleting(null) }}
          title={h.deleteTitle}
          body={h.deleteBody(deleting.name)}
          confirmLabel={t.common.delete}
          danger
          loading={del.isPending}
          onConfirm={() => del.mutate(deleting.id)}
        />
      )}
    </>
  )
}

function CreateDeployHookDialog({
  org,
  svc,
  onClose,
  onCreated,
}: {
  org: string
  svc: Service
  onClose: () => void
  onCreated: (res: DeployHookCreated) => void
}) {
  const h = useCIText().hooks
  const t = useT()
  const isImage = svc.source.type === 'image'
  const isGit = svc.source.type === 'git' || (svc.source.type === 'worker' && !!svc.source.repo_url)
  const modeOptions: DeployHookMode[] = isImage ? ['pull_image', 'redeploy'] : ['rebuild', 'redeploy']
  const [name, setName] = React.useState('')
  const [mode, setMode] = React.useState<DeployHookMode>(isImage ? 'pull_image' : 'rebuild')
  const [allowRef, setAllowRef] = React.useState(false)

  const create = useMutation({
    gcTime: 0,
    mutationFn: () =>
      api.createDeployHook(org, svc.id, {
        name: name.trim(),
        mode,
        allow_ref_override: isGit && mode === 'rebuild' ? allowRef : false,
      }),
    onSuccess: (res) => onCreated(res),
  })

  return (
    <Dialog open onOpenChange={(open) => { if (!open && !create.isPending) onClose() }}>
      <DialogContent
        title={h.create}
        dismissible={!create.isPending}
        footer={
          <>
            <Button disabled={create.isPending} onClick={onClose}>
              {t.common.cancel}
            </Button>
            <Button type="submit" form="create-deploy-hook-form" variant="primary" loading={create.isPending} disabled={!name.trim()}>
              {h.create}
            </Button>
          </>
        }
      >
        <form
          id="create-deploy-hook-form"
          className="space-y-4"
          onSubmit={(e) => {
            e.preventDefault()
            create.mutate()
          }}
        >
          <Field label={h.name} htmlFor="dh-name">
            <Input id="dh-name" required maxLength={64} placeholder={h.namePlaceholder} value={name} onChange={(e) => setName(e.target.value)} />
          </Field>
          <Field label={h.mode} htmlFor="dh-mode">
            <NativeSelect
              id="dh-mode"
              value={mode}
              onChange={(e) => {
                const next = e.target.value as DeployHookMode
                setMode(next)
                if (next !== 'rebuild') setAllowRef(false)
              }}
            >
              {modeOptions.map((m) => (
                <option key={m} value={m}>
                  {h.modes[m]}
                </option>
              ))}
            </NativeSelect>
          </Field>
          {isGit && mode === 'rebuild' && (
            <div className="flex items-start justify-between gap-4 rounded-lg bg-fill-weak px-3.5 py-3">
              <div className="min-w-0">
                <div className="text-sm font-medium text-title">{h.allowRefOverride}</div>
                <p className="mt-0.5 font-desc text-xs text-description">{h.allowRefOverrideHint}</p>
              </div>
              <Switch checked={allowRef} onCheckedChange={setAllowRef} aria-label={h.allowRefOverride} />
            </div>
          )}
          <Callout>{h.productionNote}</Callout>
          {create.error && <Callout tone="danger">{errorText(t, create.error)}</Callout>}
        </form>
      </DialogContent>
    </Dialog>
  )
}
