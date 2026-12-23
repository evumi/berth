import * as React from 'react'
import { NotificationMoeSettings } from '@/components/moe-settings'
import { TelegramWidgetPreview } from '@/components/telegram-widget-preview'
import { NotifyTestDialog } from '@/components/notify-test'
import { SettingsSkeleton } from '@/components/settings-skeleton'
import { Link, createFileRoute } from '@tanstack/react-router'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Bell, BellRing, Bird, BotMessageSquare, Mail, MessageSquare, MessagesSquare, FlaskConical, Pencil, Plus, Radio, Send, Siren, Trash2, Webhook, Zap, type LucideIcon } from 'lucide-react'
import { api, ApiError } from '@/lib/api'
import { q, qk } from '@/lib/queries'
import { NOTIFY_EVENTS, type ChannelFormat, type ChannelInput, type ChannelKind, type NotificationChannel, type NotificationSettings } from '@/lib/types'
import { CHAT_KINDS, CHAT_URL_EXAMPLE, ONCALL_KINDS, StaleSettingsError, interactiveApprovalKind, isChatKind, sameNotifySettings, signedChatKind, HONK_DEFAULT_GATEWAY, validHonkGateway, telegramPrivateChat, validBotSecret, validChatUrl } from '@/lib/notify'
import { secretInputProps } from '@/lib/form'
import { cn } from '@/lib/utils'
import { errorText, useT } from '@/i18n'
import { toastError } from '@/components/toast-error'
import { can, useOrgRole } from '@/components/shell'
import { CopyButton, ErrorState, Mono, Segmented } from '@/components/common'
import { ConfirmDialog } from '@/components/confirm'
import { SEC_BODY, SEC_FOOT, SEC_HEAD } from '@/components/project-settings'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardBody, CardFooter, CardHeader, Tile } from '@/components/ui/card'
import { Dialog, DialogContent } from '@/components/ui/dialog'
import { Checkbox, Field, Input } from '@/components/ui/input'
import { Switch } from '@/components/ui/menu'
import { Callout, EmptyState, toast } from '@/components/ui/feedback'
import { tabCls, tabListCls, useActiveTabScroll } from '@/components/ui/tabs'

export const Route = createFileRoute('/o/$org/settings/notifications')({
  validateSearch: (s: Record<string, unknown>): { section?: 'templates' } => (s.section === 'templates' ? { section: 'templates' } : {}),
  component: NotificationsPage,
})

const KINDS: ChannelKind[] = ['webhook', 'slack', 'telegram', 'honk', 'email', ...ONCALL_KINDS, ...CHAT_KINDS]
const KIND_ICON: Record<ChannelKind, LucideIcon> = {
  webhook: Webhook,
  slack: MessageSquare,
  telegram: Send,
  honk: BellRing,
  email: Mail,
  pagerduty: Siren,
  ntfy: Radio,
  gotify: Bell,
  discord: MessagesSquare,
  feishu: Bird,
  dingtalk: Zap,
  wecom: BotMessageSquare,
}

/** The list as PUT expects it: existing channels by id, secrets omitted (kept server side). */
function asInputs(items: NotificationChannel[]): ChannelInput[] {
  return items.map((c) => ({
    id: c.id,
    kind: c.kind,
    target: c.target || undefined,
    events: c.events,
    project_ids: c.project_ids && c.project_ids.length > 0 ? c.project_ids : undefined,
    format: c.format,
  }))
}

function NotificationsPage() {
  const t = useT()
  const { org } = Route.useParams()
  const qc = useQueryClient()
  const isOwner = can(useOrgRole(org), 'owner')
  // Templates are owner-only; a shared link to that tab falls back to channels for others.
  const section = isOwner ? Route.useSearch().section ?? 'channels' : 'channels'
  const navRef = useActiveTabScroll(section)
  const settings = useQuery(q.notifications(org))
  const projectsQ = useQuery(q.projects(org))
  const projectNames = React.useMemo(() => {
    const map = new Map<string, string>()
    for (const p of projectsQ.data?.items ?? []) map.set(p.id, p.name)
    return map
  }, [projectsQ.data])
  const [editing, setEditing] = React.useState<NotificationChannel | 'new' | null>(null)
  const [removing, setRemoving] = React.useState<NotificationChannel | null>(null)
  const [testing, setTesting] = React.useState<NotificationChannel | null>(null)
  // PUT replaces the whole list. Reload it first: if someone else changed it since this page
  // loaded, saving our copy would silently undo their change, so stop and show theirs instead.
  const put = useMutation({
    mutationFn: async ({ seen, build }: { seen: NotificationSettings; build: (cur: NotificationSettings) => { language?: string; items: ChannelInput[] } }) => {
      const fresh = await qc.fetchQuery({ ...q.notifications(org), staleTime: 0 })
      if (!sameNotifySettings(seen, fresh)) throw new StaleSettingsError()
      return api.putNotifications(org, build(fresh))
    },
    // A new or edited channel carries its webhook URL / bot token.
    gcTime: 0,
    onSuccess: (s) => qc.setQueryData(qk.notifications(org), s),
  })
  const putError = (e: unknown) => (e instanceof StaleSettingsError ? toast(t.notify.changedElsewhere, 'info') : toastError(t, e))

  if (settings.isPending) return <SettingsSkeleton variant="list" />
  if (settings.isError) {
    if (settings.error instanceof ApiError && settings.error.code === 'unavailable')
      return (
        <Callout tone="warn" title={t.notify.unavailableTitle}>
          {t.notify.unavailableBody}
        </Callout>
      )
    return <ErrorState error={settings.error} onRetry={() => settings.refetch()} />
  }
  const data = settings.data
  const items = data.items

  return (
    <div className="flex flex-col gap-8">
      {isOwner && (
        <nav ref={navRef} aria-label={t.notify.tabs.label} className={tabListCls}>
          {(['channels', 'templates'] as const).map((item) => (
            <Link key={item} to="/o/$org/settings/notifications" params={{ org }} search={item === 'channels' ? {} : { section: item }} aria-current={section === item ? 'page' : undefined} className={tabCls(section === item)}>
              {t.notify.tabs[item]}
            </Link>
          ))}
        </nav>
      )}
      {!isOwner && <Callout>{t.notify.ownerOnly}</Callout>}
      {section === 'templates' && <NotificationMoeSettings org={org} />}
      {section === 'channels' && <>
      <Card>
        <CardHeader
          className={SEC_HEAD}
          title={t.notify.title}
          description={t.notify.subtitle}
          actions={
            isOwner &&
            items.length > 0 && (
              <Button variant="primary" size="sm" onClick={() => setEditing('new')}>
                <Plus />
                {t.notify.add}
              </Button>
            )
          }
        />
        <CardBody className={SEC_BODY}>
        {items.length === 0 ? (
          <div>
            <EmptyState
              icon={BellRing}
              title={t.notify.emptyTitle}
              body={t.notify.emptyBody}
              className="py-10"
              action={
                isOwner && (
                  <Button variant="primary" onClick={() => setEditing('new')}>
                    <Plus />
                    {t.notify.add}
                  </Button>
                )
              }
            />
          </div>
        ) : (
          <ul className="divide-y divide-border-light border-t border-border-light">
            {items.map((c) => {
              const Icon = KIND_ICON[c.kind]
              return (
                <li key={c.id} className="flex items-start gap-3 py-4 last:pb-0">
                  <Tile sm>
                    <Icon />
                  </Tile>
                  <div className="min-w-0 flex-1">
                    <div className="flex min-h-8 flex-wrap items-center gap-x-2 gap-y-0.5">
                      <span className="text-base font-medium text-title">{t.notify.kinds[c.kind]}</span>
                      <span className="min-w-0 truncate font-desc text-sm text-description">
                        <ChannelSummary c={c} />
                      </span>
                    </div>
                    <div className="mt-1 flex flex-wrap gap-1">
                      {c.project_ids && c.project_ids.length > 0 && (
                        c.project_ids.map((pid) => (
                          <Badge key={`p-${pid}`} tone="outline">
                            {projectNames.get(pid) ?? pid}
                          </Badge>
                        ))
                      )}
                      {c.events.length === 0 ? (
                        <Badge tone="accent">{t.notify.allEvents}</Badge>
                      ) : (
                        c.events.map((e) => (
                          <Badge key={e} tone="neutral">
                            {t.notify.events[e] ?? e}
                          </Badge>
                        ))
                      )}
                    </div>
                  </div>
                  {isOwner && (
                    <div className="flex shrink-0 gap-1">
                      <Button size="sm" variant="ghost" aria-label={`${t.notify.test.action} ${t.notify.kinds[c.kind]}`} onClick={() => setTesting(c)} data-testid="notify-test">
                        <FlaskConical />
                        <span className="max-sm:hidden">{t.notify.test.action}</span>
                      </Button>
                      <Button size="icon-sm" variant="ghost" aria-label={`${t.common.edit} ${t.notify.kinds[c.kind]}`} onClick={() => setEditing(c)}>
                        <Pencil />
                      </Button>
                      <Button size="icon-sm" variant="danger-ghost" aria-label={`${t.common.remove} ${t.notify.kinds[c.kind]}`} onClick={() => setRemoving(c)}>
                        <Trash2 />
                      </Button>
                    </div>
                  )}
                </li>
              )
            })}
          </ul>
        )}
        </CardBody>
      </Card>
      <Card>
        <CardHeader className={SEC_HEAD} title={t.notify.language} description={t.notify.languageHint} />
        <CardBody className={SEC_BODY}>
          <Segmented
            value={data.language}
            onChange={(language) =>
              put.mutate(
                { seen: data, build: (cur) => ({ language, items: asInputs(cur.items) }) },
                { onSuccess: () => toast(t.orgSettings.saveOk), onError: putError },
              )
            }
            options={[
              { value: 'zh', label: '中文' },
              { value: 'en', label: 'English' },
            ]}
            className={cn(!isOwner && 'pointer-events-none opacity-60')}
          />
        </CardBody>
        <CardFooter className={cn(SEC_FOOT, 'justify-start')}>
          <span className="font-desc text-sm text-description">{t.orgSettings.terminalFooter}</span>
        </CardFooter>
      </Card>
      </>}

      <ChannelDialog
        key={editing === 'new' ? 'new' : editing?.id ?? 'none'}
        open={!!editing}
        org={org}
        language={data.language}
        channel={editing === 'new' ? null : editing}
        onOpenChange={(o) => !o && setEditing(null)}
        onSave={(input) =>
          new Promise<void>((resolve, reject) => {
            const build = (cur: NotificationSettings) => ({
              language: cur.language,
              items: editing === 'new' ? [...asInputs(cur.items), input] : asInputs(cur.items).map((x) => (x.id === input.id ? input : x)),
            })
            put.mutate(
              { seen: data, build },
              {
                onSuccess: () => {
                  toast(t.notify.saved)
                  setEditing(null)
                  resolve()
                },
                onError: (e) => reject(e),
              },
            )
          })
        }
      />
      <NotifyTestDialog org={org} channel={testing} onOpenChange={(o) => !o && setTesting(null)} />
      <ConfirmDialog
        open={!!removing}
        onOpenChange={(o) => !o && setRemoving(null)}
        title={t.notify.removeTitle}
        body={removing ? t.notify.removeBody(t.notify.kinds[removing.kind]) : ''}
        danger
        confirmLabel={t.common.remove}
        loading={put.isPending}
        onConfirm={() =>
          removing &&
          put.mutate(
            { seen: data, build: (cur) => ({ language: cur.language, items: asInputs(cur.items.filter((c) => c.id !== removing.id)) }) },
            { onSuccess: () => setRemoving(null), onError: (e) => (setRemoving(null), putError(e)) },
          )
        }
      />
    </div>
  )
}

function ChannelSummary({ c }: { c: NotificationChannel }) {
  const t = useT()
  const secret = c.secret_last4 ? <Mono className="text-description">••••{c.secret_last4}</Mono> : null
  if (c.kind === 'email') return <Mono>{c.target}</Mono>
  if (c.kind === 'pagerduty')
    return (
      <>
        {t.notify.fields.routing_key} {secret}
      </>
    )
  if (c.kind === 'ntfy')
    return (
      <>
        <Mono>{c.target}</Mono>
        {secret && <> · {secret}</>}
      </>
    )
  if (c.kind === 'gotify')
    return (
      <>
        <Mono>{c.target}</Mono> · {t.notify.fields.gotifyToken} {secret}
      </>
    )
  if (c.kind === 'honk')
    return (
      <>
        <Mono>{(c.target || HONK_DEFAULT_GATEWAY).replace(/^https:\/\//, '')}</Mono> · {t.notify.fields.bot_token} {secret}
        {c.format === 'widget' && (
          <Badge tone="accent" className="ml-1.5 align-middle">
            {t.notify.widgetBadge}
          </Badge>
        )}
      </>
    )
  if (c.kind === 'telegram')
    return (
      <>
        <Mono>{c.target}</Mono> · {t.notify.fields.bot_token} {secret}
        {c.format === 'widget' && (
          <Badge tone="accent" className="ml-1.5 align-middle">
            {t.notify.widgetBadge}
          </Badge>
        )}
      </>
    )
  return (
    <>
      {t.notify.fields.url} {secret}
    </>
  )
}

function randomSecret() {
  const b = new Uint8Array(24)
  crypto.getRandomValues(b)
  return Array.from(b, (x) => x.toString(16).padStart(2, '0')).join('')
}

function ChannelDialog({
  open,
  org,
  language,
  channel,
  onOpenChange,
  onSave,
}: {
  open: boolean
  org: string
  language: 'zh' | 'en'
  channel: NotificationChannel | null
  onOpenChange: (v: boolean) => void
  onSave: (c: ChannelInput) => Promise<void>
}) {
  const t = useT()
  const projectsQ = useQuery(q.projects(org))
  const [kind, setKind] = React.useState<ChannelKind>(channel?.kind ?? 'webhook')
  const [target, setTarget] = React.useState(channel?.target ?? '')
  const [url, setUrl] = React.useState('')
  const [signing, setSigning] = React.useState('')
  const [token, setToken] = React.useState('')
  const [routingKey, setRoutingKey] = React.useState('')
  const [authToken, setAuthToken] = React.useState('')
  const [username, setUsername] = React.useState('')
  const [password, setPassword] = React.useState('')
  const [appToken, setAppToken] = React.useState('')
  const [format, setFormat] = React.useState<ChannelFormat>(channel?.format ?? 'text')
  // Honk: the gateway is prefilled with the platform's; changing it is an advanced override.
  const [gateway, setGateway] = React.useState(channel?.kind === 'honk' && channel.target ? channel.target : HONK_DEFAULT_GATEWAY)
  const gatewayBad = kind === 'honk' && !!gateway.trim() && !validHonkGateway(gateway.trim())
  const [events, setEvents] = React.useState<string[]>(channel?.events ?? [])
  const [projectIds, setProjectIds] = React.useState<string[]>(channel?.project_ids ?? [])
  const [allProjects, setAllProjects] = React.useState((channel?.project_ids?.length ?? 0) === 0)
  const [error, setError] = React.useState<unknown>(null)
  const [saving, setSaving] = React.useState(false)
  const editing = !!channel
  const kept = (last4?: string) => (editing && last4 ? t.notify.keepSecret(last4) : undefined)

  const chat = isChatKind(kind) ? kind : null
  const chatUrlBad = !!chat && !!url.trim() && !validChatUrl(chat, url)
  const botSigningBad = (kind === 'feishu' || kind === 'dingtalk') && !!signing && !validBotSecret(signing)
  const missing =
    (chat && ((!editing && !url.trim()) || chatUrlBad || botSigningBad)) ||
    (kind === 'webhook' && !editing && (!url.trim() || signing.length < 16)) ||
    (kind === 'webhook' && signing && signing.length < 16) ||
    (kind === 'slack' && !editing && !url.trim()) ||
    (kind === 'telegram' && (!target.trim() || (!editing && !token.trim()))) ||
    (kind === 'honk' && (gatewayBad || (!editing && !token.trim()))) ||
    (kind === 'email' && !/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(target.trim())) ||
    (kind === 'pagerduty' && !editing && !routingKey.trim()) ||
    (kind === 'ntfy' && !editing && !url.trim()) ||
    (kind === 'gotify' && !editing && (!url.trim() || !appToken.trim())) ||
    (!allProjects && projectIds.length === 0)

  async function save() {
    setError(null)
    setSaving(true)
    const input: ChannelInput = {
      id: channel?.id,
      kind,
      events,
      project_ids: allProjects ? undefined : projectIds,
      target:
        kind === 'telegram' || kind === 'email'
          ? target.trim()
          : kind === 'honk' && gateway.trim().replace(/\/+$/, '') !== HONK_DEFAULT_GATEWAY
            ? gateway.trim().replace(/\/+$/, '')
            : undefined,
      ...(url.trim() && (kind === 'webhook' || kind === 'slack' || kind === 'ntfy' || kind === 'gotify' || chat) ? { url: url.trim() } : {}),
      ...(signing && (kind === 'webhook' || signedChatKind(kind)) ? { signing_secret: signing } : {}),
      ...(token.trim() && (kind === 'telegram' || kind === 'honk') ? { bot_token: token.trim() } : {}),
      ...(routingKey.trim() && kind === 'pagerduty' ? { routing_key: routingKey.trim() } : {}),
      ...(authToken.trim() && kind === 'ntfy' ? { auth_token: authToken.trim() } : {}),
      ...(username.trim() && kind === 'ntfy' ? { username: username.trim() } : {}),
      ...(password && kind === 'ntfy' ? { password } : {}),
      ...(appToken.trim() && kind === 'gotify' ? { app_token: appToken.trim() } : {}),
      format: kind === 'telegram' || kind === 'honk' ? format : 'text',
    }
    try {
      await onSave(input)
    } catch (e) {
      setError(e)
    } finally {
      setSaving(false)
    }
  }

  const all = events.length === 0
  const interactionUrl =
    editing && channel && interactiveApprovalKind(kind) && typeof window !== 'undefined'
      ? `${window.location.origin}/api/v1/notify-interactions/${kind}/${org}/${channel.id}`
      : ''
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        title={editing ? t.notify.editTitle : t.notify.addTitle}
        description={t.notify.secretsHint}
        className="sm:max-w-xl"
        footer={
          <>
            <Button onClick={() => onOpenChange(false)}>{t.common.cancel}</Button>
            <Button variant="primary" loading={saving} disabled={!!missing} onClick={() => void save()}>
              {t.common.save}
            </Button>
          </>
        }
      >
        <div className="flex flex-col gap-5">
          {!editing && (
            <div role="radiogroup" aria-label={t.notify.addTitle} className="grid grid-cols-2 gap-2 sm:grid-cols-4">
              {KINDS.map((k) => {
                const Icon = KIND_ICON[k]
                const on = kind === k
                return (
                  <button
                    key={k}
                    type="button"
                    role="radio"
                    aria-checked={on}
                    onClick={() => {
                      // A URL or secret typed for another kind would not fit this one.
                      if (k !== kind) (setUrl(''), setSigning(''))
                      setKind(k)
                    }}
                    className={cn(
                      'flex items-center gap-2 rounded-lg border border-border-light bg-surface-medium p-2.5 text-left sm:flex-col sm:items-start sm:p-3 transition-colors hover:bg-fill-weak',
                      on && 'border-primary bg-fill-weak shadow-[inset_0_0_0_1px_var(--primary)]',
                    )}
                  >
                    <Tile sm className={cn('size-7 rounded-[9px]', on && 'bg-surface text-title')}>
                      <Icon />
                    </Tile>
                    <span className="text-base font-medium text-title">{t.notify.kinds[k]}</span>
                  </button>
                )
              })}
            </div>
          )}
          {(kind === 'webhook' || kind === 'slack') && (
            <Field label={kind === 'slack' ? t.notify.fields.slackUrl : t.notify.fields.url} htmlFor="n-url" hint={kept(channel?.secret_last4) ?? (kind === 'slack' ? t.notify.slackHint : t.notify.webhookHint)}>
              <Input
                id="n-url"
                inputMode="url"
                {...secretInputProps}
                placeholder={kind === 'slack' ? 'https://hooks.slack.com/services/…' : 'https://example.com/hooks/berth'}
                value={url}
                onChange={(e) => setUrl(e.target.value)}
                className="font-mono"
              />
            </Field>
          )}
          {kind === 'slack' && (
            <Field label={t.notify.fields.botSigning} htmlFor="n-slack-sign" hint={editing ? t.notify.keepBotSigning : t.notify.slackSigningHint}>
              <Input id="n-slack-sign" {...secretInputProps} value={signing} onChange={(e) => setSigning(e.target.value)} className="font-mono" />
            </Field>
          )}
          {kind === 'pagerduty' && (
            <Field label={t.notify.fields.routing_key} htmlFor="n-pd-key" hint={kept(channel?.secret_last4) ?? t.notify.pagerdutyHint}>
              <Input id="n-pd-key" {...secretInputProps} value={routingKey} onChange={(e) => setRoutingKey(e.target.value)} className="font-mono" placeholder="32-char integration key" />
            </Field>
          )}
          {kind === 'ntfy' && (
            <>
              <Field label={t.notify.fields.ntfyUrl} htmlFor="n-ntfy-url" hint={editing && channel?.target ? channel.target : t.notify.ntfyHint}>
                <Input id="n-ntfy-url" inputMode="url" value={url} onChange={(e) => setUrl(e.target.value)} className="font-mono" placeholder={channel?.target || 'https://ntfy.sh/berth-alerts'} />
              </Field>
              <Field label={t.notify.fields.ntfyToken} htmlFor="n-ntfy-token" hint={kept(channel?.secret_last4)}>
                <Input id="n-ntfy-token" {...secretInputProps} value={authToken} onChange={(e) => setAuthToken(e.target.value)} className="font-mono" placeholder="tk_…" />
              </Field>
              <div className="grid gap-3 sm:grid-cols-2">
                <Field label={t.notify.fields.ntfyUsername} htmlFor="n-ntfy-user">
                  <Input id="n-ntfy-user" value={username} onChange={(e) => setUsername(e.target.value)} />
                </Field>
                <Field label={t.notify.fields.ntfyPassword} htmlFor="n-ntfy-pass">
                  <Input id="n-ntfy-pass" {...secretInputProps} value={password} onChange={(e) => setPassword(e.target.value)} />
                </Field>
              </div>
            </>
          )}
          {kind === 'gotify' && (
            <>
              <Field label={t.notify.fields.gotifyUrl} htmlFor="n-gotify-url" hint={editing && channel?.target ? channel.target : t.notify.gotifyHint}>
                <Input id="n-gotify-url" inputMode="url" value={url} onChange={(e) => setUrl(e.target.value)} className="font-mono" placeholder={channel?.target || 'https://gotify.example.com'} />
              </Field>
              <Field label={t.notify.fields.gotifyToken} htmlFor="n-gotify-token" hint={kept(channel?.secret_last4) ?? t.notify.gotifyTokenHint}>
                <Input id="n-gotify-token" {...secretInputProps} value={appToken} onChange={(e) => setAppToken(e.target.value)} className="font-mono" />
              </Field>
            </>
          )}
          {kind === 'webhook' && (
            <Field
              label={t.notify.fields.signing_secret}
              htmlFor="n-sign"
              hint={signing && signing.length < 16 ? undefined : editing ? t.notify.keepSigning : t.notify.signingHint}
              error={signing && signing.length < 16 ? t.notify.signingShort : undefined}
            >
              <div className="flex items-center gap-2">
                <Input id="n-sign" {...secretInputProps} value={signing} onChange={(e) => setSigning(e.target.value)} className="font-mono" />
                {signing ? <CopyButton value={signing} /> : null}
                <Button type="button" size="lg" onClick={() => setSigning(randomSecret())}>
                  {t.notify.generate}
                </Button>
              </div>
            </Field>
          )}
          {chat && (
            <>
              <Field
                label={t.notify.fields[`${chat}Url`]}
                htmlFor="n-url"
                hint={chatUrlBad ? undefined : kept(channel?.secret_last4) ?? t.notify[`${chat}Hint`]}
                error={chatUrlBad ? t.notify.chatUrlInvalid(CHAT_URL_EXAMPLE[chat]) : undefined}
              >
                <Input
                  id="n-url"
                  inputMode="url"
                  {...secretInputProps}
                  placeholder={CHAT_URL_EXAMPLE[chat]}
                  value={url}
                  onChange={(e) => setUrl(e.target.value)}
                  className="font-mono"
                />
              </Field>
              {(chat === 'feishu' || chat === 'dingtalk') && (
                <Field
                  label={t.notify.fields.botSigning}
                  htmlFor="n-bot-sign"
                  hint={botSigningBad ? undefined : editing ? t.notify.keepBotSigning : t.notify[`${chat}SigningHint`]}
                  error={botSigningBad ? t.notify.botSigningInvalid : undefined}
                >
                  <Input
                    id="n-bot-sign"
                    {...secretInputProps}
                    value={signing}
                    onChange={(e) => setSigning(e.target.value)}
                    className="font-mono"
                    placeholder={chat === 'dingtalk' ? 'SEC…' : undefined}
                  />
                </Field>
              )}
            </>
          )}
          {kind === 'telegram' && (
            <>
              <Field label={t.notify.fields.bot_token} htmlFor="n-token" hint={kept(channel?.secret_last4) ?? t.notify.telegramTokenHint}>
                <Input id="n-token" {...secretInputProps} value={token} onChange={(e) => setToken(e.target.value)} className="font-mono" placeholder="123456:ABC-DEF…" />
              </Field>
              <Field label={t.notify.fields.chat} htmlFor="n-chat" hint={t.notify.telegramChatHint}>
                <Input id="n-chat" value={target} onChange={(e) => setTarget(e.target.value)} className="font-mono" placeholder="-1001234567890 / @channel" />
              </Field>
              <Field label={t.notify.fields.botSigning} htmlFor="n-tg-sign" hint={editing ? t.notify.keepBotSigning : t.notify.telegramSigningHint}>
                <Input id="n-tg-sign" {...secretInputProps} value={signing} onChange={(e) => setSigning(e.target.value)} className="font-mono" />
              </Field>
              <Field label={t.notify.fields.format} hint={t.notify.formatHint}>
                <Segmented
                  value={format}
                  onChange={setFormat}
                  aria-label={t.notify.fields.format}
                  options={[
                    { value: 'text', label: t.notify.formatText },
                    { value: 'widget', label: t.notify.formatWidget },
                  ]}
                />
              </Field>
              {format === 'widget' && target.trim() && !telegramPrivateChat(target) && <Callout>{t.notify.formatGroupNote}</Callout>}
              {format === 'widget' && <TelegramWidgetPreview org={org} lang={language} />}
            </>
          )}
          {kind === 'honk' && (
            <>
              <Field label={t.notify.fields.bot_token} htmlFor="n-token" hint={kept(channel?.secret_last4) ?? t.notify.honkTokenHint}>
                <Input id="n-token" {...secretInputProps} value={token} onChange={(e) => setToken(e.target.value)} className="font-mono" placeholder="aZ3kQ9xT:Gw2K7mx…" />
              </Field>
              <Field label={t.notify.fields.format} hint={t.notify.honkFormatHint}>
                <Segmented
                  value={format}
                  onChange={setFormat}
                  aria-label={t.notify.fields.format}
                  options={[
                    { value: 'text', label: t.notify.formatText },
                    { value: 'widget', label: t.notify.formatWidget },
                  ]}
                />
              </Field>
              <details className="rounded-lg bg-fill-weak px-3.5 py-2.5" open={gateway.trim() !== HONK_DEFAULT_GATEWAY}>
                <summary className="cursor-pointer text-sm font-medium text-title">{t.notify.advanced}</summary>
                <div className="mt-3">
                  <Field label={t.notify.fields.gateway} htmlFor="n-gateway" hint={gatewayBad ? t.notify.honkGatewayBad : t.notify.honkGatewayHint}>
                    <Input id="n-gateway" value={gateway} onChange={(e) => setGateway(e.target.value)} className="font-mono" placeholder={HONK_DEFAULT_GATEWAY} />
                  </Field>
                </div>
              </details>
            </>
          )}
          {kind === 'email' && (
            <Field label={t.notify.fields.email} htmlFor="n-email" hint={t.notify.emailHint}>
              <Input id="n-email" type="email" value={target} onChange={(e) => setTarget(e.target.value)} placeholder="ops@example.com" />
            </Field>
          )}

          {interactionUrl && (
            <Field label={t.notify.interactionWebhook} hint={t.notify.interactionWebhookHint}>
              <div className="flex items-center gap-2">
                <Input readOnly value={interactionUrl} className="font-mono text-xs" onFocus={(e) => e.target.select()} />
                <CopyButton value={interactionUrl} />
              </div>
            </Field>
          )}

          {(projectsQ.data?.items.length ?? 0) > 0 && (
            <div className="flex flex-col gap-2">
              <div className="flex items-center justify-between gap-4">
                <div>
                  <div className="text-base font-medium text-title">{t.notify.projectsLabel}</div>
                  <p className="font-desc text-xs text-description">{t.notify.projectsHint}</p>
                </div>
                <label className="inline-flex shrink-0 cursor-pointer items-center gap-2 text-base text-subtitle">
                  <Switch
                    checked={allProjects}
                    onCheckedChange={(v) => {
                      setAllProjects(v)
                      if (v) setProjectIds([])
                      else if (projectIds.length === 0 && projectsQ.data?.items[0]) setProjectIds([projectsQ.data.items[0].id])
                    }}
                    aria-label={t.notify.allProjects}
                  />
                  {t.notify.allProjects}
                </label>
              </div>
              {!allProjects && (
                <div className="grid gap-0.5 rounded-lg bg-fill-weak p-1.5 sm:grid-cols-2">
                  {projectsQ.data!.items.map((p) => (
                    <label key={p.id} className="flex min-h-9 cursor-pointer items-center gap-2.5 rounded-md px-2 py-1.5 text-base text-body hover:bg-fill">
                      <Checkbox
                        checked={projectIds.includes(p.id)}
                        onChange={(ev) => setProjectIds((cur) => (ev.target.checked ? [...cur, p.id] : cur.filter((x) => x !== p.id)))}
                      />
                      <span className="truncate">{p.name}</span>
                    </label>
                  ))}
                </div>
              )}
            </div>
          )}

          <div className="flex flex-col gap-2">
            <div className="flex items-center justify-between gap-4">
              <div>
                <div className="text-base font-medium text-title">{t.notify.eventsLabel}</div>
                <p className="font-desc text-xs text-description">{t.notify.eventsHint}</p>
              </div>
              <label className="inline-flex shrink-0 cursor-pointer items-center gap-2 text-base text-subtitle">
                <Switch checked={all} onCheckedChange={(v) => setEvents(v ? [] : ['deployment.failed'])} aria-label={t.notify.allEvents} />
                {t.notify.allEvents}
              </label>
            </div>
            {!all && (
              <div className="grid gap-0.5 rounded-lg bg-fill-weak p-1.5 sm:grid-cols-2">
                {NOTIFY_EVENTS.map((e) => (
                  <label key={e} className="flex min-h-9 cursor-pointer items-center gap-2.5 rounded-md px-2 py-1.5 text-base text-body hover:bg-fill">
                    <Checkbox
                      checked={events.includes(e)}
                      onChange={(ev) => setEvents((cur) => (ev.target.checked ? [...cur, e] : cur.filter((x) => x !== e)))}
                    />
                    {t.notify.events[e]}
                  </label>
                ))}
              </div>
            )}
          </div>
          {error != null &&
            (error instanceof StaleSettingsError ? (
              <Callout tone="warn">{t.notify.changedElsewhere}</Callout>
            ) : (
              <Callout tone="danger">{errorText(t, error)}</Callout>
            ))}
        </div>
      </DialogContent>
    </Dialog>
  )
}
