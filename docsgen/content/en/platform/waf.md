---
nav: Firewall
summary: Stop attacks before they reach your program with built-in attack rules, your own rules, IP blocks, attack mode, attack detection and temporary bans, and what to do when a real visitor is blocked
---
# Firewall

The firewall stands in front of your site. A request passes through it before it reaches your program.

**When you first turn it on, it refuses nothing.** It only records what it would have stopped. Once you have read the records and found no mistakes, you switch it to blocking, and only then does it act.

There is one exception: an [IP you block yourself](#ip-blocks) is refused at once, with no mode to switch.

## What a request passes through {#order}

A stage that is not turned on is skipped.

```diagram:flow
title: The order in which the firewall handles a request
start: A visitor sends a request
step: Is this domain served here
  exit: Not configured -> 404
step: Block list | Addresses you blocked yourself
  exit: On the list -> 403
step: Preview protection | Only protected previews check this
  exit: Not signed in and no share link -> Not let in
step: Attack detection | What this visitor did lately
  exit: Banned -> 403
  exit: Rate limited and over the limit -> 429
step: Attack mode | Is this a real browser
  exit: Browser not yet checked -> Check page
  exit: Not a browser -> 429
step: Your rules and attack rules | Check this one request
  exit: A block rule matches -> 403
  exit: Over a rate rule -> 429
step: JavaScript request rule | Your script
  exit: The script blocks or redirects -> 403 or redirect
end: Your program handles the request
note: What your program answers, such as 404 or 401, counts towards the visitor's score
```

The 403 and 429 above happen only when that feature is set to block or enforce. The block list is the exception: it returns 403 as soon as an address is added.

## The parts {#parts}

| Feature | What it handles | Needs the platform plugin | At first |
|---|---|---|---|
| [Attack rules](#setup) | Attacks inside one request, such as SQL injection and cross-site scripting | Yes | Off. Records only once on |
| [Custom rules](#rules) | Paths, IPs, countries and request rates you choose | Yes | No rules |
| [IP blocks](#ip-blocks) | Addresses you have decided to keep out | No | Empty list |
| [Attack mode](#attack-mode) | A flood of bots | No | Off |
| [Attack detection](#detection) | What one visitor does over time | No | Observe (records only) |
| [App events](#app-events) | Things only your program knows, such as sign-up abuse | No | No key |

## Turn on basic protection {#setup}

The attack rules come from the widely used OWASP rule set. You do not write them.

**A platform administrator does this once:**

1. In the sidebar choose **Plugins**, then **Firewall**, then **Settings**.
2. Turn on **Enable firewall plugin**.
3. If projects will need to block, also turn on **Let projects turn on blocking**.
4. Select **Save**. On **Overview**, every ingress server should look healthy. The first download takes a moment.

**Then once for each project:**

1. Open the project's **Settings → Previews & access → Firewall** and stay on **Protection**.
2. Turn on **Production** or **Previews**. They are set separately.
3. Keep **Mode** on **Record only** and select **Save**.
4. Use your site normally for a few days.
5. Open **Events** and look for normal requests that were recorded.
6. For a false alarm, allow that rule: select **Exclude** with the rule number on the event (such as "Exclude 941100"), ideally fill in the path or parameter, select **Add exclusion**, then **Save**.
7. When there are no false alarms, change **Mode** to **Block** and select **Save**.

> Is your site an API for an app or a front end? Turn on **Allow PUT/PATCH/DELETE and common API bodies**. Without it, every `PUT`, `PATCH` and `DELETE` request gets 403 in block mode.

**Other switches:**

| Switch | Meaning |
|---|---|
| Paranoia level | 1 to 4. Higher is stricter and raises more false alarms. Start with the default |
| When inspection is unavailable | If the firewall itself fails, **Allow** the request or **Reject (503)**. By default it follows the platform, which allows |
| Inspect response status and headers | Also checks the status and headers your program returns. Page content is never checked |
| Allow berth.json configuration | Lets the configuration in your repository add strictness. Configuration from forks is ignored |

## Custom rules {#rules}

The built-in rules know common attacks. Limits that belong to your own business go in custom rules, for example "only the office may open the admin pages".

1. Open **Rules** on the firewall page.
2. The quickest way: switch to **Presets**, pick one, fill in what it asks and add it. You can also select **Add recommended**.
3. To write your own: select **Add rule**, then give it a name and conditions.
4. Under **When it matches** choose **Record** or **Block**. Record for a few days first.

A condition can look at **Path**, **Method**, **User-Agent**, **Client IP** or **Country**. All conditions of a rule must hold.

Useful presets:

| Preset | What it does |
|---|---|
| Dotfile probes | Blocks requests for files such as `/.env` and `/.git` |
| WordPress probes | Safe to turn on if you do not use WordPress |
| Login rate limit | One IP may submit a sign-in at most 10 times a minute |
| Admin allowlist | Only listed IPs reach the admin pages. A mistake locks you out |
| IP denylist | Matches the IPs or ranges you list. It blocks only in **Block** mode |

**Good to know:**

- A **Block** rule acts only in an environment whose mode is **Block**. Elsewhere it records.
- To keep an address out right now, do not use **IP denylist**. [Block the IP](#ip-blocks).
- Country conditions need the [Geographic routing](/docs/platform/geo-routing) plugin, or they never match.
- Each ingress server counts rates on its own. With 3 ingress servers a visitor may reach up to 3 times the limit.
- People in one office or behind one mobile carrier share an IP, and so share a count.
- A project holds up to 50 rules. They are checked in list order.

## Block an IP {#ip-blocks}

When you know an address is attacking you, block it. Every ingress server returns 403 at once. It does not depend on the firewall or detection mode, needs no plugin and no redeploy.

1. Open the project's **Firewall → Attack detection**.
2. Select **Block IP**.
3. Under **Address or range**, enter a public IP or a range. For a single IPv6 address you can select **Block the whole /64 instead**, because one person usually has the whole /64.
4. Choose the **Scope** and **Duration**. The **Reason** is for your colleagues.
5. Select **Block**. If a warning appears, read it before you select **Block anyway**.

Open an entry under **Recent detections** and select **Block this IP** to fill the form in.

**How long:** 1 hour by default. Choose 15 minutes, 1 hour, 24 hours, custom (up to 366 days) or permanent. A temporary block ends by itself.

**Scope:** one environment (**Environment**), the **Whole project** or the **Whole organization**. Only an organization owner can block for the whole organization or permanently. A platform administrator can also block under **Plugins → Firewall → Blocked IPs**, which covers every domain of every organization.

**Addresses it refuses to block:**

| Address | Why |
|---|---|
| Private, shared and special addresses | They are proxies, the network between your servers, or Berth itself |
| The public address of a Berth server | Your servers need to reach each other |
| A trusted proxy range | Every visitor behind that proxy would be shut out |
| An address wholly on the allow list | The block would do nothing. Remove it from the allow list first |
| A range too wide (IPv4 wider than /16, IPv6 wider than /32) | It would shut out too many people |

For a fairly wide range, one that is partly on the allow list, or one with your own address in it, you get a warning and decide.

**The allow list wins:** **Allowed IPs** in the detection settings still get in despite your block. A platform block is the exception: no allow list overrides it.

**To lift a block:** select **Release** under **Active bans**. Manual blocks and automatic bans share this list. Select a row to see who added it, when, and how much it refused. Ended ones are under **Show ended manual blocks**.

> Offices, schools and mobile carriers often put hundreds of people behind one IP. Think before you block it.

**What it does not cover:**

- WebSocket and SSE connections that are already open are not cut. New connections are refused.
- Requests that do not pass the edge, such as public TCP ports.
- Servers whose agent is too old. The page names them.

## Attack mode {#attack-mode}

Use it while bots are flooding your site. A visitor's browser solves a small puzzle before it gets in, which people barely notice.

1. Open the project's **Firewall → Protection**.
2. Turn on **Attack mode** for the environment.
3. Put the paths to let through in **Bypass path prefixes**, such as `/healthz, /api/webhooks/`.
4. Select **Save**. Turn it off when the attack is over.

It can also switch itself on: enter requests per second in **Auto-trigger threshold**. Above that it turns on for 10 minutes. `0` means by hand only.

> **Apps, webhooks and scripts are not browsers and cannot solve the puzzle.** They get 429. Add the paths they use to the bypass list first.

A visitor banned by [attack detection](#detection) cannot get in by solving it.

## Attack detection and temporary bans {#detection}

Some attackers are patient: a few tries a minute, and no single request looks like an attack. Attack detection adds up what **one visitor does over time** into a score.

```diagram:flow
title: The higher the score, the stronger the response
start: Every visitor gets a score
step: 30 points: record | Noted in the detection list, access is unchanged
step: 60 points: rate limit | At most 30 requests a minute, the rest get 429
step: 100 points: temporary ban | 403. 15 minutes the first time, 60 for a repeat within 24 hours
end: A ban ends by itself and is never permanent
note: The default is Observe: it records what it would do and refuses nothing. Choose Enforce to limit and ban
```

It does not need the firewall plugin. Every environment starts on **Observe**.

### Switch to Enforce {#enforce}

1. Open the project's **Firewall → Attack detection**.
2. Look at **Recent detections**. **Client** should be visitor addresses. If almost all are one proxy address, set up the [visitor IP](#visitor-ip) first and do not enforce.
3. Watch for at least a week that includes your scheduled jobs and webhooks. A **Banned** entry marked **Observe only** is a visitor that Enforce would have refused.
4. Select the settings button beside the environment and open **Exceptions**: put office, monitoring and partner addresses in **Allowed IPs**, and health check and webhook paths in **Exempt paths**.
5. Switch **Previews** to **Enforce** first, then **Production**.
6. In your alerts, turn on **Addresses banned** to be told when a ban happens.

To go back, choose **Observe**. Every ban in force ends within seconds.

> **Offices, schools and mobile carriers often put hundreds of people behind one IP.** If one of them scans your site, the whole address can be banned. Add such addresses to the allow list.

### What adds points {#signals}

| Points | Behaviour | Weight |
|---|---|---|
| 12 | A request carries an attack pattern | Strong |
| 8 | Probing scanner paths such as `/.env` or `/wp-login.php` | Strong |
| 6 | A method your program does not accept | Strong |
| 2 | Going over your rate rule | Strong |
| 2 to 12 | Your program [reports it](#app-events) | Strong |
| 2 | Refused by your program (401, 403) | Weak |
| 1 | Asking for a page that does not exist (404) | Weak |
| 2 | Trying one refused address after another (from the 6th) | Weak |

The rules that matter:

- **Weak behaviour alone is only ever recorded**, however much there is. Colleagues whose sign-in expired look exactly like this.
- A limit or a ban also needs at least 24 points of strong behaviour. At the default scores that is about 3 scanner paths or 2 attack patterns.
- A ban also needs **two kinds** of behaviour.
- App events alone never ban.
- Weak behaviour counts only when a visitor sends enough requests (at least 20) and many are refused (30% or more by default).
- Heavy traffic, an odd User-Agent or one stray 404 do not count.

The score is taken over the last 1, 5, 15 and 60 minutes. Longer windows ask for more: within 1 minute, 90% of the threshold is enough; 15 minutes needs 110% and 60 minutes 115%. A ban at 94 points is therefore normal.

### How long and how wide {#ban}

- 15 minutes the first time, 60 minutes for a repeat within 24 hours. It ends by itself. There is no permanent ban.
- A ban covers only the current environment by default. Under **Thresholds** in the settings, **Ban covers** can be the whole project or the whole organization (only an owner can choose the latter).
- An IPv6 visitor counts as its `/64` network.
- All ingress servers share bans. Bans survive a server restart and are enforced even when the panel cannot be reached.

### Release a ban {#release}

Open **Active bans** under **Attack detection**, find the address and select **Release**. A released ban does not count as a repeat. If the visitor keeps attacking, it is banned again.

### What it cannot see {#limits}

- **Requests that succeed.** Two sign-ups with throwaway mail look like any customer. Your program has to report these.
- One refused address asked again and again only reaches "record".
- A program that answers 200 to everything, as many single-page apps do, leaves only what the request itself shows.
- gRPC requests are not judged.

## App events {#app-events}

Sign-up abuse, too many invitations or using a feature without the plan for it all succeed as requests. Only your program knows. When it tells the firewall, the event counts towards that visitor's score.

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

**Setting it up:**

1. Open the project's **Firewall → Attack detection**, select the settings button beside the environment and open **App events**.
2. Under **Signing keys** select **New key**.
3. Redeploy the service. Containers started after that get `BERTH_SECURITY_EVENTS_KEY` by themselves.
4. Report from your server code:

```ts
import { reportSecurityEvents } from '@evumi/berth'

// A failed report should never break a normal request
await reportSecurityEvents({ type: 'signup_abuse', clientIp: ip, severity: 'high' }).catch(console.error)
```

**Which IP to send:** behind Cloudflare, the `CF-Connecting-IP` header; otherwise the **last** address in `X-Forwarded-For` (the earlier ones can be forged).

The events you can report:

| Type | Name in the console |
|---|---|
| `captcha_abuse` | CAPTCHA abuse |
| `login_failure` | Failed sign-in |
| `signup_abuse` | Sign-up abuse |
| `invite_limit` | Invitation limit |
| `account_anomaly` | Account anomaly |
| `plan_violation` | Plan violation |

Severity `low`, `medium` and `high` add 2, 6 and 12 points. Untick a type on the same page if it should not count.

**To change the key:** create another, redeploy, and delete the old one once the new one is in use. An environment holds two at most. Previews have their own keys.

## Visitor IP {#visitor-ip}

Rate limits, bans and countries all depend on the visitor's IP.

- Direct visits and Cloudflare are recognised by themselves. Forged forwarding headers have no effect.
- For another proxy or CDN, a platform administrator opens **Plugins → Firewall → Settings**, sets **Visitor IP source** to **Custom proxy**, and fills in the header and **Trusted proxy ranges**. Without this every visitor looks like the proxy.

## Troubleshooting {#troubleshooting}

| What you see | What to do |
|---|---|
| "A platform administrator hasn't enabled the WAF yet" | Ask them to do the first part of [Turn on basic protection](#setup) |
| You want to stop an attacking address right now | [Block the IP](#ip-blocks). No mode has to change |
| One visitor cannot open the site at all and always gets 403 | Find the address under **Attack detection → Active bans** and select **Release**. If it is not there, ask a platform administrator to check the platform block list |
| **Block** is greyed out | A platform administrator must turn on **Let projects turn on blocking** |
| A real visitor sees 403 | Ask for the request ID on the page, filter **Events** by it and exclude that rule. If there is no event, find the address under **Attack detection**, **Release** it and add it to the allow list |
| Every `PUT` and `DELETE` gets 403 | Turn on **Allow PUT/PATCH/DELETE and common API bodies** |
| Posting an article or code is blocked | Exclude that rule for just that path and parameter |
| A rule is set to block but the request still gets through | Check that the environment's **Mode** is **Block**, and the rule's scope and switch |
| An app or webhook suddenly gets 429 | Attack mode is on. Add the path to **Bypass path prefixes** |
| Many people in one company are limited or banned | Add the company's address to **Allowed IPs** |
| Every detection has the same address | A proxy in front is not set up. See [Visitor IP](#visitor-ip) and stay on **Observe** until it is |
| Someone is clearly scanning but is not banned | Is the mode **Enforce**? Is it only weak behaviour such as 404 and 403? Add a rate rule or report it from your program |
| The whole site returns 503 | **When inspection is unavailable** is set to reject and the plugin is not running. Choose allow, or **Retry installation** under **Plugins** |
| A report gets 404 | Detection is off, or the environment has no key |
| A report gets 401 | The key is wrong or deleted, or the clocks differ by more than 5 minutes |
| A CDN bot check stops the report | Let `/_berth/security-events` through on the CDN |

## Reference {#reference}

**Detection defaults** (change them with the settings button beside the environment):

| Setting | Default | Note |
|---|---|---|
| Record / rate limit / ban scores | 30 / 60 / 100 | Up to 1000 |
| Requests a minute when limited | 30 | Per ingress server |
| First / second / longest ban (minutes) | 15 / 60 / 60 | The longest is at most 1440 |
| Signal kinds needed to ban | 2 | |
| Minimum refused share | 30% | Weak behaviour only |
| Allowed IPs | Empty | Up to 100 addresses or ranges |
| Exempt paths | Empty | Up to 32; a trailing `/` matches a prefix |

Most points one behaviour can add: 80 for attack patterns, scanner paths and app events, 45 for refused routes, 40 for 401/403, 30 for the rest.

**What is checked:**

- By default only the first 128 KB of a request body. Larger requests are not refused for their size.
- A request with more than 4000 parameters is refused.
- Events are kept for 7 days by default. They hold the rule number, time, host, method, IP and request ID, never paths or content.
- Reports go to `POST /_berth/security-events`, at most 50 events and 16 KB at a time, signed in the `Berth-Signature` header. Each key may send 20 events a second.

**Command line:** [waf get](/docs/commands/waf-get), [waf set](/docs/commands/waf-set), [waf events](/docs/commands/waf-events), [waf rule-add](/docs/commands/waf-rule-add), [waf presets](/docs/commands/waf-presets), [waf detections](/docs/commands/waf-detections), [waf release](/docs/commands/waf-release), [waf ip-blocks](/docs/commands/waf-ip-blocks), [waf ip-block](/docs/commands/waf-ip-block), [waf ip-unblock](/docs/commands/waf-ip-unblock), [waf event-key-create](/docs/commands/waf-event-key-create). The platform switch is [platform waf-set](/docs/commands/platform-waf-set).
