---
nav: 通知渠道
summary: 部署失败、网站出错、证书快过期时发消息给你：飞书、钉钉、企业微信、Slack、Telegram、Discord、邮件等怎么接，怎么只收想看的，怎么在聊天里审批发布
---
# 通知渠道

部署失败、网站出错、服务器离线、证书快过期时，Berth 可以马上发消息到你常用的聊天工具或邮箱。

```diagram:sequence
title: 出问题时怎么通知到你
actors: 服务器 | Berth 面板 | 飞书、Slack 等 | 你
服务器 -> Berth 面板: 程序反复崩溃
Berth 面板 -> Berth 面板: 看哪些渠道要收这类消息
Berth 面板 -> 飞书、Slack 等: 发送告警
飞书、Slack 等 --> 你: 手机收到消息
服务器 -> Berth 面板: 程序恢复正常
Berth 面板 -> 飞书、Slack 等: 发送“已恢复”
note: 没发出去会自动再试，最多 3 次
```

## 添加一个渠道 {#add}

需要组织所有者操作：

1. 打开**设置 → 通知**，点**添加渠道**。
2. 选类型，按[下面的说明](#channels)拿到地址或令牌，填进去。
3. 选要通知哪些事件。不选就是全部。
4. 保存后点**发送测试**，看有没有收到。

每个组织最多 20 个渠道。地址和令牌加密保存，之后只能看到末 4 位。

## 各个工具怎么拿到地址 {#channels}

:::tabs 选择工具
### 飞书

1. 打开群设置 → **群机器人** → **添加机器人** → **自定义机器人**。
2. 复制 Webhook 地址，填到 Berth。
3. 如果打开了**签名校验**，把密钥也填进**签名密钥**。

Lark 的做法一样。

### 钉钉

1. 打开群设置 → **机器人** → **添加机器人** → **自定义**。
2. 安全设置选**加签**，复制 `SEC` 开头的密钥。
3. 把 Webhook 地址和密钥都填到 Berth。

### 企业微信

1. 打开群聊右上角的 **···** → **群机器人** → **添加机器人**。
2. 复制 Webhook 地址，填到 Berth。

### Slack

1. 在 Slack 应用里创建一个 **Incoming Webhook**，选好频道。
2. 复制 `https://hooks.slack.com/` 开头的地址，填到 Berth。

### Discord

1. 打开频道设置 → **整合** → **Webhook** → **新 Webhook**。
2. 点**复制 Webhook 网址**，填到 Berth。

### Telegram

1. 找 **@BotFather** 创建机器人，拿到 Bot Token。
2. 先给机器人发一条消息，或者把它加进群组、频道。
3. 在 Berth 填 Bot Token 和 Chat ID。频道可以填 `@频道名`。

### 邮件

填收件邮箱就行。需要平台管理员先配置好发邮件的服务（Resend 或 SMTP）。

### 其他

- **PagerDuty**：填 Events API v2 的 Routing Key。告警恢复时会自动关闭对应的事件。
- **ntfy**：填完整的主题地址，比如 `https://ntfy.sh/my-alerts`。
- **Gotify**：填你的 Gotify 地址和 App Token。
- **Honk**：在 Honk App 里创建机器人，填 Bot Token。
- **自己的程序**：选 Webhook，见[发给自己的程序](#webhook)。
:::

## 只收想看的 {#filter}

全部都收很容易变成噪音。常见的做法是：

- 给值班的人一个渠道，只选失败和告警类的事件。
- 给每个项目组一个渠道，用**仅限指定项目**过滤。
- 部署成功的消息单独放一个群。

每个渠道还能单独选中文或英文。

## 暂时别打扰 {#silences}

| 情况 | 怎么做 |
|---|---|
| 已经知道了，正在处理 | 在**告警 → 告警记录**里点**确认**。不再重复提醒，恢复时仍会通知 |
| 计划内的维护 | 在**告警 → 静默窗口**里设一段时间，可以只针对某个项目或服务。告警照样记录，只是不发消息 |

```bash
berth alert silences
berth alert incident-ack --incident inc_example
```

## 在聊天里批准发布 {#silences-chatops}

如果生产发布需要审批，可以直接在 Telegram、Slack 或飞书的消息里点批准或拒绝，不用打开面板。

1. 把渠道设置里的**ChatOps 交互回调地址**填到聊天平台的机器人后台。同时在 Berth 的这个渠道里填**签名密钥**，没填的话点击会被拒绝。Slack 填应用的 Signing Secret，Telegram 填设置 Webhook 时用的 `secret_token`。
2. 每个审批人在**账号**页面的**绑定的聊天账号**里拿到一次性配对码，10 分钟内发给机器人。

点按钮时，Berth 会检查这个人现在有没有审批权限。没绑定或没权限的人点了没用。

## 状态卡片 {#cards}

Honk 和 Telegram 可以把消息样式设为**卡片**。同一次部署只有一张卡片，从“部署中”变成“已上线”或“失败”，不会刷屏。

```diagram:honk-card-styles
卡片有五种状态：
- 部署中：蓝色
- 已上线或已恢复：绿色
- 失败或告警：红色，写明原因和超过了多少
- 证书或 Git 令牌快过期：橙色
- 已取消：灰色
```

Telegram 的卡片只在和机器人的私聊里显示，群组和频道收到的是纯文字。

## 自己改消息内容 {#templates-reliability}

打开 [JavaScript 扩展](/docs/platform/plugins#moe)后，组织所有者可以在**设置 → 通知 → 自定义模板**里写脚本，改写标题和正文。脚本出错时会用默认的文字，不会漏发。

## 没收到消息怎么办 {#troubleshooting}

1. 点**发送测试**，看返回的错误。
2. 看渠道有没有选中这类事件，有没有限制项目。
3. 看是不是正好在静默窗口里，或者这条告警已经被确认了。
4. 看**告警 → 规则**里这条规则有没有打开。OTel 相关的规则默认是关闭的。
5. 钉钉、飞书提示签名错误，多半是密钥没填或填错。

## 发给自己的程序 {#webhook}

选 **Webhook** 类型，填一个 HTTPS 地址和至少 16 位的签名密钥。Berth 会用 `POST` 发送 JSON：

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
  "title": "告警触发：shop / checkout-api",
  "message": "OTel 错误率 16.7% 超过阈值 5.0%",
  "at": "2026-12-01T10:30:00Z"
}
```

一定要验证签名，确认消息真的来自 Berth。用收到的**原始内容**计算，不要先解析再转回去：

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

测试消息带有 `X-Berth-Test: 1`，你的程序应该忽略它。全部请求头见 [X-Berth 请求头](/docs/apps/headers#webhooks)。

返回 `429` 或 `5xx` 时会再试，一共最多 3 次，每次最多等 10 秒。地址不能是内网 IP，也不支持重定向。

## 全部事件 {#events}

| 分类 | 事件 | 什么时候发 |
|---|---|---|
| 部署 | `deployment.live` | 部署上线 |
| 部署 | `deployment.failed` | 部署失败 |
| 部署 | `deployment.release_control` | 发布被冻结或放行 |
| 审批 | `release.approval_requested` | 有发布等待审批 |
| 审批 | `release.approved` | 发布已批准 |
| 审批 | `release.rejected` | 发布已拒绝 |
| 程序 | `container.crash_loop` | 程序反复崩溃 |
| 程序 | `container.oom` | 内存用完被终止 |
| 程序 | `service.health_failing` | 健康检查失败 |
| 程序 | `service.http_errors` | 5xx 错误太多 |
| 程序 | `service.cpu_high` | CPU 接近上限 |
| 程序 | `service.memory_high` | 内存接近上限 |
| 程序 | `service.autoscale_blocked` | 自动扩容受阻 |
| 程序 | `service.autoscale_at_max` | 副本数一直在上限 |
| 程序 | `uptime.down` | 网址打不开 |
| OTel | `service.otel_error_rate` | 错误率过高 |
| OTel | `service.otel_p95_latency` | 响应变慢 |
| OTel | `service.otel_dropped` | 数据被丢弃 |
| OTel | `service.error_new` | 出现新的错误 |
| OTel | `service.error_spike` | 错误突然变多 |
| 服务器 | `node.offline` | 服务器离线 |
| 服务器 | `node.unreachable` | 服务器连不上 |
| 服务器 | `node.flapping` | 服务器反复掉线 |
| 服务器 | `mesh.control_down` | 组网控制面不可用 |
| 服务器 | `mesh.version_conflict` | 组网版本冲突 |
| 服务器 | `mesh.cert_expiring` | 组网证书快过期 |
| 服务器 | `mesh.api_key_expiring` | 组网 API 密钥快过期 |
| 服务器 | `mesh.upgrade_failed` | 组网升级失败 |
| 服务器 | `node.disk_high` | 磁盘快满 |
| 服务器 | `service.edge_no_backend` | 入口连不上你的程序 |
| 证书和备份 | `certificate.expiring` | 证书快过期 |
| 证书和备份 | `certificate.failed` | 证书申请失败 |
| 证书和备份 | `git.token_expiring` | Git 令牌快过期 |
| 证书和备份 | `backup.failed` | 备份失败 |
| 证书和备份 | `database.pitr_lag` | 数据库归档落后 |
| 对象存储 | `storage.member_offline` | 有成员离线 |
| 对象存储 | `storage.no_quorum` | 多数成员不可用 |
| 对象存储 | `storage.no_leader` | 没有主成员 |
| 对象存储 | `storage.repair_unrecoverable` | 有文件无法修复 |
| 对象存储 | `storage.disk_low` | 磁盘不足 |
| 对象存储 | `storage.amplification` | 占用异常变大 |

## 常用命令 {#cli}

```bash
berth org notifications
berth org notifications-test --channel nch_example --event deployment.failed
```

用命令行修改渠道时要注意：[`org notifications-set`](/docs/commands/org-notifications-set) 会**替换全部渠道**，不是添加一个。
