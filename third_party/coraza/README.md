# Coraza, patched

[Coraza](https://github.com/corazawaf/coraza) v3.8.1 (Apache-2.0): the packages the firewall engine uses, without their tests. `go.mod` in the repository root points at this copy. Changed by Berth, each marked in the code:

| Change | Files in `internal/` | Why | Test in `internal/wafengine` |
|---|---|---|---|
| Fields are collected and transformed once in a phase, not again for each rule | `corazawaf/fields.go` and its call sites in `rule.go`, `rulegroup.go`, `transaction.go` | 3 KB of JSON takes 1.3 ms instead of 3.3 (Apple M4). Upstream's cache of transformed values is keyed by name and position, and the position changes from rule to rule: of a parameter given more than once, a rule could be shown another value and miss the attack | `TestRepeatedParametersAreAllInspected` |
| Form values are added, not set | `bodyprocessors/urlencoded.go` | Names are compared without case, so of `q=<attack>&Q=blue` one value replaced the other and was never inspected | `TestParametersThatDifferInCaseAreAllInspected` |
| Collections are walked in a fixed order | `collections/map.go`, `collections/named.go`, `bodyprocessors/json.go` | The same request could get another verdict | `TestVerdictsAreRepeatable` |

Chained rules that compare captures (942130, 942131) still look only at the last field that matched, as upstream; now it is always the same one.

**Updating.** Copy the same packages of the new version, apply the change again, and run `go test ./internal/wafengine`. Dependency scanners do not see a replaced module: watch Coraza's [advisories](https://github.com/corazawaf/coraza/security/advisories). Drop this copy once upstream does the same.
