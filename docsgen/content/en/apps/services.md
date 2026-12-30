---
nav: Run and manage services
summary: Pick the right kind of service, deploy on push, add copies under load and roll back when something breaks, plus approvals, backups, domains and ports
---
# Run and manage services

In Berth, every program you run is a **service**: a website, an API, a background job. Find what you want to do below.

| What you want to do | Where to look |
|---|---|
| Decide which kind of service to create | [Choose a kind](#kinds) |
| Update the app when you push code | [Deploy on push](#git) |
| Handle more traffic | [Add copies](#scaling) |
| Fit more services into the team's memory quota | [Set memory](#memory) |
| Undo a bad version | [Roll back and pause](#rollback) |
| Have someone approve releases | [Release approvals](#releases) |
| Limit what teammates can do | [Roles](#roles) |
| Deploy from CI or another system | [Trigger a deployment from outside](#ci-status) |
| Use one variable in several services | [Shared variables](#variables-export) |
| Add a domain with HTTPS | [Domains and certificates](#dns) |
| Open a port for a game or MQTT server | [Open TCP and UDP ports](#public-ports) |
| Protect your data | [Back up and restore](#databases) |

New here? Start with [your first deployment](/docs/cli/first-deploy).

## Choose a kind {#kinds}

| What you run | Kind | Good to know |
|---|---|---|
| A website or HTTP API | `http` (default) | Enter the port your program listens on |
| A gRPC API | `grpc` | The port is required, and the program must implement the standard gRPC health check |
| A program with no address, such as a queue consumer | `background` | Set the port to `0`. It cannot have a domain |
| Only HTML, CSS and JS files | `static` | Runs no container. See [Publish a static website](/docs/apps/static-sites) |

Berth uses a **health check** to decide whether a new version works. For an `http` service you can enter a path such as `/healthz`. If you leave it empty, Berth only checks that the port accepts connections. When the check fails, the new version does not go live and the old one keeps running.

After you change the kind or the health check, deploy once more for it to take effect.

The domain of a gRPC service cannot use access protection, a blocking WAF or scripts. It answers `EDGE_UNAVAILABLE` if one is on.

## Deploy on push {#git}

Once a Git repository is connected, a push to the branch you chose deploys to production. With PR previews turned on for the project, every PR also gets its own address, so you can try it before merging.

```diagram:sequence
title: From a PR to production
actors: You | Git host | Berth panel | Your server
You -> Git host: Open a PR
Git host -> Berth panel: There is new code
Berth panel -> Your server: Deploy a preview
Berth panel --> Git host: Post the preview address
You -> Git host: Merge to main
Git host -> Berth panel: There is new code
Berth panel -> Your server: Deploy to production
Your server --> Berth panel: Health check passed
Berth panel --> Git host: Mark as deployed
note: A PR from someone else's fork never deploys by itself. A team member must approve it
```

- **GitHub**: install the GitHub App from the console, then pick a repository.
- **GitLab and Gitea**: connect with an access token. Self-hosted servers work too. In the CLI, use [git connect](/docs/commands/git-connect).
- **Run your tests first**: use the [GitHub Action](/docs/cli/action).

Previews do not receive production variables, so code nobody has reviewed cannot read your real secrets. Copy over the ones a preview needs.

## Add copies {#scaling}

When traffic grows, run several copies of the same service and Berth spreads the requests over them. Nothing is rebuilt:

```bash
berth service scale --org org_example --service svc_example --replicas 3
```

Berth can also do this for you. This keeps one copy in quiet times and adds up to four, aiming for about 70% CPU use:

```bash
berth service update --org org_example --service svc_example \
  --autoscale '{"min":1,"max":4,"cpu_percent":70}'
```

- Besides CPU, it can follow memory, requests per second, response time and the number of requests being handled at once.
- Autoscaling works in production only, with up to 20 copies per service.
- Your team's quota counts the maximum, so the example above counts as four.
- A service that keeps data on its own disk cannot add copies this way, because each copy would have different data. Move the data to a database or object storage first.
- To see when copies were added, or why not, use [service scale-events](/docs/commands/service-scale-events).

## Set memory {#memory}

A service has two memory numbers:

- **Memory limit**: the most one copy may use. A copy that goes over it is stopped and restarted.
- **Memory reservation**: what the team's memory quota counts, times the number of copies. Left at `0`, the whole limit counts.

If an app normally needs 512 MB and only sometimes reaches 1 GB, reserve 512 and keep the limit at 1024. It then takes 512 MB of the quota instead of 1024:

```bash
berth service update --org org_example --service svc_example \
  --memory 1024 --memory-request 512
```

The reservation must be at least a quarter of the limit. It is a number for planning: it does not set memory aside on the server. If many services go past their reservation at the same moment, a server can run out of memory. The quota page and the nodes page show how much is really in use.

When a whole server runs out of memory, the system stops previews first, then ordinary services, and databases last. To change the order for one service, use **When the node runs out of memory** in its settings, or `--memory-priority low`, `normal` or `high`. It applies from the next deployment.

## Roll back and pause {#rollback}

**A new version is broken**: open **Deployments** on the service, find an earlier version that worked and roll back to it. Berth reuses the image of that version and builds nothing. Or use the CLI:

```bash
berth deployment rollback --org org_example --deployment dep_example --wait
```

A rollback changes the program only. It does not undo changes in your database.

**You do not need the service for now**: [pause it](/docs/commands/service-pause). Its containers stop in every environment and its address says that the service is paused. Settings, variables, domains and data stay. When you [resume](/docs/commands/service-resume), the same version starts again and Berth catches up on pushes it missed.

## Release approvals {#releases}

If production should not change at any moment, set the rules under release controls in the project's settings:

- **Who can deploy and who can approve**, by role.
- **How many people must agree**, from 0 to 3. You can also stop people from approving their own release.
- **When releases are not allowed**, such as from Friday afternoon to Monday morning, or over a holiday.

Approve a waiting deployment in the console. People who linked a chat account can also press a button in Telegram, Slack, Feishu or Discord.

A blocked period never stops a rollback, so you can always go back when something breaks. Rollbacks need no approval either, unless you turn that on.

For the CLI, see [org release-policy](/docs/commands/org-release-policy).

## Roles {#roles}

| Role | What they can do |
|---|---|
| `owner` | Everything, including members and team settings |
| `eng` | Create and change services, domains, ports, storage and backups |
| `qa` | Deploy, manage variables, handle errors and alerts, and approve releases when the rules allow it |
| `viewer` | Look, but not change anything |

You can also limit a person to certain projects. They do not see the others. In the CLI, use [project member-set](/docs/commands/project-member-set).

## Trigger a deployment from outside {#ci-status}

| Your situation | What to use |
|---|---|
| GitHub Actions | The [GitHub Action](/docs/cli/action). GitHub stores no password |
| GitLab CI, Jenkins and others | A [machine token](/docs/commands/org-machine-token-create), limited by role, project and source IP, valid for up to 365 days |
| Another system that only needs to say "deploy now" | A [deploy hook](/docs/commands/service-deploy-hook-create), a secret that can only deploy this one service |

Tokens and hook secrets are shown only once, so save them in your CI's secret settings right away. [Deploy from CI](/docs/cli/ci) has the exact steps.

## Shared variables {#variables-export}

When several services need the same value, such as the key of an outside service, define it once for the team. You choose whether it applies to production, previews, certain projects or certain services.

Before changing one, [org-variable affected](/docs/commands/org-variable-affected) shows which services use it.

A saved variable shows only its last 4 characters. People with permission can reveal the full value, and each time is recorded.

**Moving to another team or panel**: [org export](/docs/commands/org-export) writes projects, services, variable names and domains to a file, without the values unless you ask for them. [org import](/docs/commands/org-import) reads it back. Add `--dry-run` first to see what would happen without changing anything.

## Domains and certificates {#dns}

Add your own domain on the service's **Domains** page. Berth gets the HTTPS certificate and renews it.

If your domain is with one of these providers, connect the account and Berth can also add the DNS records for you and get wildcard certificates such as `*.example.com`:

Cloudflare, Alibaba Cloud DNS, Tencent Cloud DNSPod, Baidu Cloud DNS, AWS Route 53, DigitalOcean and Hetzner.

Any other provider works too. Add the DNS record yourself as the page shows.

## Open TCP and UDP ports {#public-ports}

Websites and APIs only need a domain, so skip this for them. Open a port only for programs that do not speak HTTP, such as a game or MQTT server. Add it under **Networking** in the service's settings, in one of two ways:

| Mode | Where clients connect | Good for |
|---|---|---|
| Forwarded | A server you choose, which passes traffic to the service | TCP, as a first choice. Several copies work and updates cause no interruption |
| Direct | The server that runs the service | UDP, which only works this way |

In direct mode only one copy can run. An update stops the old version before it starts the new one, so there is a short interruption.

Ports 20000 to 29999 are available by default. Anyone can connect to an open port, so it is best to enter the IP ranges you allow. In the CLI, use [service public-ports-set](/docs/commands/service-public-ports-set).

## Back up and restore {#databases}

**Databases**: set an S3 storage location for the team, then choose hourly, daily, weekly or monthly backups for the database.

**Restore**: pick a backup and restore it into a **new database**. Switch over once the data looks right. The original database is not touched. In the CLI, use [service backup-restore](/docs/commands/service-backup-restore).

**A service's own data disk** can be backed up too, either while it runs or with a short stop so that the files match each other.

**Bringing data from elsewhere**: for PostgreSQL, MySQL and MongoDB, upload a dump or enter a download address. See [database import-url](/docs/commands/database-import-url).

**Encrypted backups**: an owner can set a [backup passphrase](/docs/commands/org-backup-encryption-set) of at least 16 characters. Backups made after that are encrypted.

## Read more {#related}

- [Get a message when a deployment succeeds or fails](/docs/platform/notifications)
- [See which services a request went through](/docs/platform/otel)
- [What your app can read from request headers](/docs/apps/headers)
