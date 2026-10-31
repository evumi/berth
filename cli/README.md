# Berth CLI

A standalone Go module for the Berth panel's public HTTP/OAuth API. It does not import the panel, agent, or application SDK packages. Requires a panel with CLI OAuth support (v0.0.34 or newer).

## Build and install

From this directory:

```bash
go build -o berth ./cmd/berth
```

Or from the repository root:

```bash
make build-cli
```

Tagged releases include `berth-{linux,darwin,windows}-{amd64,arm64}` (Windows binaries end in `.exe`) and their checksums in `SHA256SUMS`. Download the matching binary, verify its checksum, rename it to `berth` (or `berth.exe`) and place it on PATH. Private repository release downloads still require GitHub access.

## Sign in

```bash
berth login --panel https://berth.example.com
```

The default flow opens the browser and uses authorization code + PKCE with a random-port callback bound to `127.0.0.1`. The browser lets you select organizations and permissions. No password is entered in the terminal.

For SSH sessions and machines without a browser:

```bash
berth login --panel https://berth.example.com --device
```

Open the printed verification URL on another device and enter the displayed code. Both flows time out after ten minutes and can be canceled with Ctrl-C. `--name` sets the machine label. `--scopes` accepts comma- or space-separated permissions; the browser consent page remains the final authority. High-risk permissions are not requested by default.

Set the panel for later commands:

```bash
export BERTH_PANEL=https://berth.example.com
```

```bash
berth whoami
```

```bash
berth projects --org org_example
```

```bash
berth services --org org_example --project prj_example
```

```bash
berth environments --org org_example --project prj_example
```

```bash
berth deploy --org org_example --service svc_example --env env_example
```

`deploy` queues a build and prints the deployment JSON. With `--wait` it streams the build log to stderr, prints the final deployment JSON and exits non-zero unless the deployment went live; Ctrl-C stops following, not the deployment. `--ref` selects a commit SHA (7 to 40 lowercase hexadecimal characters); branch and tag names must be resolved to a SHA first. `--mode redeploy` reuses the live image and cannot be combined with `--ref`. Organization, project, service and environment values are IDs, not display names. `BERTH_ORG` supplies a default organization.

### Deployments

```bash
berth deployments list --org org_example --service svc_example --env env_example --status live,failed
```

`deployments get`, `log` (`--follow` streams until the deployment finishes), `cancel` and `rollback` (`--wait` as for `deploy`) take `--deployment dep_example`.

### Logs and instances

```bash
berth logs --org org_example --service svc_example --env env_example --follow
```

`--tail` (0–10000, default 200), `--since` (RFC 3339), `--instance` and `--json` narrow the output. A followed stream reconnects on its own and skips lines it already printed. `berth instances` lists a service's instances. Terminal control sequences other than colors are stripped from build and runtime logs.

### Terminal

```bash
berth terminal --org org_example --service svc_example --env env_example
```

Opens a shell in the newest healthy instance (or `--instance ins_example`; `--shell sh|bash|ash`). The local terminal switches to raw mode and follows window resizes; piped stdin runs non-interactively. The remote shell's exit status becomes the CLI's.

### SQL

```bash
berth sql --org org_example --service svc_database --env env_example
```

Without `--query` or `--file`, a terminal opens a `berth>` prompt (statements end with `;`, `\q` quits) and piped stdin is run as one statement. Statements are read-only unless `--write` is given; every write is confirmed by typing `yes`, or with `--yes` in scripts. Results print as a table, or the panel's JSON with `--json`.

### Variables and domains

```bash
berth variables set --org org_example --env env_example --file .env
```

Values are read only from a dotenv file or stdin (`--file -`), never from arguments, and lists show metadata and the last four characters. `--service` scopes the variables to one service and `--build-time` exposes them to builds. `variables list`, `delete --variable`, `copy --from env_source --keys A,B` and `reveal --variable var_example --env env_example` complete the set; `reveal` prints the raw value so it can be piped and stores it nowhere. `domains list|add --hostname|remove --domain` manage custom domains.

### Permissions for high-risk commands

`terminal`, `sql` and `variables reveal` need the `terminal`, `databases:query` and `secrets:reveal` permissions, which are not requested by default and require the panel's step-up confirmation. Request them explicitly when signing in, for example:

```bash
berth login --panel https://berth.example.com --scopes "openid offline_access account:read org:read projects:read services:read logs:read deploy terminal databases:query"
```

Revoking the CLI's grant in panel settings, or its high-risk permission expiring, ends open terminal sessions immediately.

### Raw API

Other scoped API routes can be called explicitly:

```bash
berth api --path /me
```

```bash
berth api --method PATCH --path /orgs/org_example/projects/prj_example --data-file project.json
```

All data commands print JSON. `--data-file -` reads JSON from stdin. API requests stay within `/api/v1` on the selected panel and do not follow redirects. Mutating API commands execute immediately. Authorization is enforced by the panel's granted scopes and organization membership.

## Credentials and logout

Credentials are stored separately for each panel origin in `berth/` under the OS user configuration directory, using an atomic write and a mode-0600 file (mode-0700 directory). On Unix, existing directories must be owned by the current user and have no group/other permissions. On Windows, credential contents are encrypted with per-user DPAPI; ciphertext file access still follows the parent directory ACL. Use `BERTH_CONFIG_DIR` or `--config-dir` to choose a private directory.

Access tokens refresh automatically before expiry. An OS file lock serializes refresh and logout across CLI processes because refresh tokens rotate and reuse revokes the grant. An interrupted rotation or a lost token response can require signing in again; token requests are not blindly retried. If saving rotated credentials fails, the CLI attempts to revoke the new grant and reports whether manual revocation in panel settings is needed. Clear the old file with `berth logout --local`, then run `berth login`, using the same panel and configuration directory.

```bash
berth logout
```

Logout revokes the refresh token's grant on the panel before removing local credentials. If the panel cannot be reached, credentials are retained for a retry. You can revoke a stranded grant from the panel's signed-in CLI settings. Logging in again requires logging out first so an old grant is not silently abandoned. For a corrupt credential file or an unreachable panel, `berth logout --local` removes only the local file; it does not revoke the server grant, which must be revoked separately in panel settings.

Only HTTPS panel origins are accepted, except HTTP on loopback addresses for local development. `version` prints the embedded release version; `help` lists commands. Exit status is zero on success, one on failure (or the remote shell's status for `terminal`).

## Update

```bash
berth update
```

Downloads the latest release for this OS and architecture, verifies the minisign signature on `SHA256SUMS` with the release key the panel also trusts, checks the binary's SHA-256 and atomically replaces the running executable. Nothing is installed if any check fails. `--check` only reports whether a newer release exists; `--version v0.0.40` installs a specific tag. For a private repository set `GITHUB_TOKEN` (or `GH_TOKEN`) to a token that can read its releases.

## Test

```bash
go test -race -vet=all ./...
```
