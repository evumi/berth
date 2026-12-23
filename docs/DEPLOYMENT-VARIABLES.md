# Deployment variables

**English** | [简体中文](DEPLOYMENT-VARIABLES.zh-CN.md)

Berth injects the following non-secret metadata automatically. `BERTH_ENV` identifies the environment type; `BERTH_ENVIRONMENT` is its name, such as `production` or `pr-42`.

| Variable | Meaning / example | Availability |
|---|---|---|
| `BERTH` | Always `1` | Build and runtime |
| `BERTH_ENV` | `production` or `preview` | Build and runtime |
| `BERTH_ORG_ID` | Organization ID | Build and runtime |
| `BERTH_PROJECT_ID` | Project ID | Build and runtime |
| `BERTH_DEPLOYMENT_ID` | Current deployment ID | Build and runtime |
| `BERTH_SERVICE` | Service slug | Build and runtime |
| `BERTH_SERVICE_ID` | Service ID | Build and runtime |
| `BERTH_ENVIRONMENT` | Environment name | Build and runtime |
| `BERTH_ENVIRONMENT_ID` | Environment ID | Build and runtime |
| `BERTH_GIT_COMMIT_SHA` | Actual checked-out Git commit SHA | Build and runtime; Git sources only |
| `BERTH_PR_NUMBER` | PR associated with the preview environment | Build and runtime; PR previews only |
| `BERTH_PUBLIC_URL` | Current environment's public URL; prefers a custom domain, then a generated domain | Build and runtime; public services with a domain |
| `BERTH_PROJECT_PRODUCTION_URL` | This service's production public URL, including in preview deployments | Build and runtime; public services with a production domain |
| `BERTH_PREVIEW_URL` | Preview URL; prefers a generated domain, otherwise the first bound domain | Build and runtime; public previews with a domain |
| `BERTH_SERVICE_HOST` | Stable service DNS name within the same project and environment | Runtime only |
| `PORT` | The service's port | Runtime; services with a port, only when no `PORT` variable is defined for the service |

`PR_NUMBER` and `PREVIEW_URL` remain compatibility aliases for `BERTH_PR_NUMBER` and `BERTH_PREVIEW_URL`. All URLs include `https://`. Inapplicable fields and URLs for internal services or environments without domains are omitted so applications can use their own fallbacks.

`BERTH_PROJECT_PRODUCTION_URL` resolves the current service, never another service in the project. It prefers the first production custom domain, otherwise a generated domain. Without a production domain it is omitted; it never falls back to a preview domain. A preview without its own domain can still receive the production URL.

The PR number describes the environment. Services from other repositories in that preview also receive it; this does not mean their code comes from that PR.

`PORT` is a default, not a reservation: Berth injects the service's port only when the service has no `PORT` variable of its own (set on the service or inherited). If you define one, your value wins, which suits images that run their own proxy in the container and listen on a different port.

## Reaching a sibling service by name

Services of one project environment reach each other by name. Use the fully qualified
`<service-slug>.agent.berth.internal`. Berth's DNS for the environment answers it (Berth's agent
on the node, 5 s TTL), whether the sibling runs on the same node or on another, and it leads
only to copies that are routed (healthy and taking traffic): a copy that is still starting, or
draining during a redeploy, is not returned. A redeployment that moves a service therefore
never breaks the name. Programs with their own resolver (nginx, HAProxy, Envoy, many Go and
Java clients) ignore the search list: give them this fully qualified name.

The bare `<service-slug>` also works for programs that use the system resolver and its search
list; the system resolver tries the fully qualified name first, so it gets the same answer. A
program that asks for the bare name without a search list (some clients, a lookup sent straight
to the engine) gets the node's own container of that service when there is one, whatever its
state, with the engine's long TTL (600 s on Docker), and otherwise the same answer as above.

Exceptions: a node whose agent does not run Berth's DNS (the forwarder is off, the agent is
not root, or it cannot bind port 53) has no search list. There the fully qualified name
resolves for a sibling on another node, but for a sibling on the node itself only the bare
`<service-slug>` works. The same holds for a sibling copy published on a loopback address (a
container created before its node joined the mesh) until it is redeployed.
The name is scoped to the project environment, as the bare name is: a service of another
project, environment (a preview included) or organization does not resolve it.

There is no way to reference a sibling's variables (`BERTH_SERVICE_HOST` exists only in the
service's own container; the only reference syntax is `${{ org.NAME }}`), so write the name by
hand in the compose file or template. The name needs nothing on the sibling, but the client
container must use Berth's DNS: a container created before its node's agent provided it (a
legacy container) needs one redeployment.

Example, an nginx in front of a sibling service `api` on port 8080:

```nginx
# Docker: the container's resolver is 127.0.0.11. On Podman it is the network's gateway
# (the first nameserver in /etc/resolv.conf); the official nginx image can fill it in:
# set NGINX_ENTRYPOINT_LOCAL_RESOLVERS=1 and write ${NGINX_LOCAL_RESOLVERS} in a template.
resolver 127.0.0.11 valid=10s ipv6=off;

server {
  listen 80;
  location / {
    # A variable makes nginx resolve at request time and again after `valid`, so it follows the
    # sibling to another node and starts even when the sibling is not up yet.
    set $upstream http://api.agent.berth.internal:8080;
    proxy_pass $upstream;
  }
}
```

With a literal `proxy_pass http://api.agent.berth.internal:8080;` nginx resolves the name once at
start-up and exits if it does not resolve (the sibling is not up yet), then fails the
deployment after its restarts. With the variable form nginx starts, and a request while the
sibling is not up gets `502` (`could not be resolved (3: Host not found)`) until it is. Berth's
answer for this name has a 5 s TTL and nginx's `valid` replaces it, so keep `valid` short: a
longer one keeps the address of a copy that has gone for that long.

## What the app sees as the client address

The connection to your container comes from the ingress node, so the peer address is that node's mesh address, and it differs between ingress nodes. It is not the visitor. The ingress appends the real client address to `X-Forwarded-For`: trust the rightmost entry. A value the client supplied is kept to its left and can be forged, so do not read the first entry.

## Build and runtime usage

- Local Railpack and Worker application install/build scripts read these values directly from the environment.
- Dockerfile builds receive non-secret build arguments. Declare the relevant `ARG` in each stage that needs it.
- GitHub Actions receives `config.build_env` in Berth's reusable workflow, which supports Dockerfile build arguments and Railpack build environments. Custom workflows must consume that field themselves.
- Ordinary services, Workers, predeploy commands, and Cron command containers receive runtime metadata automatically. Editor Workers retain `BERTH_WORKER_REVISION` and do not receive a Git SHA. Image and database services also omit Git SHA.

Dockerfile example:

```dockerfile
FROM node:22 AS build
WORKDIR /app
COPY package.json package-lock.json ./
RUN npm ci
COPY . .
ARG BERTH_ENV
ARG BERTH_DEPLOYMENT_ID
ARG BERTH_GIT_COMMIT_SHA
RUN npm run build
```

A `RUN` after an `ARG` runs again whenever the value changes, and `BERTH_DEPLOYMENT_ID` changes in every deployment: declare these arguments after the step that installs dependencies. The builds Berth generates do the same: the install step is reused until the lockfile or one of your build variables changes, and the build step runs in every deployment.

Node.js / Bun runtime example:

```js
const isPreview = process.env.BERTH_ENV === 'preview'
const deploymentId = process.env.BERTH_DEPLOYMENT_ID
const baseURL = process.env.BERTH_PUBLIC_URL ?? 'http://localhost:3000'
```

These names are platform-owned. User-defined values cannot override them or fabricate an inapplicable field. Berth does not automatically set `NODE_ENV`, `CI`, `VERCEL_*`, or framework-prefixed `NEXT_PUBLIC_*` / `VITE_*` variables. Applications must explicitly select any non-secret values they want to expose in browser artifacts.

Git SHA comes from the actual build result, not a branch name, an environment's latest head, or an editor revision. Rollbacks reuse an image: the runtime deployment ID belongs to the new deployment, while the SHA identifies the recorded source commit of the original image. IDs, environments, and URLs compiled into static artifacts still belong to the original build. Reusing an image across environments does not rewrite those artifacts.

## Org variables

Values that many services share (database URLs, API keys) can be defined once under
**Org settings → Variables** (or `berth org-variable set`). A service receives an org variable
when it is in a selected project or is a selected service (nothing selected: every project).
Production environments receive it by default; preview environments only when the variable
allows previews. Platform and database services never inherit org variables.

Precedence, highest first: **service variable > environment variable > org variable**. To use
an org value under another name, or inside a longer value, reference it explicitly:

```
DATABASE_URL=postgres://app:${{ org.DB_PASSWORD }}@db.internal/app
```

A reference to an org variable that does not apply to the service stays literal. Org variables
are secrets: hidden in the UI, API and CLI unless a member reveals one (audited), and redacted
from logs. Mark one as build-time to mount it as a BuildKit secret during builds. Running
services pick up a change at their next deployment; after saving, the panel lists the affected
services and redeploys them in one action.

## Credentials and upgrades

These variables are public deployment metadata. Config, KV, Cron, Queues, Alarms, and S3 capability credentials remain runtime-only and are not automatically exposed to builds. User build secrets still use BuildKit secret mounts and are never converted to build arguments. Log matching exempts only the explicit metadata allowlist; unknown `BERTH_*` variables remain private, and values shared with a private variable are still redacted.

Upgrade agents before the panel. For Actions, update the reusable-workflow reference to a version containing this feature and update the panel's trusted workflow references accordingly. Upgrading does not restart existing services; redeploy to receive the new variables.

Build metadata is read during the build, and runtime metadata when the container is created. Redeploy after changing domains. Rebuild as well if a URL compiled into static artifacts needs to change.
