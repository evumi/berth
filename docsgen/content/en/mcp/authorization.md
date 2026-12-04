---
nav: Authorization and scopes
summary: The OAuth flow of /mcp, consent, scopes and grants
---
# Authorization and scopes

`/mcp` follows the MCP authorization spec. Over stdio, `berth mcp` uses the credentials of `berth login` and the same scopes.

## The flow {#flow}

1. An unauthenticated request gets `401` with a `WWW-Authenticate: Bearer` header. Its `resource_metadata` points at `https://berth.example.com/.well-known/oauth-protected-resource/mcp`.
2. The protected resource metadata (RFC 9728) names the panel's authorization server, `https://berth.example.com/oauth` (RFC 8414 metadata, PKCE `S256`, public clients only).
3. The client identifies itself with a client ID metadata document URL, or registers dynamically (RFC 7591). It then sends you through authorization code with PKCE and `resource=https://berth.example.com/mcp` (RFC 8707).
4. On the consent page you choose the organizations and scopes. The page shows the client's name, where it comes from and where it returns, and warns when the client registered itself, since its name is then unverified.
5. The resulting tokens are bound to `/mcp`; `/api/v1` refuses them.

## Scopes {#scopes}

What a caller may do is always their role ∩ the grant's scopes ∩ the grant's organizations. An ID of another organization is "not found", not "forbidden".

- The default scopes cover everyday work: projects, services, deploys, logs, variables and previews (`sandboxes:read` covers read-only sandbox inspection).
- High-risk scopes (including `sandboxes:write` for creating/running isolated sandboxes, `databases:query`, and `secrets:reveal`) need your password on the consent page and last at most a day. Over `berth login` they are never requested by default.
- `terminal` and `platform:admin` are never granted to a third-party client. The `node`, `platform` and `update` command groups and interactive shells (`service terminal`, `sandbox terminal`) are therefore not available remotely over MCP. See [Isolated sandboxes](/docs/apps/sandboxes#mcp) for agent sandbox usage.

With `--mcp-scope-challenge` on the panel, a call that needs a scope the grant lacks is answered `403` with `error="insufficient_scope"`, so the client can ask for it. Otherwise the tool error names the scope, and a missing scope names the `berth login --scopes` that adds it.

Every [command page](/docs/commands) lists the scope the command needs.

## Grants {#grants}

Grants appear under Account, Authorized clients, and are revoked there. Give an agent its own grant by signing in with a separate configuration directory:

```bash
BERTH_CONFIG_DIR=~/.config/berth-agent berth login --name agent --scopes logs:read
BERTH_CONFIG_DIR=~/.config/berth-agent berth mcp
```

Revoke the grant in the panel when the agent no longer needs it.

## Limits {#limits}

| Flag | Default | What it does |
|---|---|---|
| `--mcp` | on | Serve `/mcp` and its metadata |
| `--mcp-dcr` | on | Dynamic client registration |
| `--mcp-scope-challenge` | off | `403 insufficient_scope` instead of a tool error |
| `--mcp-rate-limit` | 120 | Tool calls and resource reads per user per minute |
| `--mcp-max-result-bytes` | 24 KiB | Result truncation (up to 1 MiB with `truncate:false`) |

`/mcp` is stateless Streamable HTTP. Request bodies are capped at 1 MiB, and `berth_deploy` follows for at most 10 minutes there. Operators turn the endpoint off with `--mcp=false`.
