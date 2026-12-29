---
nav: Platform plugins
summary: What the four optional plugins do, whether you need them, where to turn them on, and what to set in your project afterwards
---
# Platform plugins

Berth has four plugins. All are off by default and use no memory until you need them. Each solves a specific problem.

| You want to | Turn on | Runs on |
|---|---|---|
| Stop attacks such as scanning and injection | [Firewall](#waf) | Ingress servers |
| Decide with a few lines of code how requests and deployments are handled | [JavaScript extensions](#moe) | Ingress servers |
| Send visitors to the copy of a service nearest to them | [Geographic routing](#geo) | Ingress servers |
| See where a request is slow or fails | [OpenTelemetry](#otel) | Worker and ingress servers |

## How to turn one on {#enable}

There are two steps, and nothing happens until you have done both:

1. **A platform administrator turns on the plugin.** Open **Plugins** in the sidebar, choose one, switch it on and save.
2. **Enable it in a project or service.** Turning a plugin on only makes it available. It does not change any existing website. The sections below say where to enable each one.

```diagram:sequence
title: What happens when you turn on a plugin
actors: Platform admin | Berth panel | Ingress server | Project member
Platform admin -> Berth panel: Switch the plugin on
Berth panel -> Berth panel: Download, check the signature
Berth panel -> Ingress server: Ask it to install
Ingress server -> Ingress server: Check again and start
Ingress server --> Berth panel: Running
Project member -> Berth panel: Enable it in a project
Berth panel -> Ingress server: Send the project's settings
note: Turning a plugin off stops it, and your settings are kept
```

The first time takes a moment to download. The plugin page lists the state of every server. Once they all show "Running" or "Enabled" you are set.

## Firewall: stop attacks {#waf}

It checks each request before your program sees it and recognizes common attacks such as SQL injection, cross-site scripting and scanners. The rules come from the widely used OWASP rule set, so you do not have to write them.

**Enable it in a project**: project settings → **Previews & access** → **Firewall**. Production and previews are set separately.

**Do it in this order so that real users are not blocked by mistake:**

1. Start with **Record only**, which is the default. It blocks nothing and notes what it would have blocked.
2. Use your site normally for a few days, then look under **Events** for normal requests that were recorded.
3. If there are any, allow that rule under **Rule exclusions**. If the site is an API for a mobile app or a separate front end, you usually also need to allow PUT/PATCH/DELETE and common API bodies, or those requests look suspicious.
4. When there are no false alarms, switch to **Block**. Blocked visitors see a 403 page.

You can also:

- **Write your own rules.** Block by path, method, source IP, country or User-Agent, or limit how often each IP may call. Starting from a preset is quickest.
- **Use attack mode.** Turn it on while bots are flooding your site. A visitor's browser solves a small puzzle before it gets in, which people barely notice. Anything that is not a browser, such as an app's API calls or a webhook, is stopped with 429, so add those paths to the bypass list. Attack mode does not need the firewall plugin.

**Good to know:**

- The firewall checks requests, not the content of the pages you return.
- It checks the first 128 KB of a request body by default. Larger requests are not refused for their size.
- If the plugin itself fails, requests are let through by default so your site stays up. If security matters more, change this to reject (503).
- Behind Cloudflare, the visitor's real IP is recognized automatically. For another proxy, enter its address ranges in the plugin's settings.
- Events are kept for 7 days by default and never contain the content of a request.

Command line: [waf get](/docs/commands/waf-get), [waf set](/docs/commands/waf-set), [waf events](/docs/commands/waf-events). The platform switch is [platform waf-set](/docs/commands/platform-waf-set).

## JavaScript extensions: write your own rules {#moe}

Some needs are too small to change and redeploy a program for. Write a few lines of JavaScript instead, and Berth runs them at the right moment.

| Type | When it runs | What it can do | Where to write it |
|---|---|---|---|
| Request rule | Before each request reaches your program | Allow, block, redirect, or answer with text | Project settings → Extensions |
| Deployment policy | Before each deployment starts | Allow or refuse the deployment | Project settings → Extensions |
| Webhook converter | When another system sends a notification | Turn its format into "deploy" or "ignore" | Project settings → Extensions |
| Notification template | Before each notification is sent | Rewrite the title and text | The organization's notification settings |

For example, to redirect an old address to a new one:

```js
export default function (input) {
  if (input.path === '/old-pricing') {
    return { action: 'redirect', location: '/pricing', status: 301 }
  }
  return { action: 'allow' }
}
```

**How to work with it**: the editor has ready-made examples. Change one, select **Run test** to see the result, **Save as new version**, then **Activate**. Saved versions are kept, so you can switch back at any time.

**Limits**:

- A script cannot reach the network or read files, and does not see cookies, headers or request bodies.
- A request rule may run for 50 milliseconds, other types for 250. The code may be up to 64 KB.
- If a request rule fails, the request is let through by default. You can choose to refuse it instead.
- If a notification template fails, the built-in text is used, so no notification is lost.

OpenTelemetry has three script types of its own. See [scripts and alerts for OTel](/docs/platform/otel#hooks-alerts).

Command line: [script create](/docs/commands/script-create), [script test](/docs/commands/script-test), [script bind](/docs/commands/script-bind).

## Geographic routing: use the nearest copy {#geo}

When a service has copies in several places, such as Hong Kong and the western United States, this sends visitors from Hong Kong to the Hong Kong copy first.

**Setting it up:**

1. On the **Nodes** page, give each server a region such as `hk` or `us-west`, based on where the machine really is.
2. Under **Plugins → Geographic routing**, turn it on and write the rules: visitors from which country prefer which regions. Countries use two-letter codes such as `CN` and `US`.
3. In the service, open **Settings → Networking** and turn on regional preference for production or previews.

If no healthy copy is available in the preferred region, the default server or a copy elsewhere is used, so the site still opens.

**What it does not do:**

- It does not add copies in other places. Add them in the service's settings.
- It does not decide which ingress server a visitor reaches first. Your DNS does.
- It is not available for services with a data disk, databases and services that are not public, because their data lives in one place.

Once it is on, your program can also read the visitor's country from the `X-Berth-Client-Country` header. For the city, turn on city-level location headers, and the ingress servers download about 130 MB more data. IP locations are approximate, so do not rely on them where accuracy is required.

Command line: [platform geo-set](/docs/commands/platform-geo-set), [service geo-set](/docs/commands/service-geo-set).

## OpenTelemetry: see where a request is slow {#otel}

Logs tell you what happened. This tells you where the time went. It draws a timeline of the services a request passed through, the database queries it made, and which step was slowest.

**Enable it in a project**: project settings → **Capabilities**, and turn on OpenTelemetry. Then add an OpenTelemetry SDK to your program. Berth fills in the address and key.

The [OpenTelemetry guide](/docs/platform/otel) covers the rest.

## Do plugins affect security or speed? {#isolation}

- **Nothing while they are off.** No download, no process, no memory.
- **A failing plugin does not take your site down.** The firewall, JavaScript extensions and OpenTelemetry are separate programs with a memory limit, and restart by themselves after a crash. Geographic routing is only a lookup file inside the ingress.
- **Plugins cannot reach the network.** Those three programs run isolated, with no network and no administrator rights.
- **Only official releases are installed.** The panel and the server each check a signature or checksum, and install nothing that does not match.

### Technical details of the isolation

Plugins run as UID/GID `65534` in a minimal `chroot` with their own network, process, IPC and mount namespaces. cgroup v2 limits their resources: 64 processes, and the memory set for the plugin. They talk to `berth-agent` only through a private Unix socket and stop with it. The panel checks the minisign signature of the release files with a built-in public key, the server then checks the SHA-256, and the plugin's version must equal the agent's.

## If a plugin does not install {#troubleshooting}

| What you see | What to do |
|---|---|
| It stays on "Pending" or "Installing" | The server is downloading. Check that it can reach the panel, and that the panel can reach the internet |
| It says the agent must be upgraded | Upgrade that server to the panel's version on the **Updates** page |
| The firewall shows "Failed" | Retry the installation from the plugin's settings |
| The project says the platform has not turned it on | Ask a platform administrator to turn it on under **Plugins** |
| All plugins are fine but your site is unchanged | The second step is probably missing: enable it in the project or service |
