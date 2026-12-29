## How it works {#flow}

With `--wait`, this is what happens between running the command and the new version being live:

```diagram:sequence
title: What berth deploy --wait does
actors: Your terminal | Berth panel | Your server
Your terminal -> Berth panel: berth deploy --wait
Berth panel --> Your terminal: Queued, with a deployment ID
Berth panel -> Your server: Build and start the new version
Berth panel --> Your terminal: Show the build log as it runs
Your server --> Berth panel: Health check passed
Berth panel -> Your server: Switch visitors over
Berth panel --> Your terminal: Live, the command succeeds
note: Without --wait, the command ends after step 2 and the deployment goes on
```

## Examples {#examples}

Deploy a commit and follow it to the end:

```bash
berth deploy --service svc_example --env env_example --ref 0123abc --wait
```

Redeploy without rebuilding, reusing the live image:

```bash
berth deploy --service svc_example --env env_example --mode redeploy
```

Run an image that CI has already built and pushed:

```bash
berth deploy --service svc_example --env env_example --image ghcr.io/acme/web@sha256:<64 hex characters> --wait
```

The image must come from the repository the service already uses, and be named by digest, not by tag. Add `--ref` with the commit it was built from, and the panel refuses the image unless its `org.opencontainers.image.revision` label matches. Needs a panel v0.5.21 or newer.

An owner releasing past the release policy:

```bash
berth deploy --service svc_example --env env_example --ref 0123abc --override-reason "fix for the outage"
```

Queue first, follow later:

```bash
berth deployment watch --deployment dep_example --plain
```

## Behavior {#behavior}

- Without `--wait`, the command queues the deployment, prints the deployment JSON and returns.
- With `--wait`, it prints the final deployment JSON at the end and exits non-zero unless the deployment went live.
- A dropped log stream is reopened and continues where it stopped.
- Ctrl-C stops following, not the deployment.
- A deployment held by the release policy stays `queued` with `awaiting_since` set.

## Final statuses {#status}

- `live`: the deployment went live; `--wait` exits 0.
- `failed`: it failed; non-zero exit.
- `rolled_back`: it was rolled back; non-zero exit.
- `superseded`: a newer deployment replaced it; non-zero exit.
- `cancelled`: it was cancelled; non-zero exit.

## Over MCP {#mcp}

`berth_deploy` takes the parameters above and four more:

| Name | What it does |
|---|---|
| `rollback_of` | Roll back to this deployment ID instead. Then only `org` is taken. |
| `wait` | Defaults to `true`: follow until the deployment ends. |
| `timeout_seconds` | How long to follow. |
| `log_lines` | Build log lines to return (default 80). |

## Errors {#errors}

| Error | Meaning |
|---|---|
| `409 service_paused` | The service is paused. Run `berth service resume` first. |
| `409 release_frozen` | A freeze window of the release policy is active. Owners can release past it with `--override-reason`. |

## Related commands {#related}

- [berth deployment watch](/docs/commands/deployment-watch): follow an existing deployment
- [berth deployment rollback](/docs/commands/deployment-rollback): roll back, also with `--wait`
- [berth deployment approve](/docs/commands/deployment-approve): approve a deployment held by the release policy
