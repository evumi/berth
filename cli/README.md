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

`deploy` queues a build and prints the deployment JSON; it does not wait for the deployment to become healthy. `--ref` selects a commit SHA (7 to 40 lowercase hexadecimal characters); branch and tag names must be resolved to a SHA first. `--mode redeploy` reuses the live image and cannot be combined with `--ref`. Organization, project, service and environment values are IDs, not display names. `BERTH_ORG` supplies a default organization.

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

Only HTTPS panel origins are accepted, except HTTP on loopback addresses for local development. `version` prints the embedded release version; `help` lists commands. Exit status is zero on success, one on failure. This initial client does not yet implement interactive SQL, terminal sessions, log streaming, or a self-updater.

## Test

```bash
go test -race -vet=all ./...
```
