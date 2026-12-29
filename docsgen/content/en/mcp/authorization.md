---
nav: Authorization and permissions
summary: What each permission on the consent page means, how to give an AI just enough, and how to review and revoke access you have given
---
# Authorization and permissions

When you connect an AI tool or run `berth login`, your browser opens a consent page where you decide how much access to give. This page explains the choices.

One rule never changes: **it can never do more than you can.** If you can only view an organization, it can only view it too, whatever you tick.

## How much to give {#choose}

| You want it to | Choose |
|---|---|
| Answer questions, read logs, find causes | **Read only** |
| Deploy and change services and variables day to day | **Default** |
| Read logs and nothing else | Tick only "Logs & metrics" |
| Read database contents, run SQL, operate sandboxes | Default plus the matching high-risk permission |

When in doubt, start with read only. If it turns out to be too little, reconnect and add more.

## What the presets include {#scopes}

The names in brackets are what the command line and error messages use.

| Permission | Read only | Default |
|---|---|---|
| View account, organizations, projects, services, capabilities | Yes | Yes |
| Logs and metrics (`logs:read`) | Yes | Yes |
| See variable names and last 4 characters, never full values (`variables:read`) | Yes | Yes |
| Open protected previews (`previews:access`) | Yes | Yes |
| Deploy and roll back (`deploy`) | | Yes |
| Create and change projects, services, domains (`projects:write`, `services:write`) | | Yes |
| Add and change variables (`variables:write`) | | Yes |

The names behind the first row are `account:read`, `org:read`, `projects:read`, `services:read`, `capabilities:read`.

`services:write` also covers deleting services and domains, so the default is not harmless. Have your AI tool ask before each change.

These are never included by default. Tick them when you need them:

| Permission | What it allows |
|---|---|
| `org:admin` | Change organization settings and invite members |
| `projects:delete` | Delete a whole project |
| `deploy:approve` | Approve or reject releases that wait for approval |
| `capabilities:write`, `capabilities:reset` | Write KV, queues and cron jobs; clear data in previews |
| `api_tokens:write` | Create and revoke project API tokens |
| `sandboxes:read` | View sandboxes |

## High-risk permissions {#high-risk}

These reach data and secrets, so the rules are stricter:

| Permission | What it allows | Available to AI tools? |
|---|---|---|
| `databases:read` | Browse tables and records in databases | Yes |
| `databases:query` | Run any SQL, including changes and deletions | Yes |
| `sandboxes:write` | Create sandboxes and run commands in them | Yes |
| `secrets:reveal` | See variables and database passwords in full | Can be ticked, but MCP never returns the secret itself |
| `terminal` | Open a shell in a running container | No, Berth CLI only |
| `platform:admin` | Manage servers, updates and platform settings | No, only the CLI of a platform administrator |

- For an AI tool you enter your password, and the permission expires after **1 day at most**. Its other permissions keep working.
- For the Berth CLI you can choose 1 hour, 1 day or 7 days.
- Every use is recorded in the audit log.

A remote AI tool also needs the address `/mcp?high_risk=1` to see these commands. See [Secrets and read-only](/docs/mcp/secrets#high-risk).

## Give the AI its own sign-in {#separate}

In local mode (`berth mcp`) the AI uses your own command-line sign-in and has everything you have there. To give it less, sign in once more with a separate directory:

```bash
BERTH_CONFIG_DIR=~/.config/berth-agent berth login --name agent
BERTH_CONFIG_DIR=~/.config/berth-agent berth mcp
```

The first line opens the consent page. Select **Customize access**, choose **Read only** or untick what you do not want to give, then authorize. The second line starts the server with that sign-in. `--name` is what the list of authorized clients shows, so you can find and revoke it later.

Note that `--scopes` only **adds** to the default permissions and cannot reduce them. `berth login --scopes logs:read` still includes deploying and changing things. The consent page is the only place to take permissions away.

Remote tools do not need this. Each of them is authorized separately already.

## Review and revoke {#grants}

Open **Account settings → Authorizations → Authorized clients** to see the name, permissions and last use of every connection. Select **Revoke** and it loses access at once.

- An authorization unused for 30 days expires.
- Changing your password revokes all of them.
- "Unverified" next to a name means the tool chose that name itself and Berth cannot confirm it. Many legitimate tools show this. What matters is whether you started the connection.

## Reference: how authorization works {#flow}

For people who write an MCP client or track down a connection problem. `/mcp` follows the MCP authorization specification:

1. A request without a token gets `401`. `resource_metadata` in `WWW-Authenticate` points to `https://berth.example.com/.well-known/oauth-protected-resource/mcp` (RFC 9728).
2. The metadata names the authorization server `https://berth.example.com/oauth` (RFC 8414). Only public clients are supported, with PKCE `S256`.
3. The client identifies itself with the URL of its metadata document or registers dynamically (RFC 7591), then runs the authorization code flow with `resource=https://berth.example.com/mcp` (RFC 8707).
4. The access token lasts 1 hour and can be renewed. It works only on `/mcp`; `/api/v1` refuses it.

An ID from another organization is always "not found" rather than "forbidden", so nothing reveals whether it exists.

## Reference: settings for the panel's administrator {#limits}

These are flags of `berth-panel`.

| Flag | Default | Effect |
|---|---|---|
| `--mcp` | On | Serves remote MCP. Turn it off with `--mcp=false` |
| `--mcp-dcr` | On | Lets clients register themselves. Some AI tools cannot connect without it |
| `--mcp-scope-challenge` | Off | Answers a missing permission with `403 insufficient_scope`, so clients that support it ask you to authorize again |
| `--mcp-rate-limit` | 120 | Calls per user per minute |
| `--mcp-max-result-bytes` | 24 KiB | Longer results are cut off; at most 1 MiB |

The AI waits for a deployment for up to 10 minutes remotely and 30 minutes locally. When the wait ends, the deployment itself goes on.
