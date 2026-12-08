## Summary

- What changed and why?

## Testing

- [ ] `GOTOOLCHAIN=auto make lint`
- [ ] Relevant `go test -race` packages passed
- [ ] `web/` changes verified with `pnpm typecheck && pnpm test` (if applicable)

## Security checklist

- [ ] No shell string interpolation (`sh -c` / `bash -c`) with user input
- [ ] Tenant queries stay org-scoped via `store.Store.Org(orgID)` (with cross-tenant tests for new store methods)
- [ ] No secrets in logs, errors, bulk reads, or build args
- [ ] No real credentials, private hostnames, or local developer paths added
