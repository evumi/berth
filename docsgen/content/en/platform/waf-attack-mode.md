---
nav: Attack mode
summary: When bots flood your site, first check that a visitor uses a real browser
---
# Attack mode

Turn it on when bots are flooding your site and it can hardly keep up. A visitor's browser solves a small puzzle before it gets in. People barely notice.

## Turn it on {#enable}

1. Open the project's **Firewall → Protection** and turn on **Attack mode**.
2. Put the paths of apps, webhooks and health checks in **Bypass path prefixes**, such as `/healthz, /api/webhooks/`.
3. Select **Save**. Turn it off when the attack is over.

> **Apps, webhooks and scripts are not browsers and cannot solve the puzzle.** They get 429, so do not skip step 2.

## Let it turn itself on {#auto}

Enter requests per second in **Auto-trigger threshold**. Above that it turns on for 10 minutes. `0` means by hand only.
