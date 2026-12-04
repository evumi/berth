---
nav: Secrets and read-only mode
summary: What MCP never runs, what it hides, and how to give an agent read access only
---
# Secrets and read-only mode

A secret that reaches a model can be carried off by a prompt injection. Berth keeps secrets out of the model's context, and lets you narrow what an agent may do further.

## Secrets {#secrets}

- Reads such as `variable list` and `org-variable list` return metadata and `last4`, never values.
- Commands whose answer is a secret are not available over MCP at all, even with `--enable-high-risk` and the `secrets:reveal` scope: `variable reveal`, `org-variable reveal`, `database reveal` and `storage presign`. Run them in a terminal with the CLI.
- Commands that also hand out a one-time credential do their work, and the credential in the answer is replaced with `<withheld over MCP>`: `api-token create`, `org invite`, `org invite-renew`, `preview share`, `sandbox port-expose`, `node join-token` and `platform reset-password`.
- A value you ask the agent to set (`variable set`, `sandbox create --env`) passes through the conversation, but is never echoed back, logged, or written to the audit log.

Interactive shells (`service terminal`, `sandbox terminal`), binary transfers (`storage upload`, `storage download`), `login`, `logout`, `panel` and `self-update` also stay with the CLI.

## Read-only {#read-only}

```bash
claude mcp add berth-ro -- berth mcp --read-only
```

`--read-only` leaves out `berth_write` and `berth_deploy`. The agent keeps `berth_context`, `berth_search`, `berth_read` and `berth_logs`, and the only prompt offered is `diagnose-deployment`. Clients can also allow the four read tools always and confirm each `berth_write` and `berth_deploy` call.

## High risk {#high-risk}

Commands that need a high-risk scope (`secrets:reveal`, `databases:read`, `databases:query`, `sandboxes:write`, `terminal`, `platform:admin`) are hidden unless you ask for them, and so are the `node`, `platform` and `update` groups:

- over stdio, start the server with `berth mcp --enable-high-risk`;
- over HTTP, connect to `https://berth.example.com/mcp?high_risk=1`.

The grant's scopes still apply. Turn this on only for a task that needs it. Raw paths are matched against the command table and cannot reach a hidden command. Each [command page](/docs/commands) says whether it is hidden.

## Audit {#audit}

Changes and high-risk reads are recorded in the organization's audit log as `mcp.tool_called`, with the user and the grant but never arguments, bodies or values.
