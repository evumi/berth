---
nav: First deployment
summary: Queue a deployment and follow it with --wait
---
# First deployment

[Install](/docs/cli/install) the CLI and [sign in](/docs/cli/login) first. Then it takes three steps: find the ID of your service, link your directory and deploy.

Once linked, these are the commands you will use most:

| Command | What it does |
|---|---|
| [`berth link`](#link) | Remembers which service this directory belongs to, so you can leave out the IDs |
| [`berth deploy --wait`](#deploy) | Deploys and waits until the new version is live |
| [`berth status`](#status) | Shows whether the service is healthy |
| [`berth logs --follow --plain`](#watch) | Shows the log as it is written |

To complete these commands with the Tab key, see [shell completion](/docs/cli/install#completion).

## Step 1: Find the IDs {#ids}

Commands take IDs, not display names. List your projects, then the services in one of them:

```bash
berth projects --table
berth services --project prj_example --table
```

## Step 2: Link your directory {#link}

Run this once in the directory of your code:

```bash
berth link --org org_example --service svc_example --env env_example
```

From now on you can leave these IDs out in this directory.

They are saved in `.berth/project.json`. The file holds IDs and no secrets, so you can commit it and share it with your team.

```bash
berth link            # show the linked service
berth link --unlink   # remove the link
```

To work on another service for a moment, add `--service`. It wins over the link. Commands that change or remove something, such as `service delete`, ignore the link and need an explicit target, so you cannot delete the wrong thing by accident.

In scripts you can set `BERTH_ORG`, `BERTH_SERVICE` and `BERTH_ENV` instead.

## Step 3: Deploy {#deploy}

```bash
berth deploy --wait
```

The build log appears in your terminal until the new version is live. If it does not go live, the command fails, so you can use it in scripts. Ctrl-C only stops showing the log. The deployment goes on.

Without `--wait`, the command ends once the deployment is queued, and the rest happens in the background.

Other common cases:

| What you want to do | Add |
|---|---|
| Deploy one commit | `--ref 0123abc` (the commit SHA, not a branch name) |
| Deploy again without a code change | `--mode redeploy` |
| Deploy an image you already built | [`--image`](#image) |

For a diagram of the whole process and every flag, see [berth deploy](/docs/commands/deployment-create#flow).

### Deploy an image you already built {#image}

If your CI has built and pushed an image, Berth can run it without building again:

```bash
berth deploy --image ghcr.io/acme/web@sha256:<64 hex characters> --wait
```

- The image must come from the registry repository this service already uses.
- Use the part that starts with `@sha256:`, not a tag such as `:latest`. A tag can move, this cannot, so what goes live is exactly what you named.
- The panel must be v0.5.21 or newer.

## Read the log {#watch}

```bash
berth logs --follow --plain
```

This is the log of the running program. To go back to the build log of a deployment:

```bash
berth deployment watch --deployment dep_example --plain
```

Without `--plain` you get JSON, which is easier for programs to read.

## Check the service {#status}

```bash
berth status
```

This shows the running instances, recent deployments and domains at once. In scripts, add `--json`.

## Roll back {#rollback}

```bash
berth deployment rollback --deployment dep_example --wait
```

## From CI {#ci}

To deploy after your tests pass, run [`berth ci setup`](/docs/cli/ci) or use the [GitHub Action](/docs/cli/action).

## From an agent {#agent}

An agent connected over MCP can deploy with the `berth_deploy` tool. See [Connect MCP](/docs/mcp/connect).
