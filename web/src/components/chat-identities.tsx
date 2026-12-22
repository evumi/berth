import * as React from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { MessageSquare, Plus, Trash2 } from 'lucide-react'
import { api } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import type { ChatIdentity, ChatIdentityPairing } from '@/lib/types'
import { errorText, fmtDateTime, useLang, useT } from '@/i18n'
import { useAccountText } from '@/i18n/accounts'
import { CopyButton, ErrorState, Mono } from './common'
import { ConfirmDialog } from './confirm'
import { toastError } from './toast-error'
import { Badge } from './ui/badge'
import { Button } from './ui/button'
import { Card, CardBody, CardHeader } from './ui/card'
import { Dialog, DialogContent } from './ui/dialog'
import { Callout, Skeleton, toast } from './ui/feedback'
import { Field, NativeSelect } from './ui/input'

const PROVIDERS = ['telegram', 'slack', 'feishu'] as const
type Provider = (typeof PROVIDERS)[number]

export function ChatIdentitiesSection() {
  const a = useAccountText()
  const t = useT()
  const lang = useLang()
  const qc = useQueryClient()
  const state = useQuery(q.chatIdentities())
  const [linking, setLinking] = React.useState(false)
  const [provider, setProvider] = React.useState<Provider>('telegram')
  const [pairing, setPairing] = React.useState<ChatIdentityPairing | null>(null)
  const [removing, setRemoving] = React.useState<ChatIdentity | null>(null)

  const begin = useMutation({
    gcTime: 0,
    mutationFn: () => api.beginChatIdentityPairing(provider),
    onSuccess: (res) => setPairing(res),
    onError: (e) => toastError(t, e),
  })
  const unlink = useMutation({
    mutationFn: (id: string) => api.deleteChatIdentity(id),
    onSuccess: () => {
      toast(a.chatUnlinked)
      void qc.invalidateQueries({ queryKey: qk.chatIdentities })
    },
    onError: (e) => toastError(t, e),
    onSettled: () => setRemoving(null),
  })

  if (state.isPending) {
    return (
      <Card>
        <CardBody>
          <Skeleton className="h-16 w-full" />
        </CardBody>
      </Card>
    )
  }
  if (state.isError) return <ErrorState error={state.error} onRetry={() => void state.refetch()} />

  const items = state.data.items

  return (
    <>
      <Card data-testid="chat-identities-section">
        <CardHeader
          title={a.chatTitle}
          description={a.chatHint}
          actions={
            <Button
              size="sm"
              variant="secondary"
              onClick={() => {
                setPairing(null)
                begin.reset()
                setLinking(true)
              }}
            >
              <Plus />
              {a.chatLink}
            </Button>
          }
        />
        <CardBody>
          {items.length === 0 ? (
            <p className="rounded-lg bg-fill-weak px-4 py-5 text-center font-desc text-sm text-description">{a.chatEmpty}</p>
          ) : (
            <ul className="divide-y divide-border-light">
              {items.map((id) => (
                <li key={id.id} className="flex flex-wrap items-center justify-between gap-3 py-3 first:pt-0 last:pb-0">
                  <div className="flex min-w-0 items-center gap-3">
                    <MessageSquare className="size-4 shrink-0 text-description" />
                    <div className="min-w-0">
                      <div className="flex flex-wrap items-center gap-2">
                        <Badge tone="accent">{a.chatProviders[id.provider] ?? id.provider}</Badge>
                        {id.display_name && <span className="font-medium text-title">{id.display_name}</span>}
                        <Mono className="text-xs text-description">{id.external_user_id}</Mono>
                      </div>
                      <div className="mt-0.5 font-desc text-xs text-description">{fmtDateTime(lang, id.created_at)}</div>
                    </div>
                  </div>
                  <Button size="sm" variant="danger-ghost" onClick={() => setRemoving(id)}>
                    <Trash2 />
                    {a.chatUnlink}
                  </Button>
                </li>
              ))}
            </ul>
          )}
        </CardBody>
      </Card>

      <Dialog
        open={linking}
        onOpenChange={(open) => {
          if (!open && !begin.isPending) {
            setLinking(false)
            setPairing(null)
          }
        }}
      >
        <DialogContent
          title={pairing ? a.chatCodeTitle : a.chatLink}
          description={pairing ? a.chatCodeHint : a.chatHint}
          footer={
            <>
              <Button
                onClick={() => {
                  setLinking(false)
                  setPairing(null)
                }}
              >
                {pairing ? a.close : t.common.cancel}
              </Button>
              {!pairing && (
                <Button variant="primary" loading={begin.isPending} onClick={() => begin.mutate()}>
                  {a.generate}
                </Button>
              )}
            </>
          }
        >
          {pairing ? (
            <div className="space-y-4">
              <div className="flex items-center justify-between gap-3 rounded-lg bg-fill-weak px-4 py-3">
                <Mono className="text-lg font-semibold tracking-wider text-title">{pairing.code}</Mono>
                <CopyButton value={pairing.code} label={a.chatCopyCode} />
              </div>
              <p className="font-desc text-xs text-description">
                {a.expires} {fmtDateTime(lang, pairing.expires_at)}
              </p>
            </div>
          ) : (
            <div className="space-y-4">
              <Field label={a.provider} htmlFor="chat-id-provider">
                <NativeSelect id="chat-id-provider" value={provider} onChange={(e) => setProvider(e.target.value as Provider)}>
                  {PROVIDERS.map((p) => (
                    <option key={p} value={p}>
                      {a.chatProviders[p]}
                    </option>
                  ))}
                </NativeSelect>
              </Field>
              {begin.error && <Callout tone="danger">{errorText(t, begin.error)}</Callout>}
            </div>
          )}
        </DialogContent>
      </Dialog>

      <ConfirmDialog
        open={!!removing}
        onOpenChange={(o) => !o && setRemoving(null)}
        title={a.chatUnlink}
        body={removing ? `${a.chatProviders[removing.provider] ?? removing.provider} · ${removing.external_user_id}` : ''}
        danger
        confirmLabel={a.chatUnlink}
        loading={unlink.isPending}
        onConfirm={() => removing && unlink.mutate(removing.id)}
      />
    </>
  )
}
