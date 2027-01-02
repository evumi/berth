import { NOTIFY_EVENTS, type ChannelKind, type ChatChannelKind, type NotificationSettings, type NotifyEvent } from './types'

/** PUT /notifications replaces the whole list; this says the list changed since it was shown. */
export class StaleSettingsError extends Error {
  constructor() {
    super('notification settings changed since they were loaded')
    this.name = 'StaleSettingsError'
  }
}

const shape = (s: NotificationSettings) =>
  JSON.stringify([
    s.language,
    s.items.map((c) => [c.id, c.kind, c.target ?? '', c.secret_last4 ?? '', [...c.events].sort(), [...(c.project_ids ?? [])].sort(), c.format ?? 'text', c.updated_at]),
  ])

/** Same language and the same channels (ids, targets, secrets' last4, events, project_ids, format, last change). */
export function sameNotifySettings(a: NotificationSettings, b: NotificationSettings): boolean {
  return shape(a) === shape(b)
}

/** Alert rule events: they fire, remind and resolve, so a test picks a state. */
export const NOTIFY_ALERT_EVENTS: readonly NotifyEvent[] = [
  'container.crash_loop',
  'container.oom',
  'service.health_failing',
  'service.http_errors',
  'service.cpu_high',
  'service.memory_high',
  'service.otel_error_rate',
  'service.otel_p95_latency',
  'service.otel_dropped',
  'service.autoscale_blocked',
  'service.autoscale_at_max',
  'service.error_new',
  'service.error_spike',
  'uptime.down',
  'node.disk_high',
  'node.unreachable',
  'node.flapping',
  'mesh.control_down',
  'mesh.version_conflict',
  'mesh.cert_expiring',
  'mesh.api_key_expiring',
  'mesh.upgrade_failed',
  'service.edge_no_backend',
  'service.waf_ban',
  'storage.member_offline',
  'storage.no_quorum',
  'storage.no_leader',
  'storage.repair_unrecoverable',
  'storage.disk_low',
  'storage.amplification',
]

export const isAlertEvent = (e: string) => (NOTIFY_ALERT_EVENTS as readonly string[]).includes(e)

/** The event a test starts with: the channel's first subscription, else a failed deploy. */
export function defaultTestEvent(events: string[]): NotifyEvent {
  const first = events.find((e) => (NOTIFY_EVENTS as readonly string[]).includes(e))
  return (first as NotifyEvent | undefined) ?? 'deployment.failed'
}

/** The chat platform kinds, in the order the kind picker shows them after the original four. */
export const CHAT_KINDS: readonly ChatChannelKind[] = ['discord', 'feishu', 'dingtalk', 'wecom']

export const isChatKind = (k: ChannelKind): k is ChatChannelKind => (CHAT_KINDS as readonly string[]).includes(k)

/** On-call / push channel kinds added after the original channels. */
export const ONCALL_KINDS: readonly ChannelKind[] = ['pagerduty', 'ntfy', 'gotify']

/** Kinds that support native interactive approval buttons + interaction webhooks. */
export const interactiveApprovalKind = (k: ChannelKind) => k === 'telegram' || k === 'slack' || k === 'feishu'

/** Kinds that take an optional bot signing secret from the platform. */
export const signedChatKind = (k: ChannelKind) => k === 'feishu' || k === 'dingtalk' || k === 'telegram' || k === 'slack'

/** What a valid webhook URL looks like, for placeholders and error messages. */
export const CHAT_URL_EXAMPLE: Record<ChatChannelKind, string> = {
  discord: 'https://discord.com/api/webhooks/…/…',
  feishu: 'https://open.feishu.cn/open-apis/bot/v2/hook/…',
  dingtalk: 'https://oapi.dingtalk.com/robot/send?access_token=…',
  wecom: 'https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=…',
}

const CHAT_HOSTS: Record<ChatChannelKind, string[]> = {
  discord: ['discord.com', 'discordapp.com', 'canary.discord.com', 'ptb.discord.com'],
  feishu: ['open.feishu.cn', 'open.larksuite.com'],
  dingtalk: ['oapi.dingtalk.com'],
  wecom: ['qyapi.weixin.qq.com'],
}

/**
 * Mirrors the server's check (internal/panel/notify/chat.go) so a pasted URL of the wrong kind is
 * flagged before saving: https on the platform's host, its webhook path and token parameter.
 */
export function validChatUrl(kind: ChatChannelKind, raw: string): boolean {
  let u: URL
  try {
    u = new URL(raw.trim())
  } catch {
    return false
  }
  if (u.protocol !== 'https:' || u.username || u.password || u.hash || (u.port && u.port !== '443')) return false
  if (!CHAT_HOSTS[kind].includes(u.hostname.toLowerCase())) return false
  const params = [...u.searchParams.keys()]
  const only = (name: string) => params.length === 1 && params[0] === name && !!u.searchParams.get(name)
  switch (kind) {
    case 'discord': {
      let p = u.pathname.replace(/^\/+|\/+$/g, '').split('/')
      if (p.length === 5 && p[0] === 'api' && p[1]!.startsWith('v')) p = [p[0], ...p.slice(2)]
      return p.length === 4 && p[0] === 'api' && p[1] === 'webhooks' && !!p[2] && !!p[3] && params.every((k) => k === 'thread_id')
    }
    case 'feishu': {
      const prefix = '/open-apis/bot/v2/hook/'
      const tok = u.pathname.startsWith(prefix) ? u.pathname.slice(prefix.length) : ''
      return !!tok && !tok.includes('/') && params.length === 0
    }
    case 'dingtalk':
      return u.pathname === '/robot/send' && only('access_token')
    case 'wecom':
      return u.pathname === '/cgi-bin/webhook/send' && only('key')
  }
}

/** Telegram draws widgets only in a private chat with the bot: a user's positive numeric id. */
export const telegramPrivateChat = (target: string) => /^[1-9][0-9]{0,18}$/.test(target.trim())

/** A Feishu or DingTalk signing secret: 8–256 characters, no whitespace. */
export const validBotSecret = (s: string) => s.length >= 8 && s.length <= 256 && !/\s/.test(s)

/** The Honk gateway used when a channel names none (the server applies the same default). */
export const HONK_DEFAULT_GATEWAY = 'https://honk.evumi.dev'

/** A gateway override is an https origin without credentials, path or query. */
export function validHonkGateway(raw: string): boolean {
  try {
    const u = new URL(raw)
    return u.protocol === 'https:' && !u.username && !u.password && !u.search && !u.hash && u.pathname.replace(/\/+$/, '') === ''
  } catch {
    return false
  }
}
