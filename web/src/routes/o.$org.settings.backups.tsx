import * as React from 'react'
import { ShieldCheck, ShieldOff } from 'lucide-react'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { createFileRoute } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { secretInputProps } from '@/lib/form'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { BackupTarget, BackupTargetInput } from '@/lib/types'
import { errorText, fmtDateTime, useLang, useT } from '@/i18n'
import { can, toastError, useOrgRole } from '@/components/shell'
import { ErrorState } from '@/components/common'
import { ConfirmDialog } from '@/components/confirm'
import { RestoreSteps } from '@/components/backups'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardFooter, CardHeader } from '@/components/ui/card'
import { Field, Input } from '@/components/ui/input'
import { Callout, toast } from '@/components/ui/feedback'

export const Route = createFileRoute('/o/$org/settings/backups')({
  component: BackupTargetPage,
})

type Draft = { endpoint: string; region: string; bucket: string; prefix: string; access_key: string; secret_key: string; retention_days: string }

const toDraft = (b: BackupTarget | null): Draft => ({
  endpoint: b?.endpoint ?? '',
  region: b?.region ?? '',
  bucket: b?.bucket ?? '',
  prefix: b?.prefix ?? '',
  access_key: b?.access_key ?? '',
  secret_key: '',
  retention_days: String(b?.retention_days || 14),
})

function BackupTargetPage() {
  const t = useT()
  const lang = useLang()
  const { org } = Route.useParams()
  const qc = useQueryClient()
  const isOwner = can(useOrgRole(org), 'owner')
  const target = useQuery(q.backupTarget(org))
  const [d, setD] = React.useState<Draft>(toDraft(null))
  const [removing, setRemoving] = React.useState(false)
  const [passphrase, setPassphrase] = React.useState('')
  const [passphraseConfirm, setPassphraseConfirm] = React.useState('')
  const loaded = target.data
  React.useEffect(() => {
    if (target.isSuccess) setD(toDraft(target.data))
  }, [target.isSuccess, target.data])

  const save = useMutation({
    mutationFn: () => {
      const body: BackupTargetInput = {
        endpoint: d.endpoint.trim(),
        region: d.region.trim() || undefined,
        bucket: d.bucket.trim(),
        prefix: d.prefix.trim() || undefined,
        access_key: d.access_key.trim(),
        retention_days: Math.max(0, Math.floor(Number(d.retention_days) || 0)) || undefined,
        // Write-only: sent only when typed, so saving other fields keeps the stored secret.
        ...(d.secret_key ? { secret_key: d.secret_key } : {}),
      }
      return api.putBackupTarget(org, body)
    },
    // Holds the secret key: never kept in the mutation cache.
    gcTime: 0,
    onSuccess: (b) => {
      qc.setQueryData(qk.backupTarget(org), b)
      setD(toDraft(b))
      toast(t.backupTarget.saved)
    },
  })
  const del = useMutation({
    mutationFn: () => api.deleteBackupTarget(org),
    onSuccess: () => {
      qc.setQueryData(qk.backupTarget(org), null)
      setD(toDraft(null))
      setRemoving(false)
      toast(t.backupTarget.deleted)
    },
    onError: (e) => toastError(t, e),
  })
  const rotateKey = useMutation({
    mutationFn: () => api.setBackupEncryption(org, passphrase),
    gcTime: 0,
    onSuccess: (b) => {
      qc.setQueryData(qk.backupTarget(org), b)
      setPassphrase('')
      setPassphraseConfirm('')
      toast(t.backupTarget.encryptionSaved(b.encryption_key_version ?? 1))
    },
    onError: (e) => toastError(t, e),
  })
  const passTooShort = passphrase.length > 0 && passphrase.length < 16
  const passMismatch = passphraseConfirm.length > 0 && passphrase !== passphraseConfirm
  const passValid = !!loaded && passphrase.length >= 16 && passphrase === passphraseConfirm
  const set = (k: keyof Draft) => (e: React.ChangeEvent<HTMLInputElement>) => setD((x) => ({ ...x, [k]: e.target.value }))
  const fieldErr = (f: string) => (save.error instanceof ApiError && save.error.field === f ? errorText(t, save.error) : undefined)
  const valid = /^https?:\/\/[^\s/]+\/?$/.test(d.endpoint.trim()) && !!d.bucket.trim() && !!d.access_key.trim() && (!!loaded || !!d.secret_key)

  if (target.isPending) return <SettingsSkeleton variant="form" />
  if (target.isError) return <ErrorState error={target.error} onRetry={() => target.refetch()} />

  return (
    <div className="flex flex-col gap-6">
      {!isOwner && <Callout>{t.backupTarget.ownerOnly}</Callout>}
      <form
        onSubmit={(e) => {
          e.preventDefault()
          if (valid) save.mutate()
        }}
      >
        <Card>
          <CardHeader
            className="pt-5"
            title={
              <span className="inline-flex flex-wrap items-center gap-2">
                {t.backupTarget.title}
                {loaded ? <Badge tone="ok">{t.backupTarget.configured}</Badge> : <Badge tone="neutral">{t.backupTarget.notConfigured}</Badge>}
              </span>
            }
            description={t.backupTarget.subtitle}
          />
          <CardBody className="grid gap-4 pb-5 pt-4 sm:grid-cols-2">
            <Field label={t.backupTarget.endpoint} htmlFor="bt-endpoint" hint={t.backupTarget.endpointHint} error={fieldErr('endpoint')} className="sm:col-span-2">
              <Input id="bt-endpoint" inputMode="url" disabled={!isOwner} value={d.endpoint} onChange={set('endpoint')} placeholder="https://s3.eu-central-1.amazonaws.com" className="font-mono" />
            </Field>
            <Field label={t.backupTarget.bucket} htmlFor="bt-bucket" error={fieldErr('bucket')}>
              <Input id="bt-bucket" disabled={!isOwner} value={d.bucket} onChange={set('bucket')} placeholder="acme-backups" className="font-mono" />
            </Field>
            <Field label={t.backupTarget.region} optional={t.common.optional} htmlFor="bt-region" error={fieldErr('region')}>
              <Input id="bt-region" disabled={!isOwner} value={d.region} onChange={set('region')} placeholder="eu-central-1" className="font-mono" />
            </Field>
            <Field label={t.backupTarget.prefix} optional={t.common.optional} htmlFor="bt-prefix" hint={t.backupTarget.prefixHint} error={fieldErr('prefix')}>
              <Input id="bt-prefix" disabled={!isOwner} value={d.prefix} onChange={set('prefix')} placeholder="berth" className="font-mono" />
            </Field>
            <Field label={t.backupTarget.retention} htmlFor="bt-ret" hint={t.backupTarget.retentionHint} error={fieldErr('retention_days')}>
              <Input id="bt-ret" type="number" min={1} max={3650} disabled={!isOwner} value={d.retention_days} onChange={set('retention_days')} className="w-28" />
            </Field>
            <Field label={t.backupTarget.accessKey} htmlFor="bt-ak" error={fieldErr('access_key')}>
              <Input id="bt-ak" autoComplete="off" disabled={!isOwner} value={d.access_key} onChange={set('access_key')} className="font-mono" />
            </Field>
            <Field
              label={t.backupTarget.secretKey}
              htmlFor="bt-sk"
              hint={loaded?.secret_key_last4 ? t.backupTarget.secretKept(loaded.secret_key_last4) : t.backupTarget.secretHint}
              error={fieldErr('secret_key')}
            >
              <Input
                id="bt-sk"
                type="password"
                {...secretInputProps}
                disabled={!isOwner}
                value={d.secret_key}
                onChange={set('secret_key')}
                placeholder={loaded?.secret_key_last4 ? `••••${loaded.secret_key_last4}` : ''}
                className="font-mono"
              />
            </Field>
            {save.error != null && !(save.error instanceof ApiError && save.error.field) && (
              <Callout tone="danger" className="sm:col-span-2">
                {errorText(t, save.error)}
              </Callout>
            )}
          </CardBody>
          {isOwner && (
            <CardFooter className="min-h-14 justify-between py-3">
              <span className="font-desc text-sm text-description">{loaded ? t.backupTarget.updated(fmtDateTime(lang, loaded.updated_at)) : ''}</span>
              <div className="flex gap-2">
                {loaded && (
                  <Button type="button" size="sm" variant="danger-ghost" onClick={() => setRemoving(true)}>
                    {t.common.delete}
                  </Button>
                )}
                <Button type="submit" size="sm" variant="primary" disabled={!valid} loading={save.isPending}>
                  {t.common.save}
                </Button>
              </div>
            </CardFooter>
          )}
        </Card>
      </form>

      <form
        onSubmit={(e) => {
          e.preventDefault()
          if (passValid) rotateKey.mutate()
        }}
      >
        <Card>
          <CardHeader
            className="pt-5"
            icon={loaded?.encryption_enabled ? <ShieldCheck /> : <ShieldOff />}
            title={
              <span className="inline-flex flex-wrap items-center gap-2">
                {t.backupTarget.encryptionTitle}
                {loaded?.encryption_enabled ? (
                  <Badge tone="ok">{t.backupTarget.encryptionEnabled(loaded.encryption_key_version ?? 1)}</Badge>
                ) : (
                  <Badge tone="neutral">{t.backupTarget.encryptionDisabled}</Badge>
                )}
              </span>
            }
            description={t.backupTarget.encryptionSubtitle}
          />
          <CardBody className="grid gap-4 pb-5 pt-4 sm:grid-cols-2">
            {!loaded && (
              <Callout className="sm:col-span-2">{t.backupTarget.encryptionNeedsTarget}</Callout>
            )}
            {loaded?.encryption_enabled && (
              <Callout className="sm:col-span-2">{t.backupTarget.encryptionRotateHint}</Callout>
            )}
            <Field
              label={t.backupTarget.encryptionPassphrase}
              htmlFor="bt-enc-pass"
              hint={t.backupTarget.encryptionPassphraseHint}
              error={passTooShort ? t.backupTarget.encryptionMinLen : undefined}
            >
              <Input
                id="bt-enc-pass"
                type="password"
                {...secretInputProps}
                disabled={!isOwner || !loaded || rotateKey.isPending}
                value={passphrase}
                onChange={(e) => setPassphrase(e.target.value)}
                placeholder="16+ characters"
                className="font-mono"
              />
            </Field>
            <Field
              label={t.backupTarget.encryptionPassphraseConfirm}
              htmlFor="bt-enc-pass-confirm"
              error={passMismatch ? t.backupTarget.encryptionMismatch : undefined}
            >
              <Input
                id="bt-enc-pass-confirm"
                type="password"
                {...secretInputProps}
                disabled={!isOwner || !loaded || rotateKey.isPending}
                value={passphraseConfirm}
                onChange={(e) => setPassphraseConfirm(e.target.value)}
                className="font-mono"
              />
            </Field>
            <p className="font-mono text-xs text-description sm:col-span-2 [overflow-wrap:anywhere]">
              {t.backupTarget.encryptionOfflineHint}
            </p>
          </CardBody>
          {isOwner && (
            <CardFooter className="min-h-14 justify-between py-3">
              <span className="font-desc text-sm text-description">
                {loaded?.encryption_key_updated_at ? t.backupTarget.encryptionUpdated(fmtDateTime(lang, loaded.encryption_key_updated_at)) : ''}
              </span>
              <Button type="submit" size="sm" variant="primary" disabled={!passValid} loading={rotateKey.isPending}>
                {loaded?.encryption_enabled ? t.backupTarget.encryptionRotateAction : t.backupTarget.encryptionEnableAction}
              </Button>
            </CardFooter>
          )}
        </Card>
      </form>

      <Card>
        <CardHeader className="pt-5" title={t.backups.restoreTitle} description={t.backups.restoreSubtitle} />
        <CardBody className="pb-5 pt-4">
          <RestoreSteps />
        </CardBody>
      </Card>

      <ConfirmDialog
        open={removing}
        onOpenChange={setRemoving}
        title={t.backupTarget.deleteTitle}
        body={t.backupTarget.deleteBody}
        danger
        confirmLabel={t.common.delete}
        loading={del.isPending}
        onConfirm={() => del.mutate()}
      />
    </div>
  )
}
