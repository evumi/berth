import * as React from 'react'
import { useMutation } from '@tanstack/react-query'
import { api } from '@/lib/api'
import { NOTIFY_EVENTS, type ChannelFormat, type NotificationChannel, type NotifyEvent, type NotifyTestResult, type NotifyTestState } from '@/lib/types'
import { defaultTestEvent, isAlertEvent, telegramPrivateChat } from '@/lib/notify'
import { errorText, useT } from '@/i18n'
import { Segmented } from './common'
import { Button } from './ui/button'
import { Dialog, DialogContent } from './ui/dialog'
import { Field, NativeSelect } from './ui/input'
import { Callout } from './ui/feedback'

const STATES: NotifyTestState[] = ['firing', 'reminder', 'resolved']

/** "Send test": one made-up event sent right away to a saved channel, to check that it works. */
export function NotifyTestDialog({ org, channel, onOpenChange }: { org: string; channel: NotificationChannel | null; onOpenChange: (v: boolean) => void }) {
  return (
    <Dialog open={!!channel} onOpenChange={onOpenChange}>
      {channel && <TestContent key={channel.id} org={org} channel={channel} onClose={() => onOpenChange(false)} />}
    </Dialog>
  )
}

function TestContent({ org, channel, onClose }: { org: string; channel: NotificationChannel; onClose: () => void }) {
  const t = useT()
  const n = t.notify.test
  const [event, setEvent] = React.useState<NotifyEvent>(() => defaultTestEvent(channel.events))
  const [state, setState] = React.useState<NotifyTestState>('firing')
  const [format, setFormat] = React.useState<ChannelFormat>(channel.format ?? 'text')
  const telegram = channel.kind === 'telegram'
  const alert = isAlertEvent(event)
  const send = useMutation({
    mutationFn: () => api.testNotification(org, channel.id, { event, ...(alert ? { state } : {}), ...(telegram ? { format } : {}) }),
  })
  // A result belongs to the choice that produced it. The choice is locked while a send is in
  // flight, so its answer is never dropped.
  const busy = send.isPending
  const lock = busy ? 'pointer-events-none opacity-60' : undefined
  const reset = send.reset
  React.useEffect(() => reset(), [event, state, format, reset])

  const all = channel.events.length === 0
  const subscribed = NOTIFY_EVENTS.filter((e) => all || channel.events.includes(e))
  const others = NOTIFY_EVENTS.filter((e) => !all && !channel.events.includes(e))
  const option = (e: NotifyEvent) => (
    <option key={e} value={e}>
      {t.notify.events[e] ?? e}
    </option>
  )
  return (
    <DialogContent
      title={n.title}
      description={n.description(t.notify.kinds[channel.kind])}
      className="sm:max-w-lg"
      footer={
        <>
          <Button onClick={onClose}>{t.common.close}</Button>
          <Button variant="primary" loading={send.isPending} onClick={() => send.mutate()} data-testid="notify-test-send">
            {send.data ? n.again : n.send}
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-5">
        <Field label={n.event} htmlFor="nt-event">
          <NativeSelect id="nt-event" value={event} disabled={busy} onChange={(e) => setEvent(e.target.value as NotifyEvent)} data-testid="notify-test-event">
            {others.length === 0 ? (
              subscribed.map(option)
            ) : (
              <>
                <optgroup label={n.subscribedGroup}>{subscribed.map(option)}</optgroup>
                <optgroup label={n.otherGroup}>{others.map(option)}</optgroup>
              </>
            )}
          </NativeSelect>
        </Field>
        {alert && (
          <Field label={n.state}>
            <Segmented<NotifyTestState> className={lock} value={state} onChange={(v) => !busy && setState(v)} aria-label={n.state} options={STATES.map((s) => ({ value: s, label: n.states[s] }))} />
          </Field>
        )}
        {telegram && (
          <Field label={n.format}>
            <Segmented<ChannelFormat>
              className={lock}
              value={format}
              onChange={(v) => !busy && setFormat(v)}
              aria-label={n.format}
              options={[
                { value: 'text', label: t.notify.formatText },
                { value: 'widget', label: t.notify.formatWidget },
              ]}
            />
          </Field>
        )}
        {telegram && format === 'widget' && !telegramPrivateChat(channel.target ?? '') && !send.data && <Callout>{n.privateOnly}</Callout>}
        {channel.kind === 'webhook' && !send.data && <p className="font-desc text-sm text-description">{n.webhookHint}</p>}
        {send.data && <TestOutcome r={send.data} />}
        {send.error != null && <Callout tone="danger">{errorText(t, send.error)}</Callout>}
      </div>
    </DialogContent>
  )
}

function TestOutcome({ r }: { r: NotifyTestResult }) {
  const t = useT()
  const n = t.notify.test
  if (!r.ok)
    return (
      <Callout tone="danger" title={n.failedTitle}>
        <span data-testid="notify-test-result">
          {n.failedBody} <span className="break-all font-mono text-[0.92em]">{r.error}</span>
        </span>
      </Callout>
    )
  const lines = [
    r.delivered_as ? n.sentAs[r.delivered_as] : '',
    r.fallback === 'private_only' ? n.fallbackPrivateOnly : '',
    r.fallback === 'widget_refused' ? n.fallbackRefused(r.detail ?? '') : '',
    r.subscribed ? '' : n.notSubscribed,
  ].filter(Boolean)
  return (
    <Callout tone={r.fallback ? 'warn' : 'ok'} title={n.sentTitle}>
      <span data-testid="notify-test-result">
        {n.sentBody} {lines.join(' ')}
      </span>
    </Callout>
  )
}
