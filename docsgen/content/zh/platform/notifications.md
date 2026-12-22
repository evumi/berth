---
nav: 通知渠道
summary: 10 种内置通知渠道（含 PagerDuty）配置指南、Honk/Telegram Widget 卡片样式、ChatOps 交互审批、告警静默、Webhook 验签、33 种事件列表及自定义模板。
---

# 通知渠道与 Honk 卡片样式

Berth 在组织维度统一管理部署结果、发布审批、证书到期、节点离线、数据库备份与运行时/OTel/错误追踪告警通知。每个组织最多可配置 **20 个通知渠道**，支持独立选择消息语言（`zh` / `en`）、按 `project_ids` 缩小到指定项目范围与订阅事件子集；所有渠道密钥（Webhook URL、签名密钥、Bot Token、Routing Key）均使用组织 DEK 加密存储，接口与页面仅回显末尾 `last4`，绝不包含业务环境变量值。

## 十种内置通知渠道 {#channels}

在控制台 **组织设置 → 通知**（`/o/$org/settings/notifications`）或 CLI（[org notifications-set](/docs/commands/org-notifications-set)）中均可配置以下 10 类渠道，并在保存后通过「发送测试」立即验证连通性：

| 渠道 (`kind`) | 必填配置 | 渲染格式与安全校验 |
|---|---|---|
| `webhook` | `url` + `signing_secret`（≥ 16 位） | 结构化 JSON + `X-Berth-Signature` 验签；改 Host 需重填密钥 |
| `honk` | `bot_token` + 可选网关 `target` | 支持纯文本与内置 **Widget 卡片**，按主体 `id` 原地刷新 |
| `telegram` | `bot_token` + `target`（`chat_id` / `@channel`） | 私聊渲染 Bot API 10.4 **Widget 卡片**；群组/频道降级纯文本；支持 ChatOps 交互审批 |
| `slack` | `url`（`hooks.slack.com`） | 发送 `*title*` + 正文标准 Incoming Webhook 文本；支持 ChatOps 交互审批 |
| `discord` | `url`（`discord.com` Webhook，可选 `thread_id`） | 按事件着色 Embed 卡片，禁 `@everyone` 误触发；支持 ChatOps 交互审批 |
| `feishu` | `url`（`open.feishu.cn` / `open.larksuite.com`）+ 可选密钥 | 宽屏 Interactive 卡片；配置密钥自动附加 `FeishuSign`；支持 ChatOps 交互审批 |
| `dingtalk` | `url`（`oapi.dingtalk.com`）+ 可选密钥（`SEC…`） | 彩色标题 Markdown；配置密钥自动附加 `DingTalkSign` |
| `wecom` | `url`（`qyapi.weixin.qq.com`） | 彩色标题 Markdown（4096 字节上限），`45009` 限流自动重试 |
| `pagerduty` | `routing_key`（Events API v2 集成密钥） | 按稳定 `dedup_key` 将告警触发与恢复自动映射为 PagerDuty `trigger` / `resolve` 事件 |
| `email` | `target`（单个收件邮箱，需平台已配置 Resend 或 SMTP 邮件服务） | 自动生成纯文本与响应式 HTML 双版本邮件 |

各平台官方 Webhook URL 格式白名单（校验域名、路径与参数，防止探测内网）：

```text
discord  : https://discord.com/api/webhooks/<id>/<token>       (可选 ?thread_id=...)
feishu   : https://open.feishu.cn/open-apis/bot/v2/hook/<token> (或 open.larksuite.com)
dingtalk : https://oapi.dingtalk.com/robot/send?access_token=<token>
wecom    : https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=<key>
honk     : 默认网关 https://honk.evumi.dev（bot_token 格式 <bot-id>:<secret>）
```

> 更换 Webhook Host 或 Honk 网关时，服务端会要求重新输入对应密钥，防止已封存凭据被转发到第三方域名。

## Honk 渠道配置与 Widget 卡片样式 {#honk}

[Honk](https://github.com/evumi/honk) 是 Berth 原生支持的轻量推送网关（类 Telegram Bot 接口，直推移动端 App）。相较纯文本通知，开启 `format: "widget"` 后可获得结构化卡片与原地状态刷新体验。

### 1. 配置项说明

- **Bot Token（`bot_token`）**：从 Honk App 获取，格式为 `<bot-id>:<secret>`（密钥部分至少 8 位，不含空白与路径分隔符）。
- **消息样式（`format`）**：
  - `text`：普通推送文本（附带点击跳转 `url`）；
  - `widget`：发送结构化 HTML 卡片与紧凑 `data` JSON，并按主体自动原地替换旧消息。
- **自定义网关（高级设置 `target`）**：默认使用 `https://honk.evumi.dev`；若自托管 Honk，可填写纯 `https://<host>`（不能带路径、查询参数或凭据）。

### 2. Honk 卡片实景样式（5 种状态）

点击下方标签可切换查看五种内置状态卡片的真实排版、阈值刻度进度条（Meter）、原因高亮区与实际下发的 `level` / `id` 参数：

```diagram:honk-card-styles
Honk Widget 卡片支持五种 Tone：
- run  (#027fff ↻) : 部署中，level=passive，id=deployment:<id>
- ok   (#00b489 ✓) : 已上线 / 告警已恢复，原地覆盖旧卡片
- bad  (#f54b45 !) : 部署失败 / 告警触发，level=timeSensitive，含阈值刻度进度条与左侧红条原因框
- warn (#ff8e1d !) : 证书或 Git 令牌即将过期预警
- info (#8e8e93 –) : 已取消 / 告警已关闭，中性状态收尾
```

### 3. 卡片结构、约束与原地刷新机制

Berth 在 `internal/panel/notify/honk.go` 中向 `<gateway>/bot<bot_token>/sendMessage` 发送 JSON，核心规范如下：

| 字段 / 规则 | 规范说明 |
|---|---|
| `html` 与 `data` | 仅使用内联 `style`（无 `<style>`、无 `<script>`、无 `<svg>`）；模板槽位使用 `{{key}}`，当 `x*` 置为 `"none"` 时自动隐藏对应区块 |
| 1 KB 数据预算 | `data` 经 `honkCardData` 自动裁剪至 **1024 字节以内**，确保高并发推送不超限；ID 类值（匹配 `^[a-z]+_\w+$`）自动切换等宽字体 |
| 主题自适应 | 文本、分割线与提示色统一读取 `--tg-theme-text-color`、`--tg-theme-hint-color`、`--tg-theme-section-separator-color`，浅色与深色气泡均清晰可读 |
| 推送提醒级别 (`level`) | `deployment.running` 发送 `passive`（静默不打扰）；部署失败、告警触发与提醒发送 `timeSensitive`（强提醒） |
| 原地替换 (`id`) | 部署使用 `deployment:<deployment_id>`，告警使用 `incident:<incident_id>`；「部署中 → 已上线/失败/已取消」或「告警触发 → 恢复/关闭」会直接更新同一张卡片，避免刷屏 |
| 阈值进度条 (`m`) | 当观测值与阈值均低于 `50%` 时，进度条上限自动缩放到较大值的 2 倍，并用竖线标出阈值刻度（例如 `16.7%` 对比 `5.0%` 阈值直观可见） |

**发送给 Honk 网关的请求体示例（`format: "widget"`）**：

```json
{
  "title": "告警触发：shop / checkout-api",
  "body": "OTel 错误率在 5 分钟内达到 16.7%（阈值 5.0%）",
  "level": "timeSensitive",
  "url": "https://berth.example.com/o/org_xxx/alerts",
  "id": "incident:inc_9k2m4p8x1q7v",
  "html": "<inline-styled card template>",
  "data": {
    "c": "#f54b45",
    "k": "rgba(245,75,69,.14)",
    "s": "#e5484d",
    "g": "!",
    "b": "告警触发",
    "h": "shop / checkout-api",
    "e": "OTel 错误率 · production",
    "k0": "统计窗口",
    "v0": "5 分钟",
    "ma": "16.7%",
    "mb": "阈值 5.0%",
    "mp": "50.0",
    "mq": "15.0",
    "u": "https://berth.example.com/o/org_xxx/alerts",
    "uc": "在 Berth 查看告警"
  }
}
```

### 4. Telegram Widget 卡片对比

Telegram 渠道开启 `format: "widget"` 后共用同一套 5 状态卡片与原地编辑逻辑，但受 Telegram Bot API 10.4 限制：
- 仅**私聊**（正整数 `chat_id`）会渲染 QuickJS 离线 HTML Widget；群组（负整数 ID）和频道（`@channel`）自动降级为纯文本；
- Telegram 编辑卡片本身不触发推送提醒，因此在失败或告警提醒时，Berth 会在编辑卡片的同时附加一条单行回复触发提醒。

## 签名 Webhook 协议与验签 {#webhook}

`webhook` 渠道以 `POST` 发送 `application/json`（`User-Agent: Berth-Notifications/1`），并携带以下请求头：

- `X-Berth-Event`：事件类型（如 `deployment.failed`、`service.otel_error_rate`）
- `X-Berth-Timestamp`：发送时的 Unix 秒级时间戳
- `X-Berth-Signature`：`sha256=<hex>`，使用渠道 `signing_secret` 对 **`<timestamp>.<原始请求体字节>`** 计算 HMAC-SHA256
- `X-Berth-Test`：点击「发送测试」时值为 `1`（同时 JSON 中 `"test": true`，消费方应忽略副作用）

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
  "title": "告警触发：shop / checkout-api",
  "message": "OTel 错误率 16.7% 超过阈值 5.0%",
  "at": "2026-12-01T10:30:00Z"
}
```

**Node.js 验签示例**：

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

## 飞书与钉钉加签算法 {#chat-signing}

- **飞书 / Lark（可选 `signing_secret`）**：在 JSON 请求体写入 `timestamp`（Unix 秒）与 `sign = base64(HMAC-SHA256(key = "<timestamp>\n<secret>", msg = ""))`。
- **钉钉（可选 `signing_secret`）**：在 Webhook 查询参数追加 `timestamp`（Unix 毫秒）与 `sign = urlencode(base64(HMAC-SHA256(key = secret, msg = "<timestamp>\n<secret>")))`。

## 可订阅事件列表 {#events}

渠道的 `events` 数组留空表示**订阅全部 33 种事件**；也可按需勾选以下事件：

| 分组 | 事件标识 (`event`) | 说明 |
|---|---|---|
| 部署与发布 | `deployment.live`、`deployment.failed`、`deployment.release_control`、`release.approval_requested`、`release.approved`、`release.rejected` | 部署上线、失败，以及生产审批流、冻结与覆盖阶段 |
| 证书与 Git | `certificate.expiring`、`certificate.failed`、`git.token_expiring` | TLS 证书即将过期或签发失败、GitLab/Gitea 令牌到期预警 |
| 节点与备份 | `node.offline`、`backup.failed`、`database.pitr_lag` | 节点掉线、定时备份失败、数据库 PITR 归档延迟或断档 |
| 运行时与扩缩告警 | `container.crash_loop`、`container.oom`、`service.health_failing`、`service.http_errors`、`service.cpu_high`、`service.memory_high`、`service.autoscale_blocked`、`service.autoscale_at_max`、`node.disk_high`、`uptime.down` | 含 `firing` / `reminder` / `resolved` 完整生命周期 |
| OTel 与错误追踪告警 | `service.otel_error_rate`、`service.otel_p95_latency`、`service.otel_dropped`、`service.error_new`、`service.error_spike` | 基于内置 [OpenTelemetry（OTel）](/docs/platform/otel) 指标与错误聚类触发 |
| 对象存储告警 | `storage.member_offline`、`storage.no_quorum`、`storage.no_leader`、`storage.repair_unrecoverable`、`storage.disk_low`、`storage.amplification` | 多节点对象存储集群健康与容量告警 |

> **卡片专属状态**：`deployment.running`、`deployment.cancelled`、`deployment.interrupted` 以及告警 `closed` 仅用于更新 Honk / Telegram Widget 卡片，不会向其他渠道或自定义模板发送噪音消息。

## 告警静默与 ChatOps 交互审批 {#silences-chatops}

- **确认告警**：在 **告警 → 告警记录** 对单条告警点「确认」（或 CLI [alert incident-ack](/docs/commands/alert-incident-ack)），表示已知悉：它移出「告警中」和未处理计数、不再重复提醒，但不算恢复，记录和规则不变，真正恢复时仍会发送恢复通知。节点连接不稳定（`node.flapping`）确认后如又出现新的异常断开且仍达到阈值，会重新告警。
- **告警静默窗口**：在维护窗口期间按告警类型、项目、服务或环境抑制外发通知，同时继续在面板内保留告警记录（标记为 `silenced: true`）。可在 **告警 → 静默规则** 或通过 CLI（[alert silences](/docs/commands/alert-silences)、[alert silence-create](/docs/commands/alert-silence-create)）配置。
- **ChatOps 发布审批**：在 **账号 → 聊天身份** 绑定 Telegram、Slack、飞书或 Discord 身份后，符合发布策略的审批人可直接点击通知卡片按钮完成批准或驳回；回调接口严格校验各平台原生签名并按绑定账号的实时项目角色鉴权。

## 自定义消息模板与投递保障 {#templates-reliability}

- **JS 自定义模板（组织所有者）**：启用 [平台插件](/docs/platform/plugins) 中的 `berth-moe` 后，可在 **设置 → 通知 → 模板** 或使用 [script notification-create](/docs/commands/script-notification-create) / [script notification-bind](/docs/commands/script-notification-bind) 绑定不可变脚本，基于事件元数据统一改写 `title` 与 `message`（脚本只接触脱敏后的名称与 ID，永不接触渠道密钥）。
- **重试与抗 SSRF**：单次请求超时 10 秒、禁用重定向、默认拒绝私网与回环地址；对 HTTP `429`/`5xx` 以及平台限流码（飞书 `11232`、钉钉 `130101`、企微 `45009`）自动执行最多 **3 次指数退避重试**（基数 2 秒）；所有平台错误返回在记录前都会自动抹除 URL 路径、Token 与签名密钥。

## 常用 CLI 命令 {#cli}

- 查看当前组织通知渠道：[berth org notifications](/docs/commands/org-notifications)
- 批量替换通知渠道与语言：[berth org notifications-set](/docs/commands/org-notifications-set)
- 向指定渠道发送测试事件：[berth org notifications-test](/docs/commands/org-notifications-test)
- 管理自定义通知模板脚本：[script notification-list](/docs/commands/script-notification-list)、[script notification-test](/docs/commands/script-notification-test)
