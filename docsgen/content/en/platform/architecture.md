---
nav: Architecture
summary: The parts of Berth, the path of a visitor's request, what a deployment goes through, what happens when a part fails, and which ports to open
---

# Architecture

Berth is an app platform that runs on your own servers. You give it code, and it takes care of building, running, domains and certificates, monitoring and backups.

## What Berth is made of {#overview}

Read it from top to bottom: how you use it, where visitors come in, what the platform does for you, and where data is kept. Monitoring is on the left and servers are on the right.

```diagram:berth-layers
How you use it: console, CLI and Git, AI tools and API
Where visitors come in: Traefik (domains and HTTPS), Berth Edge (cache and static sites), protection, sign-in, balancing
Control panel, berth-panel: build and deploy, approvals, team and roles, secrets
Runs your programs, berth-agent: sites and APIs, background jobs, cron jobs, Workers, gRPC services, sandboxes, GitHub runners, templates
Built-in capabilities: KV cache, queues, delayed jobs, config, feature flags
Monitoring: logs, metrics, traces, alerts
Servers: your own, cloud machines, private network, gVisor isolation
Where data is kept: databases, D2, KV, object storage, image registry, telemetry
```

Most of these are optional. Turn them on when you need them.

## How the servers work together {#servers}

These features are spread over servers with three roles. The **control server** manages everything, **ingress servers** receive visitors and **worker servers** run your programs. One server can do all three when you start. Add more later.

```diagram:berth-architecture
Visitors -> ingress servers: Traefik receives HTTPS; Berth Edge does caching, sign-in, the firewall and static sites
Ingress servers -> worker servers: forward the request
You and your team (console, CLI, Git push, AI tools) -> control server: berth-panel, panel database, image registry, Headscale private network
Control server -> ingress servers: routes and certificates
Control server -> worker servers: deploy, stop, scale
Worker servers: your services, databases and storage, sandboxes and CI, plus berth-agent, berth-dataplane and berth-builder
```

Solid lines are visitor requests and dashed lines are management. The two paths are separate: a visitor to your site never goes through the panel.

## What each part does {#components}

| Name | Where | What it does |
|---|---|---|
| `berth-panel` | Control server | The console and the API. Decides which server runs what, gets certificates and sends alerts |
| Panel database | Control server | Stores projects, settings and encrypted variables. SQLite by default, or PostgreSQL |
| Image registry | Control server | Stores built images so every server can fetch them |
| Headscale | Control server | Joins your servers into one [encrypted private network](/docs/platform/mesh) |
| Traefik | Ingress servers | Receives HTTPS and finds the service for the domain |
| Berth Edge | Ingress servers | Caching, sign-in protection, firewall and traffic statistics. Also serves static sites directly |
| `berth-agent` | Every server | Takes instructions from the panel, starts and stops containers, sends back logs and metrics |
| `berth-dataplane` | Every server | Connects services on different servers and answers internal names |
| `berth-builder` | Servers that build | Turns code into images. Starts for a build and exits afterwards |

There are also four optional plugins: a firewall rule set, JavaScript rules, routing by region and OpenTelemetry. All are off by default and use nothing until you turn them on. See [Platform plugins](/docs/platform/plugins).

If you run out of servers, Berth can also start machines at a cloud provider and delete them when they are no longer needed. See [Cloud compute](/docs/platform/cloud-compute).

## When a visitor opens your site {#request}

```diagram:sequence
title: The path of one visit
actors: Visitor | Traefik | Berth Edge | Your service
Visitor -> Traefik: Open https://your-domain
Traefik -> Berth Edge: Pass to the right site
Berth Edge -> Berth Edge: Check sign-in, firewall and cache
Berth Edge -> Your service: Forward the request
Your service --> Berth Edge: Return the content
Berth Edge --> Visitor: Show the page
note: Cached content and static sites are returned by Berth Edge right away
```

- If the service runs on another server, the request travels over the encrypted private network.
- If the service has several copies, only healthy ones receive requests.
- Every request has an ID you can use to find its log lines. See [X-Berth headers](/docs/apps/headers).
- gRPC services skip Berth Edge. Traefik forwards to them directly.

## When you deploy a new version {#deploy}

```diagram:sequence
title: The path of one deployment
actors: You | berth-panel | Build server | Worker server | Ingress server
You -> berth-panel: Push code
berth-panel -> Build server: Start the build
Build server --> berth-panel: Image is ready
berth-panel -> Worker server: Start the new version
Worker server --> berth-panel: Health check passed
berth-panel -> Ingress server: Send visitors to the new version
berth-panel -> Worker server: Stop the old version
berth-panel --> You: Live
note: If the health check fails, visitors are not switched and the old version keeps running
```

The old version finishes the requests it is handling before it stops, so visitors usually notice nothing. Services with a data disk are the exception. Two versions must not write to the same data, so the old one stops before the new one starts, with a short interruption.

## When a part fails {#failures}

| What fails | What happens |
|---|---|
| The panel stops | Live sites keep working. You cannot deploy, change settings or autoscale for now, and certificates are renewed once the panel is back |
| `berth-agent` restarts | Running programs and open connections are not affected. It reconnects to the panel by itself |
| One worker server is lost | Services with copies on other servers keep working. Those that ran only there are down |
| The only ingress server is lost | Your sites are unreachable. Use at least two ingress servers for sites that matter |
| A plugin crashes | It restarts by itself and does not take your programs down |

If one server has all three roles and it fails, your sites and the panel go down together. Make regular [backups](/docs/apps/services#databases) and keep them somewhere else.

## Which ports to open {#ports-storage}

Only these matter for the internet:

| Port | Where to open it | Used for |
|---|---|---|
| 80 and 443 | Ingress servers | Sites, the panel and getting certificates |
| UDP 3478 | Control server, with the private network | Helps servers find each other |
| UDP 41641 | Every server, with the private network | Direct traffic between servers. It works without it, but takes a slower detour |
| 20000 to 29999 | Only if you [open TCP or UDP ports](/docs/apps/services#public-ports) | Game servers, MQTT and similar |

Worker servers connect to the panel themselves, so they need no open management port. They must be able to reach TCP 7001 on the control server. Allow only the IPs of those servers in your firewall. With the private network this is needed only while a server joins, and later traffic stays inside the network.

The ports below are internal. **Do not open them to everyone**:

| Port | Used for |
|---|---|
| 7000 | The panel's pages and API, which Traefik serves to the outside |
| 7001 | `berth-agent` connects to the panel. Both sides must show a certificate |
| 8085 | Headscale |
| 7300 | Programs read config and send OpenTelemetry data (HTTP) |
| 7301 and 7302 | Programs read and write KV |
| 7303 | Programs send OpenTelemetry data (gRPC) |
| 7305 and 7306 | Programs read and write object storage |

## Where data is stored {#data}

| Data | Location |
|---|---|
| Projects, settings, members and encrypted variables | The panel database |
| Metrics, traffic statistics and traces | Separate files on the control server, kept apart for each team |
| Your databases and data disks | The worker server that runs them |
| Files of static sites | The control server, or S3 if you set it up |
| Backups | The S3 storage you set up |

A backup of the panel does not include your databases and data disks. [Back them up separately](/docs/apps/services#databases).

## How Berth keeps things safe {#security}

- **Teams cannot see each other.** Every query is limited to your team. Asking for someone else's project returns "not found", not "forbidden".
- **Programs run in a sandbox.** On servers with gVisor, your program runs inside it and cannot reach the server's kernel directly. It also cannot read files on the server or control other containers.
- **Secrets are not shown by accident.** Variables are stored encrypted and lists show only the last 4 characters. Secrets in logs become `***` before the logs leave the server.
- **Secrets used in a build do not stay in the image.**
- **Code from strangers does not run by itself.** A PR from someone else's fork deploys only after a team member approves it. Previews do not get production variables either.

## Read more {#next}

- [Platform plugins](/docs/platform/plugins)
- [Use Podman instead of Docker](/docs/platform/podman)
- [OpenTelemetry: see where a request went](/docs/platform/otel)
- [Full engineering design](https://github.com/evumi/berth/blob/main/docs/ARCHITECTURE.md), for people who want to change the code
