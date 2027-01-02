---
nav: Internal links
summary: What the firewall notices when someone uses your server to reach your internal network, and what your program still has to do
---
# Internal links (SSRF)

Say your site lets people use a link to a picture as their avatar. Someone enters an address that only your server can open. If the server fetches it, it may hand over internal data or even the keys to your cloud account. This is called SSRF.

The firewall recognises such links, also when the address is written in another way.

```diagram:flow
title: The firewall sees only the first step
start: A visitor submits a link
step: The firewall reads the link
  exit: Points inside, set to block -> 403
step: Your program looks up the domain | It may point inside
step: Your program fetches it | It may be redirected inside
end: Your program has to check these two steps
```

> **Recognised is not the same as prevented.** Your program still has to check where the domain really leads, and where every redirect goes.

## Start blocking {#enforce}

It only records by default, and needs the [firewall turned on](/docs/platform/waf#setup).

1. In **Events**, look for normal requests that matched `999911` to `999915`.
2. If there are none, open **Protection**, set both **Mode** and **Internal URLs (SSRF)** to **Block** and **Save**. Both have to change.

If a normal link is blocked, select **Exclude** on the event, then **Save**.

## What it does not cover {#limits}

When you pass a link to an outside service such as an AI model, that service opens it from its own network. Berth has no say there.

The [firewall reference](/docs/platform/waf-reference#ssrf-rules) explains each number.
