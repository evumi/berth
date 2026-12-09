# AGENTS.md

Berth is a lightweight self-hosted PaaS: a Go control plane (`berth-panel`), a Go node agent
(`berth-agent`) with an on-demand build helper (`berth-builder`), Traefik as the ingress, Headscale for the node mesh, and a TanStack Start SPA
embedded into the panel binary. Read `docs/ARCHITECTURE.md` before changing anything, and
`docs/API.md` before touching HTTP handlers or the web client.

## Toolchain

- Go: `go.mod` pins `toolchain go1.27.4`. Run Go with `GOTOOLCHAIN=auto`.
- Protobuf: `make proto` (requires `protoc`, `protoc-gen-go`, and `protoc-gen-go-grpc`).
- Web: `pnpm` in `web/`.
- Tests: `make test` runs `go test ./...`. Tests that need Docker are tagged `//go:build docker`
  and run with `make test-docker`.
- Human contributors: see `CONTRIBUTING.md` for local setup and pull request guidelines.

## Hard rules (security; a change that breaks one of these is rejected)

1. **Never build shell strings.** No `sh -c`, no `exec.Command("bash", ...)` with user input.
   Talk to the container engine (Docker, or Podman through its Docker-compatible API) through
   the moby client API behind `internal/agent/engine`, to BuildKit through its Go client, to git
   through go-git. Engine-specific host tooling (iptables, systemctl) is argv-only. If a binary
   must be run, pass an argv slice, put `--` before user-controlled positionals, and pass
   secrets through env or files, never argv.
2. **Every tenant query is org-scoped.** Panel code reaches tenant data only through
   `store.Store.Org(orgID)`, which returns an `OrgStore` whose every query carries
   `org_id = ?`. Every ID that arrives in a request (service, environment, domain, node,
   variable, ...) is loaded through the org-scoped store, so an ID from another org is
   "not found", never "forbidden". Unscoped access exists only for system tables (users,
   sessions, nodes, certificates) in `store.System()`.
3. **Variables are hidden by default.** List/write APIs return metadata and `last4` only.
   Members and owners may explicitly reveal one saved variable through the scoped POST
   reveal endpoint; database connection credentials retain their dedicated reveal endpoint.
   Both require session/CSRF checks, per-user rate limits, `Cache-Control: no-store`, and an
   audit record without values. Decryption stays inside `internal/panel/secrets`; platform
   service credentials and other organizations' variables are never revealed. Revealed
   values live only in temporary component state, never browser storage or query caches.
   Logs, errors and events must never contain values. Deployment secrets travel to agents
   only over the mTLS gRPC stream. This explicit reveal contract supersedes write-only
   variables at the owner's request; bulk reads still never return plaintext.
4. **Build secrets never become build args.** They go in as BuildKit secret mounts.
5. **Agent logs are redacted** before they leave the agent: every private variable value
   becomes `***`, and so do its base64 (standard and URL alphabet, padded and raw) and
   URL-encoded forms, by plain substring matching, whatever the value's length. Boolean words
   (`true/false/yes/no/on/off`, any case) are never redacted, under any name. Only variables
   whose name has no secret marker (`core.LogSecretMarkers`: `PASS`, `PWD` except the name
   `PWD`, `SECRET`, `TOKEN`, `KEY`, `AUTH`, `CRED`, `PRIVATE`, `SALT`, `PIN`, `OTP`, `CODE`,
   `HOOK`, `SIGN`, `SESSION`, `COOKIE`, `HASH`, `CERT`, `DSN`, `URL`, `URI`, `CONN`; case
   insensitive) may be relaxed otherwise, and only in these ways: decimal integers of at most
   5 digits are not redacted; a clean absolute path (segments of 1-64 `[A-Za-z0-9._-]`, one
   with a letter) under a name ending `_DIR`, `_DIRECTORY`, `_FOLDER`, `_HOME`, `_ROOT`,
   `_PATH`, `_FILE` or named `HOME`, `PWD`, `TMPDIR` is not redacted; any value under a name
   ending `_USER`, `_USERNAME`, `_DB`, `_DATABASE`, `_DB_NAME`, `_DATABASE_NAME`, `_HOST`, `_HOSTNAME`, `_PORT`,
   `_SCHEME`, `_PROTOCOL`, `_ENV` or named `PROTOCOL`, `SCHEME`, `DATABASE_NAME`, `ENV`, `ENVIRONMENT`,
   `NODE_ENV`, `RAILS_ENV`, `APP_ENV`, `PHP_ENV`, `FLASK_ENV`, `DJANGO_ENV` (connection
   metadata and run modes, not credentials) is not redacted; the plain form (not the encoded
   forms) of any other value shorter than 8 characters is replaced only as a whole token, not
   inside a longer `[A-Za-z0-9_]` run. A non-boolean value also held by a secret-named or
   non-public variable is redacted in full. System variables and the known public diagnostic
   settings in `core.PublicLogVariable` (ports, runtime modes, log levels) are excluded. In
   doubt, redact. One definition in `internal/core/log_redaction.go` serves the agent, panel
   and diagnostics redactors. This does not change variable API visibility or build secret
   mounts.
6. **No container engine API socket (Docker or Podman), no host bind mounts, no privileged
   mode** for user containers. User containers run with the gVisor runtime (`runsc`) when the
   node has it, under either engine; a rootless engine is not a substitute for it.
7. **Fork PRs never deploy automatically** and preview environments never inherit production
   variables unless a variable is explicitly copied.

## Code conventions

- Standard library first; `chi` for routing; `log/slog` for logs (JSON in prod).
- Errors: wrap with `%w`; map to HTTP in one place (`internal/panel/api/errors.go`).
- `context.Context` is the first argument of anything that does I/O.
- Consumer-defined interfaces: a package that needs something from another package declares a
  small interface in its own package. Shared contracts that many packages need live in
  `internal/core` (types) and `internal/panel/store` (the Store interface).
- Tests next to code, table-driven. Fakes over mocks. Every org-scoped store method has a
  cross-tenant test (see `internal/panel/store/sqlite/crosstenant_test.go`).
- Comments explain why, not what. Keep them short.

## Ownership (internal convention for parallel agent work)

| Path | Owner |
|---|---|
| `internal/core`, `internal/buildwire`, `internal/panel/store/store.go`, `proto/`, `docs/` | integrator only |
| `internal/panel/store/sqlite`, `internal/panel/auth`, `internal/panel/secrets`, `internal/panel/api`, `internal/panel/audit` | panel-core |
| `internal/agent/...` except `build` | agent-runtime |
| `internal/agent/build`, `internal/gitsrc` | builder |
| `internal/panel/agentsrv`, `internal/panel/deploy`, `internal/panel/routing`, `internal/panel/certs`, `internal/panel/scheduler`, `internal/panel/dbexternal`, `internal/panel/databases` | orchestrator |
| `web/`, `internal/panel/webui` | web |
| `internal/panel/store/https.go` | panel-core |
| `cmd/` | integrator (owners may add flags/wiring for their package in a clearly marked block) |

If you need a change in a path you do not own, do not make it. Write it in your final report
under "Contract changes requested".
