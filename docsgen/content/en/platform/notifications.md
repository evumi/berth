---
nav: Notifications
summary: Configure Berth's 10 built-in notification channels (including PagerDuty), Honk & Telegram widget card styles, ChatOps release approvals, alert silences, signed webhooks, all 33 events, and custom templates.
---

# Notifications & Honk Card Styles

Berth delivers deployment outcomes, release approvals, certificate warnings, node outages, backup failures, and runtime/OTel/error-tracking alerts per organization. Each organization can configure up to **20 notification channels**, pick a notification language (`zh` or `en`), optionally scope each channel to specific `project_ids`, and subscribe per channel to all or a subset of events. Channel secrets (webhook URLs, signing keys, bot tokens, routing keys) are sealed with the organization DEK and shown only as `last4`; service variable values never enter notifications.

## Ten built-in channels {#channels}

Configure channels in **Org Settings → Notifications** (`/o/$org/settings/notifications`) or via CLI ([org notifications-set](/docs/commands/org-notifications-set)), and verify any saved channel immediately with **Send test**:

| Channel (`kind`) | Required Fields | Rendering & Security |
|---|---|---|
| `webhook` | `url` + `signing_secret` (≥ 16 chars) | Structured JSON + `X-Berth-Signature` HMAC-SHA256; host change requires re-entering secret |
| `honk` | `bot_token` + optional gateway `target` | Plain text or built-in **Widget card** updated in place by subject `id` |
| `telegram` | `bot_token` + `target` (`chat_id` / `@channel`) | Private chats get Bot API 10.4 **Widget cards** edited in place; groups/channels get plain text; supports ChatOps approval buttons |
| `slack` | `url` (`hooks.slack.com`) | Incoming webhook payload (`*title*` + message text); supports ChatOps approval buttons |
| `discord` | `url` (`discord.com` webhook, optional `thread_id`) | Color-coded Embed card with mentions disabled so names never ping `@everyone`; supports ChatOps approval buttons |
| `feishu` | `url` (`open.feishu.cn` / `open.larksuite.com`) + optional secret | Wide-screen interactive card with optional `FeishuSign`; supports ChatOps approval buttons |
| `dingtalk` | `url` (`oapi.dingtalk.com`) + optional secret (`SEC…`) | Colored Markdown heading with optional millisecond `DingTalkSign` |
| `wecom` | `url` (`qyapi.weixin.qq.com`) | Colored Markdown (4096-byte cap), automatic retry on rate-limit code `45009` |
| `pagerduty` | `routing_key` (Events API v2 integration key) | Maps alert firing/resolved transitions to PagerDuty `trigger` / `resolve` events using a stable `dedup_key` |
| `email` | `target` (single email; requires platform Resend or SMTP mail settings) | Renders both plain-text and responsive HTML templates |

Official provider webhook URL formats (validated on host, path, and query parameters to prevent SSRF):

```text
discord  : https://discord.com/api/webhooks/<id>/<token>       (optional ?thread_id=...)
feishu   : https://open.feishu.cn/open-apis/bot/v2/hook/<token> (or open.larksuite.com)
dingtalk : https://oapi.dingtalk.com/robot/send?access_token=<token>
wecom    : https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=<key>
honk     : default gateway https://honk.evumi.dev (bot_token format <bot-id>:<secret>)
```

> Changing a webhook host or Honk gateway requires re-entering the corresponding secret so stored credentials can never be redirected to a different host.

## Honk channel & Widget card styles {#honk}

[Honk](https://github.com/evumi/honk) is a lightweight Telegram-style push gateway supported natively by Berth. Switching a Honk channel to `format: "widget"` delivers rich structured cards that update in place as deployments or alerts transition.

### 1. Configuration fields

- **Bot token (`bot_token`)**: issued by the Honk app in `<bot-id>:<secret>` format (secret ≥ 8 chars, no whitespace or path separators).
- **Format (`format`)**:
  - `text`: plain push message with a tap-through panel `url`;
  - `widget`: inline-styled HTML card + compact `data` payload with automatic in-place updates.
- **Custom gateway (`target`, optional)**: defaults to `https://honk.evumi.dev`. Self-hosted gateways must be an `https://<host>` origin with no path, query, or embedded credentials.

### 2. Live Honk card styles (all 5 tones)

Switch tabs below to inspect the exact built-in Honk card layout, threshold meter bar, left-bordered reason block, and delivery metadata across all 5 tones:

```diagram:honk-card-styles
Honk widget card supports 5 tones:
- run  (#027fff ↻) : Deploying, level=passive, id=deployment:<id>
- ok   (#00b489 ✓) : Live / Resolved, replaces prior card in place
- bad  (#f54b45 !) : Failed / Alert firing, level=timeSensitive, threshold meter + reason callout
- warn (#ff8e1d !) : Expiring certificate or Git token warning
- info (#8e8e93 –) : Cancelled / Closed neutral state
```

### 3. Card protocol, limits & in-place updates

Berth posts JSON to `<gateway>/bot<bot_token>/sendMessage` (`internal/panel/notify/honk.go`) with these exact guarantees:

| Rule / Field | Specification |
|---|---|
| `html` & `data` | Inline `style` only (no `<style>`, `<script>`, or `<svg>`); `{{key}}` slots interpolate text/styles/hrefs and `x* = "none"` hides absent sections |
| 1 KB data budget | `honkCardData` trims fields cleanly to stay within Honk's **1024-byte** `data` cap; ID values (`^[a-z]+_\w+$`) automatically render in monospace |
| Theme tokens | Text, hint, and separator colors reference `--tg-theme-text-color`, `--tg-theme-hint-color`, and `--tg-theme-section-separator-color` for both light and dark bubbles |
| Push urgency (`level`) | `deployment.running` sends `passive` (silent); failures, firing alerts, and reminders send `timeSensitive` |
| In-place replacement (`id`) | Deployments key on `deployment:<deployment_id>`, alerts on `incident:<incident_id>` so Deploying → Live/Failed/Cancelled updates a single bubble |
| Auto-scaled meter (`m`) | When both observed value and threshold are under `50%`, the bar scales to `2 × max(value, threshold)` with a vertical tick mark at the threshold |

**Example JSON sent to Honk (`format: "widget"`)**:

```json
{
  "title": "Alert firing: shop / checkout-api",
  "body": "OTel error rate reached 16.7% over 5 min (threshold 5.0%)",
  "level": "timeSensitive",
  "url": "https://berth.example.com/o/org_xxx/alerts",
  "id": "incident:inc_9k2m4p8x1q7v",
  "html": "<inline-styled card template>",
  "data": {
    "c": "#f54b45",
    "k": "rgba(245,75,69,.14)",
    "s": "#e5484d",
    "g": "!",
    "b": "Firing",
    "h": "shop / checkout-api",
    "e": "OTel error rate · production",
    "k0": "Window",
    "v0": "5 min",
    "ma": "16.7%",
    "mb": "Threshold 5.0%",
    "mp": "50.0",
    "mq": "15.0",
    "u": "https://berth.example.com/o/org_xxx/alerts",
    "uc": "Inspect incident in Berth"
  }
}
```

### 4. Telegram widget differences

Telegram channels with `format: "widget"` share the same 5-tone card lifecycle:
- Only **private chats** (positive numeric `chat_id`) receive Bot API 10.4 QuickJS HTML widgets; groups (negative IDs) and `@channels` fall back to plain text.
- Because Telegram message edits do not notify, attention-worthy transitions (failures, reminders) update the card and post a compact one-line reply so mobile alerts still fire.

## Signed webhooks & verification {#webhook}

`webhook` channels send `POST` requests with `Content-Type: application/json`, `User-Agent: Berth-Notifications/1`, and:

- `X-Berth-Event`: event kind (e.g. `deployment.failed`, `service.otel_error_rate`)
- `X-Berth-Timestamp`: Unix timestamp in seconds
- `X-Berth-Signature`: `sha256=<hex>`, HMAC-SHA256 over **`<timestamp>.<raw body bytes>`** keyed with `signing_secret`
- `X-Berth-Test`: `1` on test deliveries (alongside `"test": true` in JSON; receivers should skip side effects)

```json
{
  "event": "service.otel_error_rate",
  "org_id": "org_xxx",
  "project": "shop",
  "service": "checkout-api",
  "service_id": "svc_xxx",
  "environment": "production",
  "state": "firing",
  "incident_id": "inc_9k2m4p8x1q7v",
  "rule_id": "alr_xxx",
  "value": 16.7,
  "threshold": 5.0,
  "title": "Alert firing: shop / checkout-api",
  "message": "OTel error rate 16.7% exceeded threshold 5.0%",
  "at": "2026-12-01T10:30:00Z"
}
```

**Node.js signature verification**:

```javascript
import crypto from 'node:crypto'

export function verifyBerthNotification(rawBody, headers, secret) {
  const ts = headers['x-berth-timestamp'] || ''
  const sig = headers['x-berth-signature'] || ''
  if (Math.abs(Date.now() / 1000 - Number(ts)) > 300) return false
  const expected =
    'sha256=' +
    crypto.createHmac('sha256', secret).update(`${ts}.`).update(rawBody).digest('hex')
  return sig.length === expected.length &&
    crypto.timingSafeEqual(Buffer.from(sig), Buffer.from(expected))
}
```

## Feishu & DingTalk signing {#chat-signing}

- **Feishu / Lark (optional `signing_secret`)**: adds `timestamp` (Unix seconds) and `sign = base64(HMAC-SHA256(key = "<timestamp>\n<secret>", msg = ""))` to the JSON body.
- **DingTalk (optional `signing_secret`)**: appends `timestamp` (Unix milliseconds) and `sign = urlencode(base64(HMAC-SHA256(key = secret, msg = "<timestamp>\n<secret>")))` to the webhook query string.

## Subscribable events {#events}

An empty `events` array subscribes to **all 33 events**; otherwise select any subset:

| Group | Event Kinds (`event`) | Description |
|---|---|---|
| Deployments & releases | `deployment.live`, `deployment.failed`, `deployment.release_control`, `release.approval_requested`, `release.approved`, `release.rejected` | Live/failed deploys, production freeze/override phases, and interactive approval lifecycle |
| Certs & Git tokens | `certificate.expiring`, `certificate.failed`, `git.token_expiring` | TLS expiry/issuance errors and GitLab/Gitea token expiration warnings |
| Nodes & backups | `node.offline`, `backup.failed`, `database.pitr_lag` | Node disconnects, failed backups, and database PITR archive lag/gaps |
| Runtime & autoscale alerts | `container.crash_loop`, `container.oom`, `service.health_failing`, `service.http_errors`, `service.cpu_high`, `service.memory_high`, `service.autoscale_blocked`, `service.autoscale_at_max`, `node.disk_high`, `uptime.down` | Full `firing` / `reminder` / `resolved` incident lifecycle |
| OTel & Error Tracking alerts | `service.otel_error_rate`, `service.otel_p95_latency`, `service.otel_dropped`, `service.error_new`, `service.error_spike` | Evaluated directly on built-in [OpenTelemetry (OTel)](/docs/platform/otel) metrics and error issues |
| Storage cluster alerts | `storage.member_offline`, `storage.no_quorum`, `storage.no_leader`, `storage.repair_unrecoverable`, `storage.disk_low`, `storage.amplification` | Multi-node object storage quorum, replication, and capacity alerts |

> **Card-only transitions**: `deployment.running`, `deployment.cancelled`, `deployment.interrupted`, and alert state `closed` exist solely to keep Honk and Telegram widget cards accurate and never spam text channels, webhooks, or templates.

## Alert silences & ChatOps approvals {#silences-chatops}

- **Acknowledge an alert**: under **Alerts → Incidents**, acknowledge a single firing alert (or CLI [alert incident-ack](/docs/commands/alert-incident-ack)) to say you know about it. It leaves the firing list and counts and sends no more reminders, but it is not resolved: the record and the rule stay, and the resolved notice is still sent when it really recovers. An acknowledged unstable node connection (`node.flapping`) alerts again when a new unclean drop arrives and the count is still at the threshold.
- **Alert silences**: suppress outbound alert notifications during maintenance windows (scoped optionally by alert kind, project, service, or environment) while continuing to record incidents (`silenced: true`). Manage via **Alerts → Silences** or CLI ([alert silences](/docs/commands/alert-silences), [alert silence-create](/docs/commands/alert-silence-create)).
- **ChatOps release approvals**: pair your chat account under **Account → Chat identities** (Telegram, Slack, Feishu, Discord) so policy-authorized approvers can approve or reject held production releases directly from interactive notification cards; callbacks verify native provider signatures and enforce the paired Berth user's live project role and release policy.

## Custom templates & delivery guarantees {#templates-reliability}

- **Programmable JS templates (owners)**: with `berth-moe` enabled ([Platform Plugins](/docs/platform/plugins)), bind an immutable template script under **Settings → Notifications → Templates** or via [script notification-create](/docs/commands/script-notification-create) / [script notification-bind](/docs/commands/script-notification-bind) to customize `title` and `message` across channels without exposing channel secrets.
- **Retries & SSRF protection**: 10 s timeout per attempt, redirects disabled, private/loopback addresses refused by default; automatic exponential backoff (**up to 3 attempts**, 2 s base) on HTTP `429`/`5xx` and provider rate-limit codes (Feishu `11232`, DingTalk `130101`, WeCom `45009`); all error messages scrub URLs, tokens, and signing secrets before logging.

## CLI commands {#cli}

- List notification channels: [berth org notifications](/docs/commands/org-notifications)
- Replace channels & language: [berth org notifications-set](/docs/commands/org-notifications-set)
- Send a synthetic test event: [berth org notifications-test](/docs/commands/org-notifications-test)
- Manage notification template scripts: [script notification-list](/docs/commands/script-notification-list), [script notification-test](/docs/commands/script-notification-test)
