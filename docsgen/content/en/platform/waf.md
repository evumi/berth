---
nav: Firewall
summary: "How the firewall protects your site: one picture, how to turn it on, and what to do when a real visitor is blocked"
---
# Firewall

The firewall stands in front of your site. It looks at each request and decides whether to let it in.

**When you first turn it on it stops nobody and only records.** Once you have read the records and found no mistakes, you let it act.

```diagram:flow
title: How a request gets in
start: A visitor opens your site
step: Did you block this address
  exit: Yes -> 403
step: Has this visitor been attacking lately
  exit: Yes -> Limited or banned
step: Does this request look like an attack
  exit: Yes -> 403
end: The visitor reaches your site
note: The last two only record until you set them to block
```

## What do you want to do {#parts}

| I want to… | Go to |
|---|---|
| Stop common attacks | This page, just below |
| Keep one address out right now | [Block an IP](/docs/platform/waf-block-ip) |
| Ban people who keep probing | [Automatic bans](/docs/platform/waf-detection) |
| Open the admin pages to the office only, or limit sign-ins | [Custom rules](/docs/platform/waf-rules) |
| Survive a flood of bots | [Attack mode](/docs/platform/waf-attack-mode) |
| Stop people using my server to reach my internal network | [Internal links](/docs/platform/waf-ssrf) |
| Let my program report abuse | [App events](/docs/platform/waf-app-events) |
| Stop a tracker or beacon being logged or blocked | [API routes](/docs/platform/waf-api-routes) |
| Recognise visitors behind a Worker or proxy | [Visitor addresses](/docs/platform/waf-sources) |
| Find out why requests go uninspected or get 503 | [Inspection timeouts](/docs/platform/waf-timeouts) |

## Turn it on {#setup}

**Step 1: a platform administrator turns on the plugin, once**

1. In the sidebar choose **Plugins → Firewall → Settings**.
2. Turn on **Enable firewall plugin** and **Let projects turn on blocking**, then **Save**.

**Step 2: record first, in your project**

1. Open the project's **Settings → Previews & access → Firewall**.
2. Turn on **Production**, keep **Mode** on **Record only**, and **Save**.

**Step 3: block after a few days**

1. Open **Events** and look for normal requests. If there are any, select **Exclude** on the event, then **Save**.
2. When there are none left, change **Mode** to **Block** and **Save**.

> Does your site serve an app or a front end as an API? Also turn on **Allow PUT/PATCH/DELETE and common API bodies**, or those requests are all refused in block mode. When only a path or two needs it, use [API routes](/docs/platform/waf-api-routes).

## A real visitor is blocked {#troubleshooting}

**They see 403.** Ask for the request ID on the page, search for it in **Events** and select **Exclude**. If it is not there, find their address under **Attack detection → Active bans** and select **Release**.

**They see 429.** They are sending too many requests, or [attack mode](/docs/platform/waf-attack-mode) is on. Apps and webhooks cannot pass attack mode, so add their paths to the bypass list.

**Nobody in one company can get in.** They share one address. Add it to **Allowed IPs** in the attack detection settings.

**The whole site returns 503.** The firewall plugin is not running and **When inspection is unavailable** is set to reject. Choose allow, then **Retry installation** under **Plugins**.

**You want it all to stop.** Set **Mode** back to **Record only** and attack detection to **Observe**. It takes effect at once.

## A CDN or proxy in front of your site {#visitor-ip}

With direct visits or Cloudflare there is nothing to set up.

For another CDN, a platform administrator opens **Plugins → Firewall → Settings**, sets **Visitor IP source** to **Custom proxy** and fills in its ranges. Otherwise all visitors look like one address, and banning one bans everybody.

Scores, limits and commands are in the [firewall reference](/docs/platform/waf-reference). You rarely need it.
