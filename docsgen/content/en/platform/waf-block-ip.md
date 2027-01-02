---
nav: Block an IP
summary: "Keep one address out right now: how to block it, for how long, and how to lift the block"
---
# Block an IP

When you are sure an address is attacking you, block it. Within seconds every ingress server refuses it. You do not need the firewall plugin or a redeploy.

## Block {#block}

1. Open the project's **Firewall → Attack detection** and select **Block IP**.
2. Enter the address, then choose the **Scope** and **Duration**.
3. Select **Block**. If a warning appears, read it before you go on.

A block lasts 1 hour by default and ends by itself. Only an organization owner can block permanently or for the whole organization.

> Offices, schools and mobile carriers often put hundreds of people behind one address. Think before you block it.

## Lift a block {#unblock}

Find it under **Active bans** and select **Release**. Automatic bans are in the same list.

## Why an address is refused {#refused}

- **Private addresses, Berth servers and CDN addresses:** blocking them would break your own site.
- **Addresses on the allow list:** for a block of one environment or project the allow list wins. Remove the address there first. A block of the whole organization or platform applies anyway.
- **Very wide ranges:** they shut out too many people. Use smaller ones.

## You still see them {#still-there}

- Connections that are already open (WebSocket, SSE) stay open. The next one is refused.
- A server is shown as **not protected**: its agent is too old and enforces blocks only after an update.
- A server is shown as **partly in force** or **routes not updated**: the block does not fully apply there yet.
- They changed address. [Automatic bans](/docs/platform/waf-detection) handle that better.

A platform administrator can block an address for every organization under **Plugins → Firewall → Blocked IPs**.
