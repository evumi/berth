package flags

import (
	"crypto/sha256"
	"encoding/json"
	"math"
	"slices"
	"sort"
	"strings"
)

// EvalContext describes who a flag is being evaluated for.
type EvalContext struct {
	// Subject is the primary sticky bucketing key (e.g. user_id, org_id, or visitor cookie).
	Subject string `json:"subject,omitempty"`
	// Subjects are additional override subjects checked in order after Subject (e.g. [org_id]).
	Subjects []string `json:"subjects,omitempty"`
	// Internal marks an internal/staff account (only trusted from server-side callers).
	Internal bool `json:"internal,omitempty"`
	// Attributes holds optional targeting attributes matched by flag rules.
	Attributes map[string]string `json:"attributes,omitempty"`
}

// Result is the evaluated outcome of a single flag.
type Result struct {
	Key     string          `json:"key"`
	Enabled bool            `json:"enabled"`
	Variant string          `json:"variant"`
	Value   json.RawMessage `json:"value"`
	Reason  Reason          `json:"reason"`
	RuleID  string          `json:"rule_id,omitempty"`
}

// EdgeResult is the minimal browser-safe result returned by /_berth/flags (omits internal rule IDs).
type EdgeResult struct {
	Enabled bool            `json:"enabled"`
	Variant string          `json:"variant"`
	Value   json.RawMessage `json:"value"`
}

// Bucket10000 hashes input with SHA-256 and returns the 256-bit big-endian integer mod 10000.
// This matches Python's `int(hashlib.sha256(raw.encode()).hexdigest(), 16) % 10000` bit-for-bit
// while staying within 32-bit integers and IEEE-754 safe numbers in JS.
func Bucket10000(input string) int {
	sum := sha256.Sum256([]byte(input))
	rem := 0
	for _, b := range sum {
		rem = (rem*256 + int(b)) % 10000
	}
	return rem
}

// WinnerVariant returns the variant served when a flag's status is completed.
// For binary flags it is "treatment"; for multi-arm flags it is the highest-weight variant
// (deterministic tie-break: alphabetically first).
func WinnerVariant(f Flag) string {
	if len(f.Variants) == 0 {
		return "treatment"
	}
	names := make([]string, 0, len(f.Variants))
	for k := range f.Variants {
		names = append(names, k)
	}
	sort.Strings(names)
	best := names[0]
	bestW := f.Variants[best]
	for _, name := range names[1:] {
		if w := f.Variants[name]; w > bestW {
			best = name
			bestW = w
		}
	}
	return best
}

// pickArm selects a multi-arm variant using an independent hash key so changing percentage
// never reshuffles already-included subjects across arms.
func pickArm(salt, key, subject string, variants map[string]int) string {
	if len(variants) == 0 {
		return "treatment"
	}
	total := 0
	names := make([]string, 0, len(variants))
	for name, w := range variants {
		if w > 0 {
			total += w
		}
		names = append(names, name)
	}
	if total <= 0 {
		return "treatment"
	}
	sort.Strings(names)
	armVal := Bucket10000(salt + ":" + key + ":" + subject + ":arm")
	cumulative := 0
	for _, name := range names[:len(names)-1] {
		cumulative += variants[name]
		if armVal < (cumulative*10000)/total {
			return name
		}
	}
	return names[len(names)-1]
}

func resolveValue(f Flag, variant string, enabled bool) json.RawMessage {
	if f.Payloads != nil {
		if raw, ok := f.Payloads[variant]; ok && len(raw) > 0 {
			return append(json.RawMessage(nil), raw...)
		}
	}
	if len(f.Variants) == 0 {
		if enabled {
			return json.RawMessage("true")
		}
		return json.RawMessage("false")
	}
	b, _ := json.Marshal(variant)
	return json.RawMessage(b)
}

func makeResult(f Flag, variant string, reason Reason, ruleID string) Result {
	enabled := variant != "control" && variant != ""
	return Result{
		Key:     f.Key,
		Enabled: enabled,
		Variant: variant,
		Value:   resolveValue(f, variant, enabled),
		Reason:  reason,
		RuleID:  ruleID,
	}
}

func matchRule(r Rule, attrs map[string]string) bool {
	if len(r.Conditions) == 0 {
		return false
	}
	for _, c := range r.Conditions {
		val, exists := attrs[c.Attribute]
		switch c.Op {
		case OpEq:
			if !exists || len(c.Values) == 0 || val != c.Values[0] {
				return false
			}
		case OpNeq:
			if exists && len(c.Values) > 0 && val == c.Values[0] {
				return false
			}
		case OpIn:
			if !exists || !slices.Contains(c.Values, val) {
				return false
			}
		case OpNotIn:
			if exists && slices.Contains(c.Values, val) {
				return false
			}
		case OpContains:
			if !exists {
				return false
			}
			matched := false
			for _, sub := range c.Values {
				if strings.Contains(val, sub) {
					matched = true
					break
				}
			}
			if !matched {
				return false
			}
		case OpPrefix:
			if !exists {
				return false
			}
			matched := false
			for _, p := range c.Values {
				if strings.HasPrefix(val, p) {
					matched = true
					break
				}
			}
			if !matched {
				return false
			}
		case OpSuffix:
			if !exists {
				return false
			}
			matched := false
			for _, s := range c.Values {
				if strings.HasSuffix(val, s) {
					matched = true
					break
				}
			}
			if !matched {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// Evaluate computes the deterministic result of flag f for ctx.
func Evaluate(f Flag, ctx EvalContext) Result {
	switch f.Status {
	case StatusOff, "":
		return makeResult(f, "control", ReasonOff, "")
	case StatusCompleted:
		return makeResult(f, WinnerVariant(f), ReasonCompleted, "")
	}

	// 1. Explicit per-subject overrides (primary Subject first, then Subjects in order).
	if len(f.Overrides) > 0 {
		if ctx.Subject != "" {
			if v, ok := f.Overrides[ctx.Subject]; ok {
				return makeResult(f, v, ReasonOverride, "")
			}
		}
		for _, sub := range ctx.Subjects {
			if sub == "" {
				continue
			}
			if v, ok := f.Overrides[sub]; ok {
				return makeResult(f, v, ReasonOverride, "")
			}
		}
	}

	// 2. Internal account access (only when caller is trusted and flag opts in).
	if ctx.Internal && f.InternalVariant != "" {
		return makeResult(f, f.InternalVariant, ReasonInternal, "")
	}

	// 3. Ordered attribute targeting rules.
	for _, r := range f.Rules {
		if !matchRule(r, ctx.Attributes) {
			continue
		}
		if r.Percentage != nil {
			pct := RoundPercentage(*r.Percentage)
			threshold := int(math.Round(pct * 100))
			if threshold <= 0 {
				return makeResult(f, "control", ReasonRule, r.ID)
			}
			if threshold < 10000 {
				if ctx.Subject == "" {
					return makeResult(f, "control", ReasonDefault, r.ID)
				}
				bucket := Bucket10000(f.Salt + ":" + f.Key + ":rule:" + r.ID + ":" + ctx.Subject)
				if bucket >= threshold {
					return makeResult(f, "control", ReasonRule, r.ID)
				}
			}
		}
		if r.Variant != "" {
			return makeResult(f, r.Variant, ReasonRule, r.ID)
		}
		if len(f.Variants) == 0 {
			return makeResult(f, "treatment", ReasonRule, r.ID)
		}
		if ctx.Subject == "" {
			return makeResult(f, "control", ReasonDefault, r.ID)
		}
		return makeResult(f, pickArm(f.Salt, f.Key, ctx.Subject, f.Variants), ReasonRule, r.ID)
	}

	// 4. Default deterministic sticky percentage rollout.
	threshold := int(math.Round(RoundPercentage(f.Percentage) * 100))
	if threshold <= 0 {
		return makeResult(f, "control", ReasonRollout, "")
	}
	if threshold >= 10000 && len(f.Variants) == 0 {
		return makeResult(f, "treatment", ReasonRollout, "")
	}
	if ctx.Subject == "" {
		return makeResult(f, "control", ReasonDefault, "")
	}
	if threshold < 10000 {
		bucket := Bucket10000(f.Salt + ":" + f.Key + ":" + ctx.Subject)
		if bucket >= threshold {
			return makeResult(f, "control", ReasonRollout, "")
		}
	}
	return makeResult(f, pickArm(f.Salt, f.Key, ctx.Subject, f.Variants), ReasonRollout, "")
}

// EvaluateAll evaluates all flags in doc (or only the requested keys when non-empty).
// Requested keys that do not exist in doc are returned with ReasonNotFound and Enabled=false.
func EvaluateAll(doc Document, ctx EvalContext, keys []string) map[string]Result {
	if len(keys) == 0 {
		out := make(map[string]Result, len(doc.Flags))
		for _, f := range doc.Flags {
			out[f.Key] = Evaluate(f, ctx)
		}
		return out
	}
	byKey := make(map[string]Flag, len(doc.Flags))
	for _, f := range doc.Flags {
		byKey[f.Key] = f
	}
	out := make(map[string]Result, len(keys))
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if f, ok := byKey[k]; ok {
			out[k] = Evaluate(f, ctx)
		} else {
			out[k] = Result{
				Key:     k,
				Enabled: false,
				Variant: "control",
				Value:   json.RawMessage("false"),
				Reason:  ReasonNotFound,
			}
		}
	}
	return out
}

// EvaluateEdge evaluates a client-exposed document for browser requests (never honors Internal).
func EvaluateEdge(doc Document, subject string, attrs map[string]string, keys []string) map[string]EdgeResult {
	res := EvaluateAll(doc, EvalContext{
		Subject:    subject,
		Internal:   false,
		Attributes: attrs,
	}, keys)
	out := make(map[string]EdgeResult, len(res))
	for k, r := range res {
		out[k] = EdgeResult{
			Enabled: r.Enabled,
			Variant: r.Variant,
			Value:   r.Value,
		}
	}
	return out
}
