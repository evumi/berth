---
nav: Automatic bans
summary: How attack detection notices visitors who keep probing, limits and bans them for a while, and how to turn that on safely
---
# Automatic bans

Someone tries your admin address every few minutes. No single request looks like an attack. **Attack detection** remembers what each visitor did and acts when it adds up.

```diagram:flow
title: The more they do, the stronger the response
start: A visitor does something suspicious and gets points
step: 30 points: record | Access is unchanged
step: 60 points: rate limit | At most 30 requests a minute
step: 100 points: temporary ban | 15 minutes, then 1 hour, then 24 hours
end: It ends by itself and is never permanent
note: The default is Observe, which only records what it would do
```

## What is suspicious {#signals}

**Very suspicious:** looking for files such as `/.env` or `/wp-login.php`, requests that carry attack code, methods your program does not support.

**A little suspicious:** one 404 after another, one failed sign-in after another. However many there are, they are **only ever recorded**, because this happens to normal people too.

A ban needs two different kinds of suspicious behaviour. Heavy traffic, the country and the browser never count.

## Turn on automatic bans {#enforce}

1. Open the project's **Firewall → Attack detection** and stay on **Observe** for at least a week.
2. Look at **Recent detections**. An entry marked **Banned · Observe only** is a visitor who would have been banned.
3. Is one of them yours? Select the settings button beside the environment and add the address to **Allowed IPs**. Add webhook and health check paths to **Exempt paths**.
4. Switch **Previews** to **Enforce**, then **Production** if all is well.

> If almost every **Client** is the same address, a proxy in front is not set up. Read [this](/docs/platform/waf#visitor-ip) first and do not enforce.

Changed your mind? Choose **Observe** and every ban ends within seconds. To let one visitor back in, select **Release** under **Active bans**.

## Many addresses trying together {#scan-groups}

A line above the list that several addresses are trying the same thing means someone is scanning from many addresses.

Those addresses reach a limit sooner, but **nobody is banned for what others did**.

## What it cannot notice {#limits}

- Requests that succeed, such as sign-ups with throwaway mail. Your program has to [report](/docs/platform/waf-app-events) them.
- People who try only once or twice from each address.
- On a site that answers 200 to everything, there is much less to go by.

To change scores and lengths, see the [firewall reference](/docs/platform/waf-reference).
