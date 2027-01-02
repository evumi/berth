# Coraza, patched

[Coraza](https://github.com/corazawaf/coraza) v3.9.0 (Apache-2.0): the packages the firewall engine uses, without their tests. `go.mod` in the repository root points at this copy. Changed by Berth, each marked in the code:

| Change | Files | Why |
|---|---|---|
| Fields are collected and transformed once in a phase, not again for each rule | `internal/corazawaf/fields.go`, called from `rule.go`, `rulegroup.go`, `transaction.go` | Half the time of an inspection |
| The `RULE` collection stays empty | `internal/corazawaf/rule.go` | Upstream expands the message of every rule it looks at; no rule here reads them (`TestNoRuleReadsRULE`) |
| `@rx` asks a quick test before it runs a pattern | `internal/operators/rx.go`, `experimental/plugins/rx_filter.go` | `internal/wafengine/rx.go` is that test |
| The recommended configuration is exported | `recommended.go` | The rule set module no longer has it |
| Test and build dependencies are left out | `go.mod` | |

**Updating.** Copy the same packages of the new version, apply the changes again, and run `go test ./internal/wafengine`. Dependency scanners do not see a replaced module: watch Coraza's [advisories](https://github.com/corazawaf/coraza/security/advisories). Update the core rule set with it, and compare what both versions say about ordinary requests and paths first: 4.30 began to look for commands in the path and refused the files of every Next.js route with brackets (`TestPaths`).
