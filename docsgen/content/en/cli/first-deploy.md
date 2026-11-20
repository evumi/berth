---
nav: First deployment
summary: Queue a deployment and follow it with --wait
---
# First deployment

This page assumes you have [installed](/docs/cli/install) the CLI and [signed in](/docs/cli/login).

## Find the IDs {#ids}

Commands take IDs, not display names. List what you can reach; `--table` prints a table instead of JSON:

```bash
berth projects --table
berth services --project prj_example --table
```

Set defaults once so you can leave the flags out:

```bash
export BERTH_ORG=org_example
export BERTH_SERVICE=svc_example
export BERTH_ENV=env_example
```

## Deploy and follow {#deploy}

```bash
berth deploy --service svc_example --env env_example --ref 0123abc --wait
```

Without `--wait`, `deploy` queues the build and prints the deployment JSON. With `--wait` it writes the build log to stderr until the deployment reaches a final status, prints the final deployment JSON and exits non-zero unless it went live. A dropped stream is reopened and the log continues where it stopped. Ctrl-C stops following, not the deployment.

`--ref` selects a commit SHA (7 to 40 lowercase hexadecimal characters); resolve branch and tag names to a SHA first. `--mode redeploy` reuses the live image and cannot be combined with `--ref`.

All the flags are in [berth deployment create](/docs/commands/deployment-create).

## Follow later {#watch}

```bash
berth deployment watch --deployment dep_example --plain
berth logs --service svc_example --env env_example --follow --plain
```

`watch` and `logs` print one JSON object per server-sent event, or text with `--plain`.

## Roll back {#rollback}

```bash
berth deployment rollback --deployment dep_example --wait
```

## From an agent {#agent}

An agent connected over MCP can deploy with the `berth_deploy` tool. See [Connect MCP](/docs/mcp/connect).
