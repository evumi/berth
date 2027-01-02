---
nav: 应用上报
summary: 让你的程序把刷注册、撞库这类只有它知道的事告诉防火墙
---
# 应用上报

有人用一次性邮箱刷了十个账号。每个请求都成功了，防火墙看不出问题，但你的程序知道。让程序说一声，防火墙就会记到这个访客头上。

```diagram:sequence
title: 程序怎样上报一次可疑注册
actors: 访客 | 你的程序 | 最近的节点 | 其他节点
访客 -> 你的程序: 用一次性邮箱注册
你的程序 -> 你的程序: 认出是滥用注册
你的程序 -> 最近的节点: 签名后上报 IP
最近的节点 -> 最近的节点: 验证签名并加分
最近的节点 --> 你的程序: 202 已收下
最近的节点 -> 其他节点: 经面板转给它们
note: 签名用的密钥在环境变量 BERTH_SECURITY_EVENTS_KEY 里
```

## 设置 {#setup}

1. 打开项目的**防火墙 → 攻击检测**，点环境旁的设置按钮，选**应用上报**。
2. 点**新建密钥**。
3. 重新部署服务。密钥会自动放进容器，不用复制。
4. 在服务端代码里上报：

```ts
import { reportSecurityEvents } from '@evumi/berth'

// 上报失败不应该影响正常请求
await reportSecurityEvents({ type: 'signup_abuse', clientIp: ip, severity: 'high' }).catch(console.error)
```

`ip` 填访客的真实地址：用 Cloudflare 时取请求头 `CF-Connecting-IP`，否则取 `X-Forwarded-For` 里的**最后一个**。

只靠上报永远不会封禁一个人，还要他做过别的可疑的事。

## 能上报什么 {#types}

| 写法 | 意思 |
|---|---|
| `signup_abuse` | 滥用注册 |
| `login_failure` | 登录失败 |
| `captcha_abuse` | 验证码滥用 |
| `invite_limit` | 邀请超限 |
| `account_anomaly` | 账号异常 |
| `plan_violation` | 越权使用套餐 |

`severity` 写严重程度：`low`、`medium` 或 `high`。

## 上报失败 {#troubleshooting}

- **401**：密钥不对或已删掉，或者服务器时间差了 5 分钟以上。
- **404**：攻击检测关着，或者这个环境没有密钥。
- **被 CDN 的人机验证挡住**：在 CDN 上放行 `/_berth/security-events`。

换密钥：新建一个，重新部署，确认正常后删掉旧的。
