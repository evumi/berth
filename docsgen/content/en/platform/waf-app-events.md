---
nav: App events
summary: Let your program tell the firewall about abuse only it can see, such as sign-up abuse
---
# App events

Someone signs up ten times with throwaway mail. Every request succeeds, so the firewall sees nothing wrong, but your program knows. Let it say so, and the firewall counts it against that visitor.

```diagram:sequence
title: How your program reports a suspicious sign-up
actors: Visitor | Your program | Nearest node | Other nodes
Visitor -> Your program: Signs up, throwaway mail
Your program -> Your program: Sees sign-up abuse
Your program -> Nearest node: Signed report, the IP
Nearest node -> Nearest node: Verify and score
Nearest node --> Your program: 202 accepted
Nearest node -> Other nodes: Passed on by the panel
note: The signing key is in the environment variable BERTH_SECURITY_EVENTS_KEY
```

## Set it up {#setup}

1. Open the project's **Firewall → Attack detection**, select the settings button beside the environment and choose **App events**.
2. Select **New key**.
3. Redeploy the service. The key is put into the container for you.
4. Report from your server code:

```ts
import { reportSecurityEvents } from '@evumi/berth'

// A failed report should never break a normal request
await reportSecurityEvents({ type: 'signup_abuse', clientIp: ip, severity: 'high' }).catch(console.error)
```

`ip` is the visitor's real address: the `CF-Connecting-IP` header behind Cloudflare, otherwise the **last** address in `X-Forwarded-For`.

Reports alone never ban anybody. The visitor must have done something else suspicious too.

## What you can report {#types}

| Write | Meaning |
|---|---|
| `signup_abuse` | Sign-up abuse |
| `login_failure` | Failed sign-in |
| `captcha_abuse` | CAPTCHA abuse |
| `invite_limit` | Too many invitations |
| `account_anomaly` | Account anomaly |
| `plan_violation` | Using what the plan does not include |

`severity` is `low`, `medium` or `high`.

## A report fails {#troubleshooting}

- **401:** the key is wrong or deleted, or the clocks differ by more than 5 minutes.
- **404:** attack detection is off, or the environment has no key.
- **A CDN bot check stops it:** let `/_berth/security-events` through on the CDN.

To change the key, create a new one, redeploy, and delete the old one when all is well.
