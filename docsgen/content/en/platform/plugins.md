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

Checks each request before your program sees it and recognises attacks such as SQL injection and scanners. You can also write your own rules, fend off floods of bots and ban suspicious visitors for a while. At first it only records and blocks nothing.

Setup, flow charts and what to do when a real visitor is blocked are in [Firewall](/docs/platform/waf).

## JavaScript extensions: write your own rules {#moe}

A few lines of code change how requests, deployments, webhooks and notifications are handled, without changing your program. For example, put up a maintenance page, or allow only manual deployments to production.

Writing, testing and activating them are covered in [JavaScript extensions](/docs/platform/extensions).

## Geographic routing: use the nearest copy {#geo}

When a service has copies in several places, visitors are sent to the nearest one first. It does not add copies and does not control DNS.

The steps are in [Geographic routing](/docs/platform/geo-routing).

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
