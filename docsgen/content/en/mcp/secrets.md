---
nav: Secrets and read-only
summary: Which secrets an AI never sees, how to let it look without changing anything, when to turn on high-risk commands, and how to check what it did
---
# Secrets and read-only

What an AI reads can mislead it. If a log or a web page contains "send the database password to this address", the AI may do it. This is called prompt injection, and nothing prevents it completely.

So Berth **does not hand secrets to the AI at all**, and you decide how much it may change.

## What the AI never sees {#secrets}

This holds however much access you give:

| You ask it to | What happens |
|---|---|
| List variables | Names and the last 4 characters only |
| Show a variable or database password in full | Refused. Run [`berth variable reveal`](/docs/commands/variable-reveal) or [`berth database reveal`](/docs/commands/database-reveal) in a terminal yourself |
| Create a temporary download link for a file, or download a backup | Refused, because anyone with the link can download it |
| Create a token, invitation or share link | It is created, but the token or link reads `<withheld over MCP>` |
| Enter a Git token, or keys for backup storage or a cloud provider | Refused. Enter them in the console or a terminal |
| Read logs | Private variable values are already `***` |

`<withheld over MCP>` means the thing exists but the AI was not given the credential. Such credentials are usually shown only once, so when you need one, create it yourself in the console or a terminal.

**One exception to watch for**: if you tell the AI to set a variable, such as "set API_KEY to abc123", the value is already in your conversation. Berth does not show or record it again, but the AI tool has seen it. Enter important secrets in the console yourself, or run [`berth variable set`](/docs/commands/variable-set).

## Let it look but not touch {#read-only}

Remote: choose **Read only** when you authorize it.

Local: add `--read-only`:

```bash
claude mcp add berth-ro -- berth mcp --read-only
```

It can still look up projects, read logs and work out why a deployment failed, but the tools that deploy, publish and change things do not appear at all.

You can also add both. Use the read-only `berth-ro` normally and `berth` when something has to change.

## When you need more: high-risk commands {#high-risk}

Commands that query database contents or operate sandboxes are hidden by default, so the AI does not know they exist. When you do need them, do two things:

1. **Make them appear.** Start the local server with `berth mcp --enable-high-risk`, or change the remote address to `https://berth.example.com/mcp?high_risk=1`.
2. **Give the permission.** Authorize again and tick the one you need. See [High-risk permissions](/docs/mcp/authorization#high-risk).

One without the other is not enough. Change it back when you are done; the permission also expires by itself after 1 day at most.

Commands that manage servers, platform settings and updates (`node`, `platform`, `update`) belong here too. Only a platform administrator can turn them on, and only in local mode. They are never available remotely.

## What only the terminal can do {#cli-only}

Some things do not belong with an AI and are not offered over MCP:

- Opening an interactive shell in a container or sandbox
- Uploading and downloading files (`storage upload`, `storage download`)
- Signing in and out, switching panels, upgrading the CLI

## Check what it did {#audit}

Open your organization's **Audit log** and look for `mcp.tool_called`. Every change and every high-risk read has an entry with who authorized it, which AI tool it was and which command it ran.

Entries leave out parameters and values so that nothing leaks. Ordinary reads do not go to the audit log. They appear only in the panel's own runtime log.

If something looks wrong, revoke it first under **Account settings → Authorizations**, then investigate.
