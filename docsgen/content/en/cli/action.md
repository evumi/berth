---
nav: GitHub Action
summary: Let GitHub deploy to Berth after your tests pass
---
# Deploy with the GitHub Action

Once this is set up, you just push. GitHub runs your tests, asks Berth to deploy when they pass, and shows a green check when the new version is live. If a test or the deployment fails, the old version stays up and GitHub shows you why.

```diagram:sequence
title: From push to live
actors: You | GitHub | Berth panel | Your server
You -> GitHub: Push code
GitHub -> GitHub: Run tests
GitHub -> Berth panel: Tests passed, deploy
Berth panel -> Your server: Build and start new version
Your server --> Berth panel: Health check passed
Berth panel -> Your server: Switch visitors over
Berth panel --> GitHub: Live
GitHub --> You: Show a green check
note: If a test fails, nothing is deployed. If the deployment fails, GitHub shows why
```

The quickest way is to run [`berth ci setup`](/docs/cli/ci) in your project. It does everything below for you. Read on if you want to do it by hand or see what each step is for.

## Set it up in three steps {#start}

The example is a service whose code is on GitHub and which Berth builds. For a [static site](#static) or [an image you build yourself](#image), the first two steps are the same and only the file in step three differs.

### Step 1: Stop Berth from deploying on its own {#step-1}

When a service is connected to a GitHub repository, Berth deploys every push right away, without waiting for tests. Turn that off, or every push deploys twice:

```bash
berth service update --org org_example --service svc_example --production-deploy manual
```

`org_...`, `svc_...` and `env_...` are the IDs of your organization, service and environment. Here is how to find them. Take the environment called `production`:

```bash
berth project list --org org_example
berth service list --org org_example --project prj_example
berth environment list --org org_example --project prj_example
```

### Step 2: Tell Berth which repository to trust {#step-2}

Berth then recognizes GitHub when it comes to deploy, and you have no password to store there. First look up the repository's number:

```bash
gh api repos/acme/web --jq .id
```

Then put it in here. This says: the `main` branch of `acme/web` may deploy this service.

```bash
berth service deploy-trust-create --org org_example --service svc_example --env env_example \
  --repository acme/web --repository-id 123456789 --ref refs/heads/main
```

You need a panel v0.5.21 or newer that GitHub can reach over the internet. If yours is not, [use a token](#token) instead.

### Step 3: Add the workflow file {#step-3}

Create `.github/workflows/deploy.yml` in your repository and paste this. Change two things: put your own test command in place of `make test`, and your panel address and IDs in the last four lines.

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

Commit it and push to `main`. You can watch it run on the Actions page of your repository, with the deployment log right there.

Leave two lines as they are:

- `id-token: write` lets GitHub prove to Berth who it is. Sign-in fails without it.
- `concurrency` makes pushes deploy one after another. Keep it at the top level of the file, or old code can be deployed after new code.

## Deploy a static site {#static}

GitHub builds the site and hands the finished files to Berth. Use this file in step three:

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

If your site is not built into `dist`, change all three places that say `dist`.

Check what is in that directory first. Apart from things like `.git`, **every file in it becomes public**, including hidden ones. List what you want to keep out in a `.berthignore` file in the same directory. One file can be up to 32 MiB, and the whole site up to 256 MiB or 20,000 files.

If you already have an archive, use `static-archive` instead of `static-dir`. It takes `.zip`, `.tar`, `.tar.gz` and `.tgz`.

## Deploy an image you build {#image}

GitHub builds and pushes the image, and Berth runs exactly that one. It goes by the image's digest, a fingerprint of its contents, so nothing goes wrong if `latest` points to another image a moment later. You need a panel v0.5.21 or newer.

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

Two things have to be in place first:

- The service in Berth already uses the same image, for example `ghcr.io/acme/web:latest`. Berth does not accept other image repositories.
- For a private image, the service has a saved login to pull it with.

`verify-revision: true` is an extra check: Berth makes sure the image was really built from this commit.

If your workflow can only push a tag such as `latest` and has no digest, replace the `image` line with `pull: true` and remove `verify-revision`.

## Use a token instead {#token}

If your panel is older, or you use GitHub Enterprise Server, a token takes the place of step two. Ask an owner of the organization to create one:

```bash
berth org machine-token-create --org org_example --project prj_example --name ci-deploy \
  --role eng --scopes deploy,services:read,logs:read --expires-in-days 90
```

It is shown only once. Save it in your GitHub repository under Settings → Secrets and variables → Actions with the name `BERTH_TOKEN`, then add one line under `with` in the workflow:

```yaml
          token: ${{ secrets.BERTH_TOKEN }}
```

The token can deploy every service in the project and expires after 90 days, so replace it before then.

## Add a rollback button {#rollback}

Create a second file, `.github/workflows/rollback.yml`. Then click Run workflow on the Actions page and enter the deployment ID you want to go back to. Leave it empty to restart the current version.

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

You can find deployment IDs in the service's deployment history in the panel, or with `berth deployment list --org org_example --service svc_example`.

## Check the site after it is live {#after}

To open the site once after each deployment and make sure it really works:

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

If the version does not go live, the deploy step fails and the check does not run.

## Good to know {#faq}

### Does a failed deployment take my site down? {#faq-failure}

Usually not: the old version keeps running. The exception is a service with the recreate strategy, which stops the old version before it starts the new one.

### If I cancel on GitHub, does the deployment stop? {#faq-cancel}

Yes, it is cancelled too. If Berth is already moving visitors to the new version, it finishes that first.

### What if it takes too long? {#faq-timeout}

The step waits up to 30 minutes and then fails, but Berth keeps deploying, so look in the panel for the result. For slow builds, raise `timeout-minutes`.

### What if a release needs approval? {#faq-approval}

The step waits and gives you a link to the approval page. If you do not want it to wait, set `on-approval: detach`.

### Can somebody else's pull request be deployed? {#faq-fork}

No. The action refuses to run in pull requests. To preview them, connect the repository in Berth and use its preview environments.

### Can I deploy several services? {#faq-many}

One step deploys one service, so add a step for each. The same goes for a Compose app.

### I don't use GitHub {#faq-other}

For GitLab, Gitea and Forgejo, use [`berth ci setup`](/docs/cli/ci). In any other CI, set the variables `BERTH_PANEL` and `BERTH_TOKEN` and run [`berth deploy --wait`](/docs/commands/deployment-create).

## When something goes wrong {#troubleshooting}

| You see | What to do |
|---|---|
| `give the job "permissions: id-token: write"` | The deploy job has no `id-token: write`. Add it as in step three. |
| `The panel did not accept this workflow` | Berth does not know this repository or branch. The log lists what GitHub said about itself; compare it with what you entered in step two. |
| `this Berth panel cannot sign in GitHub workflows yet` | The panel is too old. Update it, or [use a token](#token). |
| `this Berth panel cannot deploy an image by digest yet` | The panel is too old. Update it, or use `pull: true`. |
| `the panel has no such service for this sign-in` | The organization or service ID is wrong, or the token belongs to another project. |
| `the token needs the scope services:read` | The token is missing a permission. Create one with [the command above](#token). |
| `Berth also deploys every push to this branch by itself` | [Step one](#step-1) is missing, so every push deploys twice. |
| `is not a directory. Did the build step run in this job` | The directory to publish is not there. Check where your build writes its files and whether the path is right. |

## All settings {#inputs}

You will rarely need most of these. The first four are required. Of `static-dir` to `rollback-to`, set at most one; with none, Berth builds the current commit.

| Setting | If you leave it out | What it does |
|---|---|---|
| `panel` | required | Address of your panel, starting with `https://` |
| `org` | required | Organization ID |
| `service` | required | Service ID |
| `environment` | required | Environment ID |
| `token` | signs in without one | Machine token |
| `static-dir` | | Directory to publish |
| `static-archive` | | Archive to publish |
| `image` | | Image to run, written as `name@sha256:...` |
| `ref` | current commit | Build another commit; takes a commit SHA, not a branch name |
| `pull` | `false` | Pull the image set on the service again |
| `redeploy` | `false` | Restart the current version |
| `rollback-to` | | Deployment ID to go back to |
| `message` | | A note on this release of a static site |
| `verify-revision` | `false` | Check that the image was built from this commit |
| `wait` | `true` | Wait until the deployment has ended |
| `timeout-minutes` | `30` | Minutes to wait, at most 360 |
| `on-approval` | `wait` | When approval is needed: `wait`, or `detach` to move on |
| `on-superseded` | `fail` | When a newer deployment takes over before this one is live: `fail`, or `ignore` to pass |

## Results for later steps {#outputs}

| Name | Value |
|---|---|
| `url` | Address of the site |
| `status` | How it ended; `live` means success |
| `deployment-id` | Deployment ID |
| `deployment-url` | Page of this deployment in the panel |

See [Check the site after it is live](#after) for how to use them.
