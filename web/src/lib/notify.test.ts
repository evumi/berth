import { describe, expect, it } from 'vitest'
import type { NotificationSettings } from './types'
import { CHAT_URL_EXAMPLE, defaultTestEvent, isAlertEvent, isChatKind, sameNotifySettings, signedChatKind, telegramPrivateChat, validBotSecret, validChatUrl } from './notify'

const base: NotificationSettings = {
  language: 'zh',
  items: [
    { id: 'nch_1', kind: 'webhook', secret_last4: 'abcd', events: ['deployment.failed', 'node.offline'], created_at: 't0', updated_at: 't1' },
    { id: 'nch_2', kind: 'email', target: 'ops@example.com', events: [], created_at: 't0', updated_at: 't1' },
  ],
}
const clone = (): NotificationSettings => JSON.parse(JSON.stringify(base))

describe('sameNotifySettings', () => {
  it('equal copies are the same, event order does not matter', () => {
    const b = clone()
    b.items[0]!.events.reverse()
    expect(sameNotifySettings(base, b)).toBe(true)
  })
  it.each([
    ['language', (s: NotificationSettings) => void (s.language = 'en')],
    ['a channel added', (s: NotificationSettings) => void s.items.push({ ...s.items[1]!, id: 'nch_3' })],
    ['a channel removed', (s: NotificationSettings) => void s.items.pop()],
    ['events', (s: NotificationSettings) => void s.items[1]!.events.push('backup.failed')],
    ['a rotated secret', (s: NotificationSettings) => void (s.items[0]!.secret_last4 = 'wxyz')],
    ['an edit that changed nothing visible', (s: NotificationSettings) => void (s.items[0]!.updated_at = 't2')],
    ['a telegram channel switched to widget cards', (s: NotificationSettings) => void (s.items[0]!.format = 'widget')],
  ])('%s is a change', (_name, mutate) => {
    const b = clone()
    mutate(b)
    expect(sameNotifySettings(base, b)).toBe(false)
  })
})

describe('validChatUrl', () => {
  it.each([
    ['discord', 'https://discord.com/api/webhooks/123/tok-ABCD'],
    ['discord', 'https://discordapp.com/api/webhooks/123/tok'],
    ['discord', 'https://discord.com/api/v10/webhooks/123/tok?thread_id=9'],
    ['feishu', 'https://open.feishu.cn/open-apis/bot/v2/hook/abc-123'],
    ['feishu', 'https://open.larksuite.com/open-apis/bot/v2/hook/abc'],
    ['dingtalk', 'https://oapi.dingtalk.com/robot/send?access_token=abc'],
    ['wecom', 'https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=abc'],
  ] as const)('%s accepts %s', (kind, url) => {
    expect(validChatUrl(kind, url)).toBe(true)
  })
  it.each([
    ['discord', 'http://discord.com/api/webhooks/123/tok'],
    ['discord', 'https://discord.com.evil.example/api/webhooks/123/tok'],
    ['discord', 'https://u:p@discord.com/api/webhooks/123/tok'],
    ['discord', 'https://discord.com:8443/api/webhooks/123/tok'],
    ['discord', 'https://discord.com/api/webhooks/123'],
    ['discord', 'https://discord.com/api/webhooks/123/tok?wait=true'],
    ['discord', 'not a url'],
    ['feishu', 'https://open.feishu.cn/open-apis/bot/v2/hook/'],
    ['feishu', 'https://oapi.dingtalk.com/robot/send?access_token=abc'],
    ['dingtalk', 'https://oapi.dingtalk.com/robot/send'],
    ['dingtalk', 'https://oapi.dingtalk.com/robot/send?access_token=abc&sign=x'],
    ['wecom', 'https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=abc#x'],
    ['wecom', 'https://qyapi.weixin.qq.com/cgi-bin/webhook/send?token=abc'],
  ] as const)('%s rejects %s', (kind, url) => {
    expect(validChatUrl(kind, url)).toBe(false)
  })
  it('examples name the right host', () => {
    for (const ex of Object.values(CHAT_URL_EXAMPLE)) expect(ex).toMatch(/^https:\/\//)
    expect(CHAT_URL_EXAMPLE.wecom).toContain('qyapi.weixin.qq.com')
  })
})

describe('chat kind helpers', () => {
  it('classifies kinds', () => {
    expect(isChatKind('discord')).toBe(true)
    expect(isChatKind('slack')).toBe(false)
    expect(signedChatKind('feishu') && signedChatKind('dingtalk')).toBe(true)
    expect(signedChatKind('wecom') || signedChatKind('webhook')).toBe(false)
  })
  it('checks bot signing secrets', () => {
    expect(validBotSecret('SEC0123456789')).toBe(true)
    expect(validBotSecret('short')).toBe(false)
    expect(validBotSecret('has a space')).toBe(false)
    expect(validBotSecret('x'.repeat(257))).toBe(false)
  })
})

describe('telegramPrivateChat', () => {
  it.each([
    ['424242', true],
    [' 424242 ', true],
    ['-1001234567890', false],
    ['-42', false],
    ['@ops_channel', false],
    ['0', false],
    ['', false],
  ])('%s → %s', (target, want) => expect(telegramPrivateChat(target)).toBe(want))
})

describe('test notifications', () => {
  it('starts from the first subscribed event', () => {
    expect(defaultTestEvent([])).toBe('deployment.failed')
    expect(defaultTestEvent(['nope', 'uptime.down'])).toBe('uptime.down')
  })
  it('knows which events have alert states', () => {
    expect(isAlertEvent('service.http_errors')).toBe(true)
    expect(isAlertEvent('service.otel_error_rate')).toBe(true)
    expect(isAlertEvent('service.otel_p95_latency')).toBe(true)
    expect(isAlertEvent('service.otel_dropped')).toBe(true)
    expect(isAlertEvent('service.error_new')).toBe(true)
    expect(isAlertEvent('service.error_spike')).toBe(true)
    expect(isAlertEvent('mesh.cert_expiring')).toBe(true)
    expect(isAlertEvent('deployment.live')).toBe(false)
    expect(isAlertEvent('node.offline')).toBe(false)
  })
})
