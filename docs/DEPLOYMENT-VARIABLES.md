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

`PR_NUMBER` and `PREVIEW_URL` remain compatibility aliases for `BERTH_PR_NUMBER` and `BERTH_PREVIEW_URL`. All URLs include `https://`. Inapplicable fields and URLs for internal services or environments without domains are omitted so applications can use their own fallbacks.

`BERTH_PROJECT_PRODUCTION_URL` resolves the current service, never another service in the project. It prefers the first production custom domain, otherwise a generated domain. Without a production domain it is omitted; it never falls back to a preview domain. A preview without its own domain can still receive the production URL.

The PR number describes the environment. Services from other repositories in that preview also receive it; this does not mean their code comes from that PR.

## Build and runtime usage

- Local Railpack and Worker application install/build scripts read these values directly from the environment.
- Dockerfile builds receive non-secret build arguments. Declare the relevant `ARG` in each stage that needs it.
- GitHub Actions receives `config.build_env` in Berth's reusable workflow, which supports Dockerfile build arguments and Railpack build environments. Custom workflows must consume that field themselves.
- Ordinary services, Workers, predeploy commands, and Cron command containers receive runtime metadata automatically. Editor Workers retain `BERTH_WORKER_REVISION` and do not receive a Git SHA. Image and database services also omit Git SHA.

Dockerfile example:

```dockerfile
FROM node:22 AS build
WORKDIR /app
COPY . .
ARG BERTH_ENV
ARG BERTH_DEPLOYMENT_ID
ARG BERTH_GIT_COMMIT_SHA
RUN npm ci && npm run build
```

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
