# Contributing to Berth

Thank you for your interest in contributing to Berth.

## Prerequisites

- **Go**: `go.mod` pins the Go toolchain version; run Go commands with `GOTOOLCHAIN=auto`.
- **Node.js & pnpm**: Node 24+ and `pnpm` (in `web/`, `sdk/js/`, and `sdk/js-berth/`).
- **Bun** (optional): required for `sdk/js-berth` Bun tests and worker runtime tests.
- **Protobuf** (only when editing `proto/`): `protoc`, `protoc-gen-go`, and `protoc-gen-go-grpc` (`make proto`).
- **Docker or Podman** (optional): required for `//go:build docker` integration tests (`make test-docker`).

## Development Workflow

```bash
# Run Go unit tests
GOTOOLCHAIN=auto make test

# Run Go static checks (go vet)
GOTOOLCHAIN=auto make lint

# Run web UI against built-in mock backend (no Linux VPS needed)
cd web && pnpm install --frozen-lockfile && pnpm dev:mock

# Verify web typecheck, unit tests, and production bundle
cd web && pnpm typecheck && pnpm test && pnpm build

# Run SDK test suites
(cd sdk/go && GOTOOLCHAIN=auto go test -race ./...)
(cd sdk/go/berth && GOTOOLCHAIN=auto go test -race ./...)
(cd sdk/python && python3 -m unittest -v)
```

Before changing architectural behavior or HTTP contracts, read:

- [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md)
- [docs/API.md](docs/API.md)
- [AGENTS.md](AGENTS.md)

## Security & Engineering Rules

All pull requests must preserve the security invariants defined in [AGENTS.md](AGENTS.md):

1. **Never build shell strings** with user input (`sh -c`, `bash -c`). Use the container engine client API, BuildKit Go client, `go-git`, or argv slices with `--` before user positionals.
2. **Keep every tenant query org-scoped** through `store.Store.Org(orgID)` and add cross-tenant tests in `internal/panel/store/sqlite/crosstenant_test.go` for new store methods.
3. **Never leak secrets** in bulk API responses, logs, errors, events, or build args (use BuildKit secret mounts and agent log redaction).
4. **Never mount container engine sockets or host paths** into user containers, and never run user containers in privileged mode.
5. **Never auto-deploy fork PRs** or leak production variables into preview environments.

## Submitting Pull Requests

- Keep PRs focused and include tests next to the code you change (table-driven tests and fakes over mocks).
- Ensure `make lint`, relevant `go test -race` packages, and (if touching `web/`) `pnpm typecheck && pnpm test` pass before opening the PR.
- Do not include compiled binaries, `.wrangler/` caches, real credentials, or private hostnames/IPs (use RFC 5737 example IPs such as `203.0.113.10` and `example.com`).

## Reporting Security Issues

Please do **not** open public issues for security vulnerabilities. Follow [SECURITY.md](SECURITY.md) instead.

## Licensing

By contributing to Berth, you agree that your contributions will be licensed under the repository's license: [Apache License 2.0](LICENSE) for the main repository, and [MIT](sdk/js/LICENSE) for client SDKs under `sdk/`.
