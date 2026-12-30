---
nav: Notifications
summary: Get a message when a deployment fails, a site breaks or a certificate is about to expire. How to connect Slack, Telegram, Discord, Feishu, DingTalk, WeCom, email and more, choose what you receive, and approve releases from chat
---
# Notification channels

When a deployment fails, a site has errors, a server goes offline or a certificate is about to expire, Berth can message you right away in your chat tool or by email.

```diagram:sequence
title: How you find out about a problem
actors: Server | Berth panel | Slack, Feishu, ... | You
Server -> Berth panel: A program keeps crashing
Berth panel -> Berth panel: See which channels want this
Berth panel -> Slack, Feishu, ...: Send the alert
Slack, Feishu, ... --> You: Message on your phone
Server -> Berth panel: The program recovered
Berth panel -> Slack, Feishu, ...: Send "resolved"
note: If sending fails, it is tried up to 3 times
```

## Add a channel {#add}

An organization owner does this:

1. Open **Settings → Notifications** and select **Add channel**.
2. Choose the type, get the address or token as [described below](#channels), and enter it.
3. Choose which events to send. None selected means all.
4. Save, select **Send test**, and check that it arrives.

An organization can have up to 20 channels. Addresses and tokens are stored encrypted, and afterwards only the last 4 characters are visible.

## Where to get the address {#channels}

:::tabs Choose a tool
### Feishu

1. Open the group's settings → **Bots** → **Add bot** → **Custom bot**.
2. Copy the webhook address into Berth.
3. If you turned on **signature verification**, enter that secret as the signing secret too.

Lark works the same way.

### DingTalk

1. Open the group's settings → **Bots** → **Add bot** → **Custom**.
2. Choose signing as the security setting and copy the secret that starts with `SEC`.
3. Enter both the webhook address and the secret in Berth.

### WeCom

1. In the group chat open **···** at the top right → **Group bots** → **Add bot**.
2. Copy the webhook address into Berth.

### Slack

1. Create an **Incoming Webhook** in a Slack app and choose the channel.
2. Copy the address that starts with `https://hooks.slack.com/` into Berth.

### Discord

1. Open the channel's settings → **Integrations** → **Webhooks** → **New Webhook**.
2. Select **Copy Webhook URL** and enter it in Berth.

### Telegram

1. Create a bot with **@BotFather** to get a bot token.
2. Send the bot a message first, or add it to your group or channel.
3. Enter the bot token and chat ID in Berth. For a channel you can use `@channelname`.

### Email

Enter the recipient's address. A platform administrator must have set up email delivery (Resend or SMTP) first.

### Others

- **PagerDuty**: enter an Events API v2 routing key. The incident closes by itself when the alert resolves.
- **ntfy**: enter the full topic address, such as `https://ntfy.sh/my-alerts`.
- **Gotify**: enter your Gotify address and an app token.
- **Honk**: create a bot in the Honk app and enter its bot token.
- **Your own program**: choose Webhook and see [send to your own program](#webhook).
:::

## Receive only what matters {#filter}

Receiving everything soon turns into noise. What works for most teams:

- One channel for whoever is on call, with only failures and alerts selected.
- One channel per project team, limited with the **Projects filter**.
- A separate group for successful deployments.

Each channel can also use its own language, English or Chinese.

## Quiet for a while {#silences}

| Situation | What to do |
|---|---|
| You know about it and are on it | Acknowledge it under **Alerts**, in the list of incidents. You get no more reminders, but still hear when it resolves |
| Planned maintenance | Add a silence under **Alerts** for a period of time, for one project or service if you like. Alerts are still recorded, just not sent |

```bash
berth alert silences
berth alert incident-ack --incident inc_example
```

## Approve releases from chat {#silences-chatops}

If production releases need approval, you can approve or reject them with a button in Telegram, Slack or Feishu, without opening the panel.

1. Enter the **ChatOps interaction callback URL** from the channel's settings in the chat platform's bot settings. Also enter the **signing secret** for this channel in Berth, because clicks are refused without it. For Slack it is the app's Signing Secret, for Telegram the `secret_token` you used when setting the webhook.
2. Each approver gets a one-time pairing code under **Linked chat accounts** on their **Account** page and sends it to the bot within 10 minutes.

On every click, Berth checks whether that person may approve right now. Nothing happens for someone who is not linked or not allowed.

## Status cards {#cards}

Honk and Telegram can show messages as **cards**. Each deployment has a single card that changes from "Deploying" to "Live" or "Failed", so it does not flood the chat.

```diagram:honk-card-styles
A card has five states:
- Deploying: blue
- Live or resolved: green
- Failed or alert: red, with the reason and how far over the limit
- Certificate or Git token about to expire: orange
- Cancelled: grey
```

Telegram shows cards only in a private chat with the bot. Groups and channels receive plain text.

## Change the text yourself {#templates-reliability}

With [JavaScript extensions](/docs/platform/plugins#moe) on, an organization owner can write a script under **Settings → Notifications → Custom template** that rewrites the title and text. If the script fails, the built-in text is sent, so nothing is lost.

## If a message does not arrive {#troubleshooting}

1. Select **Send test** and look at the error it returns.
2. Check that the channel includes this event and is not limited to other projects.
3. Check whether a silence is active, or the alert was already acknowledged.
4. Check that the rule is on under **Alerts → Rules**. The OTel rules are off by default.
5. A signature error from DingTalk or Feishu usually means the secret is missing or wrong.

## Send to your own program {#webhook}

Choose the **Webhook** type and enter an HTTPS address and a signing secret of at least 16 characters. Berth sends JSON with `POST`:

```json
{
  "event": "service.otel_error_rate",
  "org_id": "org_example",
  "project": "shop",
  "service": "checkout-api",
  "service_id": "svc_example",
  "environment": "production",
  "state": "firing",
  "incident_id": "inc_example",
  "value": 16.7,
  "threshold": 5.0,
  "title": "Alert firing: shop / checkout-api",
  "message": "OTel error rate 16.7% is above the threshold 5.0%",
  "at": "2026-12-01T10:30:00Z"
}
```

Always check the signature to be sure the message is from Berth. Compute it over the **raw content** you received, not over parsed and re-encoded JSON:

```js
import crypto from 'node:crypto'

export function verify(rawBody, headers, secret) {
  const ts = headers['x-berth-timestamp'] || ''
  const sig = headers['x-berth-signature'] || ''
  if (!/^\d+$/.test(ts) || Math.abs(Date.now() / 1000 - Number(ts)) > 300) return false
  const want = 'sha256=' + crypto.createHmac('sha256', secret).update(`${ts}.`).update(rawBody).digest('hex')
  return sig.length === want.length && crypto.timingSafeEqual(Buffer.from(sig), Buffer.from(want))
}
```

Test messages carry `X-Berth-Test: 1`, and your program should ignore them. All headers are described under [X-Berth headers](/docs/apps/headers#webhooks).

After a `429` or `5xx` answer Berth tries again, 3 times in total, and waits up to 10 seconds each time. The address cannot be a private IP, and redirects are not followed.

## All events {#events}

| Group | Event | When it is sent |
|---|---|---|
| Deployments | `deployment.live` | A deployment went live |
| Deployments | `deployment.failed` | A deployment failed |
| Deployments | `deployment.release_control` | A release was frozen or overridden |
| Approvals | `release.approval_requested` | A release is waiting for approval |
| Approvals | `release.approved` | A release was approved |
| Approvals | `release.rejected` | A release was rejected |
| Programs | `container.crash_loop` | A program keeps crashing |
| Programs | `container.oom` | It was stopped for running out of memory |
| Programs | `service.health_failing` | Health checks fail |
| Programs | `service.http_errors` | Too many 5xx errors |
| Programs | `service.cpu_high` | CPU is close to its limit |
| Programs | `service.memory_high` | Memory is close to its limit |
| Programs | `service.autoscale_blocked` | Autoscaling is blocked |
| Programs | `service.autoscale_at_max` | Copies stay at the maximum |
| Programs | `uptime.down` | A monitored address is down |
| OTel | `service.otel_error_rate` | The error rate is too high |
| OTel | `service.otel_p95_latency` | Responses got slow |
| OTel | `service.otel_dropped` | Data is being dropped |
| OTel | `service.error_new` | A new error appeared |
| OTel | `service.error_spike` | Errors rose suddenly |
| Servers | `node.offline` | A server is offline |
| Servers | `node.unreachable` | A server cannot be reached |
| Servers | `node.flapping` | A server keeps disconnecting |
| Servers | `mesh.control_down` | The mesh control plane is down |
| Servers | `mesh.version_conflict` | Mesh versions conflict |
| Servers | `mesh.cert_expiring` | The mesh certificate is about to expire |
| Servers | `mesh.api_key_expiring` | The mesh API key is about to expire |
| Servers | `mesh.upgrade_failed` | A mesh upgrade failed |
| Servers | `node.disk_high` | A disk is filling up |
| Servers | `service.edge_no_backend` | The ingress cannot reach your program |
| Certificates and backups | `certificate.expiring` | A certificate is about to expire |
| Certificates and backups | `certificate.failed` | A certificate could not be issued |
| Certificates and backups | `git.token_expiring` | A Git token is about to expire |
| Certificates and backups | `backup.failed` | A backup failed |
| Certificates and backups | `database.pitr_lag` | Database archiving is behind |
| Object storage | `storage.member_offline` | A member is offline |
| Object storage | `storage.no_quorum` | Most members are unavailable |
| Object storage | `storage.no_leader` | There is no leader |
| Object storage | `storage.repair_unrecoverable` | A file cannot be repaired |
| Object storage | `storage.disk_low` | Disk space is low |
| Object storage | `storage.amplification` | Usage grew abnormally |

## Common commands {#cli}

```bash
berth org notifications
berth org notifications-test --channel nch_example --event deployment.failed
```

Be careful when you change channels from the command line: [`org notifications-set`](/docs/commands/org-notifications-set) **replaces all channels** rather than adding one.
