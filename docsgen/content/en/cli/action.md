---
nav: GitHub Action
summary: Deploy static sites, images and source from a workflow
---
# Deploy with the GitHub Action

[`evumi/berth-deploy`](https://github.com/evumi/berth-deploy) makes Berth one step of a GitHub Actions workflow. GitHub runs your tests; when they pass, the step deploys, prints the deployment log and waits until the new version is live. If the deployment fails, the step fails.

This page is for writing the workflow yourself. [`berth ci setup`](/docs/cli/ci) writes it for you and fills in every value.

## Choose what to deploy {#choose}

| Your service | Set in the step | What Berth does |
|---|---|---|
| Static site without a repository | `static-dir` or `static-archive` | Publishes the files the workflow built |
| Image service | `image` | Runs exactly the image the workflow pushed |
| Git service, Git Worker | nothing | Builds the commit the workflow tested |
| Any | `redeploy` or `rollback-to` | Starts the live version again, or returns to an earlier deployment |

One step makes one deployment, so set at most one of them. For a Compose stack, deploy each of its services in its own step or matrix job.

## Before you start {#prepare}

**1. Find the IDs.** They are not secret and can be written in the workflow.

```bash
berth project list --org org_example
berth service list --org org_example --project prj_example
berth environment list --org org_example --project prj_example
```

Use the environment whose kind is `production`.

**2. Turn off deploy-on-push** if the service is connected to its repository. Otherwise Berth also deploys every push by itself, without waiting for your tests. Preview environments keep working.

```bash
berth service update --org org_example --service svc_example --production-deploy manual
```

**3. Choose how the workflow signs in.**

| | Deploy trust | Machine token |
|---|---|---|
| Secret to store | None | `BERTH_TOKEN` in GitHub |
| Can deploy | One service, production only | The services of the token's project |
| Lifetime | 15 minutes per sign-in | Until it expires or is revoked |
| Needs | Panel v0.5.21 or newer with a public HTTPS address, repository on github.com | Any panel the runner can reach |

## Sign in without a token {#trust}

GitHub proves to Berth which repository and branch a job runs for. Create the trust once:

```bash
gh api repos/acme/web --jq .id
berth service deploy-trust-create --org org_example --service svc_example --env env_example \
  --repository acme/web --repository-id 123456789 --ref refs/heads/main
```

The first command prints the numeric repository ID, which stays the same when the repository is renamed. Use `--github-environment production` instead of `--ref` to require a GitHub environment, or give both and both must match. With `--repository-owner-id`, the trust ends when the repository is transferred to another owner. Your CLI sign-in needs the scopes `services:write` and `deploy`.

Then let the deploy job request an identity, and leave `token` out of the step:

```yaml
    permissions:
      id-token: write
```

[berth service deploy-trusts](/docs/commands/service-deploy-trusts) lists the trusts of a service, and [deleting one](/docs/commands/service-deploy-trust-delete) stops its sign-ins at once.

## Sign in with a machine token {#token}

An organization owner creates a token limited to the project:

```bash
berth org machine-token-create --org org_example --project prj_example --name ci-deploy \
  --role eng --scopes deploy,services:read,logs:read --expires-in-days 90
```

Save it as the repository or environment secret `BERTH_TOKEN`, and pass it to the step:

```yaml
          token: ${{ secrets.BERTH_TOKEN }}
```

`services:read` lets the step follow the deployment; `logs:read` lets it print the log.

## Static site {#static}

Save this as `.github/workflows/deploy.yml`. It builds the site in one job and publishes the same files in the next, so the job that can deploy never runs your dependencies.

```yaml
name: Deploy
on:
  push:
    branches: [main]
concurrency: berth-production
jobs:
  test:
    runs-on: ubuntu-latest
    permissions: { contents: read }
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-node@v4
        with: { node-version: 24, cache: npm }
      - run: npm ci
      - run: npm test
      - run: npm run build
      - uses: actions/upload-artifact@v4
        with: { name: site, path: dist, include-hidden-files: true }
  deploy:
    needs: test
    runs-on: ubuntu-latest
    permissions: { id-token: write }
    steps:
      - uses: actions/download-artifact@v4
        with: { name: site, path: dist }
      - uses: evumi/berth-deploy@v1
        with:
          panel: https://berth.example.com
          org: org_example
          service: svc_example
          environment: env_example
          static-dir: dist
```

- Every regular file in the directory is published, including hidden ones. A `.berthignore` in it leaves files out.
- Limits: 20,000 files, 32 MiB per file and 256 MiB in total. Symbolic links are refused.
- To publish a `.zip`, `.tar`, `.tar.gz` or `.tgz` you already have, use `static-archive` instead.

## Docker image {#image}

Needs a panel v0.5.21 or newer. The workflow pushes the image, then Berth runs it by digest, so a tag that moves in between changes nothing.

```yaml
name: Deploy
on:
  push:
    branches: [main]
concurrency: berth-production
jobs:
  test:
    runs-on: ubuntu-latest
    permissions: { contents: read }
    steps:
      - uses: actions/checkout@v4
      - run: make test
  image:
    needs: test
    runs-on: ubuntu-latest
    permissions: { contents: read, packages: write }
    outputs:
      digest: ${{ steps.push.outputs.digest }}
    steps:
      - uses: actions/checkout@v4
      - uses: docker/setup-buildx-action@v3
      - uses: docker/login-action@v3
        with:
          registry: ghcr.io
          username: ${{ github.actor }}
          password: ${{ secrets.GITHUB_TOKEN }}
      - id: push
        uses: docker/build-push-action@v6
        with:
          push: true
          tags: ghcr.io/acme/web:latest
          labels: org.opencontainers.image.revision=${{ github.sha }}
  deploy:
    needs: image
    runs-on: ubuntu-latest
    permissions: { id-token: write }
    steps:
      - uses: evumi/berth-deploy@v1
        with:
          panel: https://berth.example.com
          org: org_example
          service: svc_example
          environment: env_example
          image: ghcr.io/acme/web@${{ needs.image.outputs.digest }}
          verify-revision: true
```

- The service must already use the same image repository. A service set to `ghcr.io/acme/web:latest` accepts any digest of `ghcr.io/acme/web`, and nothing else.
- Berth pulls with the registry credential saved on the service. A private image needs one.
- With `verify-revision`, Berth refuses the image unless its `org.opencontainers.image.revision` label is the commit of this run.
- If you only push a moving tag, use `pull: true` instead of `image`. Berth then pulls the tag configured on the service again.

## Source, built by Berth {#source}

For Git services and Git Workers. Berth builds the commit the workflow tested, even when the branch has moved on.

```yaml
name: Deploy
on:
  push:
    branches: [main]
concurrency: berth-production
jobs:
  test:
    runs-on: ubuntu-latest
    permissions: { contents: read }
    steps:
      - uses: actions/checkout@v4
      - run: make test
  deploy:
    needs: test
    runs-on: ubuntu-latest
    permissions: { id-token: write }
    steps:
      - uses: evumi/berth-deploy@v1
        with:
          panel: https://berth.example.com
          org: org_example
          service: svc_example
          environment: env_example
```

`ref` builds another commit. It takes a commit SHA, not a branch or tag name.

## Roll back or restart by hand {#rollback}

A second workflow with a button in the Actions tab:

```yaml
name: Roll back
on:
  workflow_dispatch:
    inputs:
      deployment:
        description: Deployment to return to (dep_...). Empty restarts the live version.
        required: false
concurrency: berth-production
jobs:
  rollback:
    runs-on: ubuntu-latest
    permissions: { id-token: write }
    steps:
      - uses: evumi/berth-deploy@v1
        with:
          panel: https://berth.example.com
          org: org_example
          service: svc_example
          environment: env_example
          rollback-to: ${{ inputs.deployment }}
          redeploy: ${{ inputs.deployment == '' }}
```

Start it from the branch the trust names. `berth deployment list --org org_example --service svc_example` prints the deployment IDs.

## Inputs {#inputs}

| Input | Default | What it does |
|---|---|---|
| `panel` | required | Address of the panel, HTTPS |
| `org`, `service`, `environment` | required | IDs, not names |
| `token` | | Machine token. Empty: sign in with a deploy trust |
| `static-dir` | | Directory to publish |
| `static-archive` | | Archive to publish |
| `image` | | `repository@sha256:...` |
| `ref` | commit of the run | Commit SHA Berth builds |
| `pull` | `false` | Pull the service's configured tag again |
| `redeploy` | `false` | Start the live version again |
| `rollback-to` | | Deployment ID to return to |
| `message` | | Note on a static deployment |
| `verify-revision` | `false` | Check the image's revision label |
| `wait` | `true` | Wait for the result |
| `timeout-minutes` | `30` | How long to wait, at most 360 |
| `on-approval` | `wait` | `detach` ends the step when a release needs approval |
| `on-superseded` | `fail` | `ignore` passes when a newer deployment replaces this one before it is live |

## Outputs {#outputs}

| Output | Value |
|---|---|
| `deployment-id` | `dep_...` |
| `status` | `live`, `failed`, `cancelled`, `rolled_back`, `superseded`, `awaiting_approval`, `timed_out` or `unknown` |
| `url` | Address of the service |
| `deployment-url` | The deployment in the panel |

Give the step an `id` to use them later, for example in a smoke test. This runs only when the new version is live, because the step fails otherwise:

```yaml
      - id: berth
        uses: evumi/berth-deploy@v1
        with:
          panel: https://berth.example.com
          org: org_example
          service: svc_example
          environment: env_example
      - run: curl --fail --silent --show-error "$URL/health"
        env:
          URL: ${{ steps.berth.outputs.url }}
```

## What happens when {#behavior}

- **The deployment fails.** The step fails with Berth's reason. The previous version keeps serving, unless the service uses the recreate strategy.
- **A release policy requires approval.** The step waits and links to the approval page.
- **You cancel the workflow.** The deployment is cancelled too, unless it is already switching traffic.
- **The time runs out.** The step fails, and the deployment continues in Berth.
- **The panel restarts.** Berth starts the deployment again once, and the step follows the new one.
- **The connection drops during the request.** The action never sends it twice. It looks for the deployment it started and follows it, or fails and asks you to check.

Keep `concurrency` at the top of the workflow, not on the deploy job. Otherwise a slow run of an older commit can deploy after a newer one.

## Pull requests and forks {#pull-requests}

The action refuses to run on pull request events, so code from a fork is never deployed. For preview environments, connect the repository in Berth, which asks for approval before it runs a fork's code.

`workflow_run` works only with a machine token, and only after a push to the same repository. With a deploy trust, put the tests and the deployment in one workflow and connect them with `needs`.

## Troubleshooting {#troubleshooting}

| Message | What to do |
|---|---|
| `set token to a Berth machine token, or give the job "permissions: id-token: write"` | Add that permission to the deploy job, or pass `token`. |
| `The panel did not accept this workflow` | The log lists what GitHub said about the job. Compare the repository ID, ref and environment with the trust. |
| `this Berth panel cannot sign in GitHub workflows yet` | Update the panel to v0.5.21 or newer, or use a machine token. |
| `this Berth panel cannot deploy an image by digest yet` | Update the panel, or use `pull: true`. |
| `the panel has no such service for this sign-in` | Check `org` and `service`, and that the token belongs to the service's project. |
| `the token needs the scope services:read` | Create a token with the scopes above, or set `wait: false`. |
| `Berth also deploys every push to this branch by itself` | Set production deployments to manual, as in [Before you start](#prepare). |
| `static-dir ... is not a directory` | Build the site in this job, or download its artifact first. |

## Other platforms {#other}

The action is for GitHub. For GitLab, Gitea and Forgejo, [`berth ci setup`](/docs/cli/ci) writes a pipeline that uses the CLI. In any other CI system, run [`berth deploy --wait`](/docs/commands/deployment-create) or [`berth publish`](/docs/apps/static-sites) with `BERTH_PANEL` and `BERTH_TOKEN` set.
