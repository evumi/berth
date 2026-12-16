// Package flags defines Berth's feature flag model, validation, deterministic sticky-hash
// evaluator, and the /v1/flags HTTP handler shared by the panel, node agents, and edge proxy.
// It uses only the Go standard library (plus internal/configdoc for shared token/rate-limit
// helpers and secret-pattern warnings).
package flags

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/evumi/berth/internal/configdoc"
)

// Limits bound flag documents so they stay well under the agent's 4 MiB gRPC limit and
// hold comfortably in node memory.
const (
	MaxFlags           = 200
	MaxDocumentBytes   = 256 << 10 // 256 KiB canonical per environment
	MaxOrgBytes        = 2 << 20   // 2 MiB across all environments in an org
	MaxEdgeBytes       = 64 << 10  // 64 KiB client-exposed projection per environment
	MaxVariants        = 10
	MaxOverrides       = 500
	MaxRules           = 20
	MaxConditions      = 10
	MaxConditionValues = 100
	MaxPayloadBytes    = 16 << 10
	MaxEvalBodyBytes   = 64 << 10
	MaxEvalSubjects    = 32
	MaxEvalAttributes  = 64
	MaxEvalAttrKeyLen  = 64
	MaxEvalAttrValLen  = 512
	MaxEvalSubjectLen  = 256
)

// Empty is the canonical empty flag document.
var Empty = []byte(`{"flags":[]}`)

// Status is a flag's rollout lifecycle state.
type Status string

const (
	StatusOff       Status = "off"
	StatusRunning   Status = "running"
	StatusCompleted Status = "completed"
)

// Reason explains why an evaluation produced its variant.
type Reason string

const (
	ReasonOff       Reason = "off"
	ReasonCompleted Reason = "completed"
	ReasonOverride  Reason = "override"
	ReasonInternal  Reason = "internal"
	ReasonRule      Reason = "rule"
	ReasonRollout   Reason = "rollout"
	ReasonDefault   Reason = "default"
	ReasonNotFound  Reason = "not_found"
)

// Operator is a targeting condition operator.
type Operator string

const (
	OpEq       Operator = "eq"
	OpNeq      Operator = "neq"
	OpIn       Operator = "in"
	OpNotIn    Operator = "not_in"
	OpContains Operator = "contains"
	OpPrefix   Operator = "prefix"
	OpSuffix   Operator = "suffix"
)

// Condition matches one attribute of EvalContext.Attributes.
type Condition struct {
	Attribute string   `json:"attribute"`
	Op        Operator `json:"op"`
	Values    []string `json:"values"`
}

// Rule is an ordered targeting rule evaluated before the default percentage rollout.
type Rule struct {
	ID          string      `json:"id"`
	Description string      `json:"description,omitempty"`
	Conditions  []Condition `json:"conditions"`
	// Variant to serve when matched ("" uses multi-arm hash or "treatment" for binary flags).
	Variant string `json:"variant,omitempty"`
	// Percentage optionally gates matched subjects (0-100 in 0.01 steps). Nil means 100%.
	Percentage *float64 `json:"percentage,omitempty"`
}

// Flag defines a single feature flag or percentage rollout.
type Flag struct {
	Key         string `json:"key"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	Status      Status `json:"status"`
	// Percentage is 0-100 in steps of 0.01 (10,000 buckets, supporting 0.01% canaries).
	Percentage float64 `json:"percentage"`
	// Variants maps multi-arm treatment names to relative integer weights (1-100).
	// Empty means a classic binary boolean flag ("treatment" vs "control").
	Variants map[string]int `json:"variants,omitempty"`
	// Payloads maps variant name (including "control" / "treatment") to arbitrary JSON values.
	Payloads map[string]json.RawMessage `json:"payloads,omitempty"`
	// Salt isolates hashing across flags. Auto-generated when empty on creation.
	Salt string `json:"salt"`
	// Overrides pins specific subject IDs (user_id, org_id, etc.) to a variant ahead of hashing.
	Overrides map[string]string `json:"overrides,omitempty"`
	// InternalVariant is the variant given to internal accounts (EvalContext.Internal == true)
	// while Status == running, ahead of rules and percentage hashing. Empty disables it.
	InternalVariant string `json:"internal_variant,omitempty"`
	// Rules are ordered attribute-targeting rules evaluated before the default rollout.
	Rules []Rule `json:"rules,omitempty"`
	// HoldoutRequired enforces experiment integrity: once set, cannot be turned off, forbids
	// internal_variant and >=100%/completed, and once running forbids lowering percentage,
	// changing variants, going back to off, or rotating salt.
	HoldoutRequired bool `json:"holdout_required,omitempty"`
	// ClientExposed allows Berth Edge (/_berth/flags) to evaluate this flag for browsers.
	// Only evaluated values are returned; rules, salt, and overrides never leave the edge.
	ClientExposed bool `json:"client_exposed,omitempty"`
	// UpdatedAt and UpdatedBy are optional informational fields preserved on writes.
	UpdatedAt time.Time `json:"updated_at,omitempty"`
	UpdatedBy string    `json:"updated_by,omitempty"`
}

// Document is the canonical container of all flags in one environment.
type Document struct {
	Flags []Flag `json:"flags"`
}

// FieldError describes a validation error tied to a specific request field.
type FieldError struct {
	Field   string
	Message string
}

func (e *FieldError) Error() string {
	if e.Field == "" {
		return e.Message
	}
	return e.Field + ": " + e.Message
}

var (
	flagKeyRE     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)
	variantNameRE = regexp.MustCompile(`^[a-z0-9_]{1,50}$`)
	ruleIDRE      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	attrNameRE    = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
	saltRE        = regexp.MustCompile(`^[A-Za-z0-9_-]{8,128}$`)
)

// NewSalt generates a 32-character lowercase hex random salt.
func NewSalt() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("flags: rand.Read failed: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

// RoundPercentage rounds a percentage to 0.01 steps (matching 10,000 buckets).
func RoundPercentage(p float64) float64 {
	return math.Round(p*100) / 100
}

// AllowedVariants returns the set of valid variant names for f (including "control").
func AllowedVariants(f Flag) map[string]bool {
	out := map[string]bool{"control": true}
	if len(f.Variants) == 0 {
		out["treatment"] = true
		return out
	}
	for k := range f.Variants {
		out[k] = true
	}
	return out
}

// NormalizeFlag trims/defaults fields of f without mutating caller maps in place.
func NormalizeFlag(f Flag) Flag {
	f.Key = strings.TrimSpace(f.Key)
	f.Name = strings.TrimSpace(f.Name)
	f.Description = strings.TrimSpace(f.Description)
	f.Salt = strings.TrimSpace(f.Salt)
	f.InternalVariant = strings.TrimSpace(f.InternalVariant)
	if f.Status == "" {
		f.Status = StatusOff
	} else {
		f.Status = Status(strings.ToLower(strings.TrimSpace(string(f.Status))))
	}
	if !math.IsNaN(f.Percentage) && !math.IsInf(f.Percentage, 0) {
		f.Percentage = RoundPercentage(f.Percentage)
	}
	if len(f.Variants) > 0 {
		m := make(map[string]int, len(f.Variants))
		for k, v := range f.Variants {
			m[strings.TrimSpace(k)] = v
		}
		f.Variants = m
	} else {
		f.Variants = nil
	}
	if len(f.Overrides) > 0 {
		m := make(map[string]string, len(f.Overrides))
		for k, v := range f.Overrides {
			tk := strings.TrimSpace(k)
			tv := strings.TrimSpace(v)
			if tk != "" {
				m[tk] = tv
			}
		}
		if len(m) > 0 {
			f.Overrides = m
		} else {
			f.Overrides = nil
		}
	} else {
		f.Overrides = nil
	}
	if len(f.Payloads) > 0 {
		m := make(map[string]json.RawMessage, len(f.Payloads))
		for k, v := range f.Payloads {
			tk := strings.TrimSpace(k)
			if tk != "" && len(bytes.TrimSpace(v)) > 0 {
				cp := append(json.RawMessage(nil), bytes.TrimSpace(v)...)
				m[tk] = cp
			}
		}
		if len(m) > 0 {
			f.Payloads = m
		} else {
			f.Payloads = nil
		}
	} else {
		f.Payloads = nil
	}
	if len(f.Rules) > 0 {
		rules := make([]Rule, len(f.Rules))
		for i, r := range f.Rules {
			r.ID = strings.TrimSpace(r.ID)
			if r.ID == "" {
				r.ID = fmt.Sprintf("r%d", i+1)
			}
			r.Description = strings.TrimSpace(r.Description)
			r.Variant = strings.TrimSpace(r.Variant)
			if r.Percentage != nil && !math.IsNaN(*r.Percentage) && !math.IsInf(*r.Percentage, 0) {
				v := RoundPercentage(*r.Percentage)
				r.Percentage = &v
			}
			if len(r.Conditions) > 0 {
				conds := make([]Condition, len(r.Conditions))
				for j, c := range r.Conditions {
					c.Attribute = strings.TrimSpace(c.Attribute)
					c.Op = Operator(strings.ToLower(strings.TrimSpace(string(c.Op))))
					vals := make([]string, 0, len(c.Values))
					for _, val := range c.Values {
						vals = append(vals, val)
					}
					c.Values = vals
					conds[j] = c
				}
				r.Conditions = conds
			}
			rules[i] = r
		}
		f.Rules = rules
	} else {
		f.Rules = nil
	}
	if !f.UpdatedAt.IsZero() {
		f.UpdatedAt = f.UpdatedAt.UTC().Truncate(time.Second)
	}
	return f
}

// ReservedFlagKey reports whether key collides with /v1/flags or panel sub-routes.
func ReservedFlagKey(key string) bool {
	switch key {
	case "evaluate", "versions", "rollback":
		return true
	}
	return false
}

// ValidateFlag checks all static constraints on f (after NormalizeFlag).
func ValidateFlag(f Flag) error {
	if !flagKeyRE.MatchString(f.Key) {
		return &FieldError{Field: "key", Message: "key must match ^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$"}
	}
	if ReservedFlagKey(f.Key) {
		return &FieldError{Field: "key", Message: fmt.Sprintf("key %q is reserved", f.Key)}
	}
	if len(f.Name) > 200 {
		return &FieldError{Field: "name", Message: "name must be at most 200 characters"}
	}
	if len(f.Description) > 1000 {
		return &FieldError{Field: "description", Message: "description must be at most 1000 characters"}
	}
	switch f.Status {
	case StatusOff, StatusRunning, StatusCompleted:
	default:
		return &FieldError{Field: "status", Message: "status must be off, running, or completed"}
	}
	if math.IsNaN(f.Percentage) || math.IsInf(f.Percentage, 0) || f.Percentage < 0 || f.Percentage > 100 {
		return &FieldError{Field: "percentage", Message: "percentage must be between 0 and 100"}
	}
	if len(f.Variants) > MaxVariants {
		return &FieldError{Field: "variants", Message: fmt.Sprintf("at most %d variants are allowed", MaxVariants)}
	}
	for name, weight := range f.Variants {
		if name == "control" || name == "treatment" {
			return &FieldError{Field: "variants", Message: fmt.Sprintf("reserved variant name %q", name)}
		}
		if !variantNameRE.MatchString(name) {
			return &FieldError{Field: "variants", Message: fmt.Sprintf("invalid variant name %q (use lowercase letters, digits, _)", name)}
		}
		if weight < 1 || weight > 100 {
			return &FieldError{Field: "variants", Message: fmt.Sprintf("variant %q weight must be between 1 and 100", name)}
		}
	}
	allowed := AllowedVariants(f)
	if !saltRE.MatchString(f.Salt) {
		return &FieldError{Field: "salt", Message: "salt must be 8-128 URL-safe characters"}
	}
	if f.InternalVariant != "" && !allowed[f.InternalVariant] {
		return &FieldError{Field: "internal_variant", Message: fmt.Sprintf("internal_variant %q is not a valid variant", f.InternalVariant)}
	}
	if len(f.Overrides) > MaxOverrides {
		return &FieldError{Field: "overrides", Message: fmt.Sprintf("at most %d overrides are allowed per flag", MaxOverrides)}
	}
	for sub, v := range f.Overrides {
		if len(sub) == 0 || len(sub) > 256 {
			return &FieldError{Field: "overrides", Message: "override subject must be 1-256 characters"}
		}
		if !allowed[v] {
			return &FieldError{Field: "overrides", Message: fmt.Sprintf("override for %q references unknown variant %q", sub, v)}
		}
	}
	for k, raw := range f.Payloads {
		if !allowed[k] {
			return &FieldError{Field: "payloads", Message: fmt.Sprintf("payload references unknown variant %q", k)}
		}
		if len(raw) > MaxPayloadBytes {
			return &FieldError{Field: "payloads", Message: fmt.Sprintf("payload for %q exceeds %d bytes", k, MaxPayloadBytes)}
		}
		if !json.Valid(raw) {
			return &FieldError{Field: "payloads", Message: fmt.Sprintf("payload for %q is not valid JSON", k)}
		}
	}
	if len(f.Rules) > MaxRules {
		return &FieldError{Field: "rules", Message: fmt.Sprintf("at most %d rules are allowed per flag", MaxRules)}
	}
	seenRule := make(map[string]bool, len(f.Rules))
	for i, r := range f.Rules {
		if !ruleIDRE.MatchString(r.ID) {
			return &FieldError{Field: fmt.Sprintf("rules[%d].id", i), Message: "rule id must match ^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$"}
		}
		if seenRule[r.ID] {
			return &FieldError{Field: fmt.Sprintf("rules[%d].id", i), Message: fmt.Sprintf("duplicate rule id %q", r.ID)}
		}
		seenRule[r.ID] = true
		if len(r.Description) > 200 {
			return &FieldError{Field: fmt.Sprintf("rules[%d].description", i), Message: "rule description must be at most 200 characters"}
		}
		if r.Variant != "" && !allowed[r.Variant] {
			return &FieldError{Field: fmt.Sprintf("rules[%d].variant", i), Message: fmt.Sprintf("unknown variant %q", r.Variant)}
		}
		if r.Percentage != nil {
			p := *r.Percentage
			if math.IsNaN(p) || math.IsInf(p, 0) || p < 0 || p > 100 {
				return &FieldError{Field: fmt.Sprintf("rules[%d].percentage", i), Message: "rule percentage must be between 0 and 100"}
			}
		}
		if len(r.Conditions) == 0 || len(r.Conditions) > MaxConditions {
			return &FieldError{Field: fmt.Sprintf("rules[%d].conditions", i), Message: fmt.Sprintf("rule must have 1-%d conditions", MaxConditions)}
		}
		for j, c := range r.Conditions {
			if !attrNameRE.MatchString(c.Attribute) {
				return &FieldError{Field: fmt.Sprintf("rules[%d].conditions[%d].attribute", i, j), Message: "invalid attribute name"}
			}
			switch c.Op {
			case OpEq, OpNeq, OpIn, OpNotIn, OpContains, OpPrefix, OpSuffix:
			default:
				return &FieldError{Field: fmt.Sprintf("rules[%d].conditions[%d].op", i, j), Message: "unsupported operator"}
			}
			if len(c.Values) == 0 || len(c.Values) > MaxConditionValues {
				return &FieldError{Field: fmt.Sprintf("rules[%d].conditions[%d].values", i, j), Message: fmt.Sprintf("condition must have 1-%d values", MaxConditionValues)}
			}
			for _, v := range c.Values {
				if len(v) > 256 {
					return &FieldError{Field: fmt.Sprintf("rules[%d].conditions[%d].values", i, j), Message: "condition value exceeds 256 characters"}
				}
			}
		}
	}
	return ValidateTransition(nil, f)
}

// ValidateTransition enforces holdout_required invariants when creating or updating a flag.
func ValidateTransition(prev *Flag, next Flag) error {
	required := prev != nil && prev.HoldoutRequired
	if required && !next.HoldoutRequired {
		return &FieldError{Field: "holdout_required", Message: "holdout_required cannot be turned off once set"}
	}
	if !required && !next.HoldoutRequired {
		return nil
	}
	if next.InternalVariant != "" {
		return &FieldError{Field: "internal_variant", Message: "a holdout_required flag cannot set internal_variant (it would remove internal subjects from control)"}
	}
	if next.Status == StatusCompleted {
		return &FieldError{Field: "status", Message: "a holdout_required flag cannot be completed (rolling out to 100% empties the control group)"}
	}
	if next.Percentage >= 100 {
		return &FieldError{Field: "percentage", Message: "a holdout_required flag must keep percentage below 100"}
	}
	for i, r := range next.Rules {
		if r.Percentage == nil || *r.Percentage >= 100 {
			return &FieldError{Field: fmt.Sprintf("rules[%d].percentage", i), Message: "a holdout_required flag requires every rule to set percentage below 100"}
		}
	}
	if prev == nil || prev.Status == StatusOff {
		return nil
	}
	if next.Status == StatusOff {
		return &FieldError{Field: "status", Message: "a started holdout_required flag cannot go back to off"}
	}
	if next.Percentage < prev.Percentage {
		return &FieldError{Field: "percentage", Message: "a started holdout_required flag can only raise its percentage"}
	}
	if !equalVariants(prev.Variants, next.Variants) {
		return &FieldError{Field: "variants", Message: "a started holdout_required flag cannot change variants"}
	}
	if next.Salt != prev.Salt {
		return &FieldError{Field: "salt", Message: "a started holdout_required flag cannot rotate salt"}
	}
	if !equalOverrides(prev.Overrides, next.Overrides) {
		return &FieldError{Field: "overrides", Message: "a started holdout_required flag cannot change overrides"}
	}
	if !equalRules(prev.Rules, next.Rules) {
		return &FieldError{Field: "rules", Message: "a started holdout_required flag cannot change rules"}
	}
	return nil
}

func equalOverrides(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

func equalRules(a, b []Rule) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].Description != b[i].Description || a[i].Variant != b[i].Variant {
			return false
		}
		if (a[i].Percentage == nil) != (b[i].Percentage == nil) {
			return false
		}
		if a[i].Percentage != nil && *a[i].Percentage != *b[i].Percentage {
			return false
		}
		if len(a[i].Conditions) != len(b[i].Conditions) {
			return false
		}
		for j := range a[i].Conditions {
			ca, cb := a[i].Conditions[j], b[i].Conditions[j]
			if ca.Attribute != cb.Attribute || ca.Op != cb.Op || !slices.Equal(ca.Values, cb.Values) {
				return false
			}
		}
	}
	return true
}

func equalVariants(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

// Canonical validates and encodes doc into deterministic canonical JSON (sorted by flag key,
// compact, HTML-unescaped). Previous document (optional) is used to validate holdout transitions.
func Canonical(doc Document, prev *Document) (Document, []byte, error) {
	if len(doc.Flags) > MaxFlags {
		return Document{}, nil, &FieldError{Field: "flags", Message: fmt.Sprintf("at most %d flags are allowed per environment", MaxFlags)}
	}
	prevByKey := map[string]Flag{}
	if prev != nil {
		for _, pf := range prev.Flags {
			prevByKey[pf.Key] = pf
		}
	}
	seen := make(map[string]bool, len(doc.Flags))
	norm := make([]Flag, 0, len(doc.Flags))
	for _, raw := range doc.Flags {
		f := NormalizeFlag(raw)
		if f.Salt == "" {
			if pf, ok := prevByKey[f.Key]; ok && pf.Salt != "" {
				f.Salt = pf.Salt
			} else {
				f.Salt = NewSalt()
			}
		}
		if err := ValidateFlag(f); err != nil {
			var fe *FieldError
			if errors.As(err, &fe) {
				if f.Key != "" {
					return Document{}, nil, &FieldError{Field: "flags." + f.Key + "." + fe.Field, Message: fe.Message}
				}
			}
			return Document{}, nil, err
		}
		if seen[f.Key] {
			return Document{}, nil, &FieldError{Field: "flags." + f.Key, Message: fmt.Sprintf("duplicate flag key %q", f.Key)}
		}
		seen[f.Key] = true
		if pf, ok := prevByKey[f.Key]; ok {
			if err := ValidateTransition(&pf, f); err != nil {
				var fe *FieldError
				if errors.As(err, &fe) {
					return Document{}, nil, &FieldError{Field: "flags." + f.Key + "." + fe.Field, Message: fe.Message}
				}
				return Document{}, nil, err
			}
		}
		norm = append(norm, f)
	}
	if prev != nil {
		for _, pf := range prev.Flags {
			if pf.HoldoutRequired && pf.Status == StatusRunning && !seen[pf.Key] {
				return Document{}, nil, &FieldError{Field: "flags." + pf.Key, Message: "a running holdout_required flag cannot be deleted"}
			}
		}
	}
	sort.Slice(norm, func(i, j int) bool { return norm[i].Key < norm[j].Key })
	outDoc := Document{Flags: norm}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(outDoc); err != nil {
		return Document{}, nil, fmt.Errorf("encode flags: %w", err)
	}
	raw := bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})
	// Canonicalize nested payload JSON via configdoc.Canonical so key order inside payloads
	// produces stable digests.
	canon, err := configdoc.Canonical(raw, "flags")
	if err != nil {
		return Document{}, nil, &FieldError{Field: "flags", Message: err.Error()}
	}
	if len(canon) > MaxDocumentBytes {
		return Document{}, nil, &FieldError{Field: "flags", Message: fmt.Sprintf("flag document exceeds %d bytes", MaxDocumentBytes)}
	}
	return outDoc, canon, nil
}

// Parse decodes a stored or pushed flag document. Empty input yields an empty Document.
func Parse(raw []byte) (Document, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return Document{Flags: []Flag{}}, nil
	}
	var doc Document
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return Document{}, fmt.Errorf("parse flags: %w", err)
	}
	if doc.Flags == nil {
		doc.Flags = []Flag{}
	}
	return doc, nil
}

// Digest returns the 32-char lowercase hex digest of canonical flag document bytes
// (first 16 bytes of SHA-256, matching configdoc.Digest).
func Digest(doc []byte) string {
	sum := sha256.Sum256(doc)
	return hex.EncodeToString(sum[:16])
}

// EdgePayload is the compact JSON payload pushed to Berth Edge (EdgeHost.flags_json).
// It carries only client_exposed=true flags plus a digest computed strictly over those exposed
// flags so mutations to server-side flags never leak to unauthenticated browser clients.
type EdgePayload struct {
	Digest string `json:"digest"`
	Flags  []Flag `json:"flags"`
}

func exposedEdgeFlags(doc Document) []Flag {
	var exposed []Flag
	for _, f := range doc.Flags {
		if f.ClientExposed {
			// Browsers cannot assert internal=true or server-side subject identities; strip
			// overrides, internal_variant, and attribution metadata before pushing to Edge.
			cp := f
			cp.Overrides = nil
			cp.InternalVariant = ""
			cp.UpdatedBy = ""
			cp.UpdatedAt = time.Time{}
			exposed = append(exposed, cp)
		}
	}
	return exposed
}

// MarshalEdgePayload builds the compact JSON payload for EdgeHost.flags_json, returning nil when
// doc has no client_exposed flags. Its Digest hashes strictly the exposed flags subset.
func MarshalEdgePayload(doc Document) ([]byte, error) {
	exposed := exposedEdgeFlags(doc)
	if len(exposed) == 0 {
		return nil, nil
	}
	var docBuf bytes.Buffer
	docEnc := json.NewEncoder(&docBuf)
	docEnc.SetEscapeHTML(false)
	if err := docEnc.Encode(Document{Flags: exposed}); err != nil {
		return nil, err
	}
	digest := Digest(bytes.TrimSuffix(docBuf.Bytes(), []byte{'\n'}))

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(EdgePayload{Digest: digest, Flags: exposed}); err != nil {
		return nil, err
	}
	raw := bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})
	if len(raw) > MaxEdgeBytes {
		return nil, fmt.Errorf("client-exposed flags exceed %d bytes", MaxEdgeBytes)
	}
	return raw, nil
}

// ParseEdgePayload decodes EdgeHost.flags_json on Berth Edge.
func ParseEdgePayload(raw []byte) (*EdgePayload, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if len(trimmed) > MaxEdgeBytes {
		return nil, fmt.Errorf("edge flags payload exceeds %d bytes", MaxEdgeBytes)
	}
	var p EdgePayload
	if err := json.Unmarshal(trimmed, &p); err != nil {
		return nil, fmt.Errorf("parse edge flags: %w", err)
	}
	if p.Flags == nil {
		p.Flags = []Flag{}
	}
	// Defense in depth: strip overrides and internal_variant even if an older panel sent them.
	for i := range p.Flags {
		p.Flags[i].Overrides = nil
		p.Flags[i].InternalVariant = ""
	}
	return &p, nil
}

// ClientExposedDocument extracts ONLY ClientExposed flags for Edge (/_berth/flags) delivery.
// Returns nil bytes when no flag is client-exposed.
func ClientExposedDocument(doc Document) ([]byte, error) {
	exposed := exposedEdgeFlags(doc)
	if len(exposed) == 0 {
		return nil, nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(Document{Flags: exposed}); err != nil {
		return nil, err
	}
	raw := bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})
	if len(raw) > MaxEdgeBytes {
		return nil, fmt.Errorf("client-exposed flags exceed %d bytes", MaxEdgeBytes)
	}
	return raw, nil
}

// Change summarizes flag keys added, removed, or changed between two documents (for audit logs,
// never including secret or payload values).
type Change struct {
	Added   []string
	Removed []string
	Changed []string
}

// Diff compares two flag documents by flag key.
func Diff(before, after Document) Change {
	bm := make(map[string][]byte, len(before.Flags))
	for _, f := range before.Flags {
		b, _ := json.Marshal(f)
		bm[f.Key] = b
	}
	am := make(map[string][]byte, len(after.Flags))
	for _, f := range after.Flags {
		b, _ := json.Marshal(f)
		am[f.Key] = b
	}
	var ch Change
	for k, ab := range am {
		bb, ok := bm[k]
		if !ok {
			ch.Added = append(ch.Added, k)
		} else if !bytes.Equal(bb, ab) {
			ch.Changed = append(ch.Changed, k)
		}
	}
	for k := range bm {
		if _, ok := am[k]; !ok {
			ch.Removed = append(ch.Removed, k)
		}
	}
	slices.Sort(ch.Added)
	slices.Sort(ch.Removed)
	slices.Sort(ch.Changed)
	return ch
}

var flagKeyFieldPathRE = regexp.MustCompile(`^flags\[\d+\]\.key$`)

// ScanWarnings runs secret-like value detection over canonical flag bytes (never blocking).
// The structural flag identifier field `flags[i].key` is excluded from key-name entropy
// heuristics so ordinary snake_case flag names >=16 chars (e.g. search_ranker_exp) do not
// trigger false positives, while known secret patterns and payload fields are still checked.
func ScanWarnings(canon []byte) []configdoc.Warning {
	if len(canon) == 0 {
		return nil
	}
	raw := configdoc.Scan(canon)
	if len(raw) == 0 {
		return nil
	}
	out := make([]configdoc.Warning, 0, len(raw))
	for _, w := range raw {
		if w.Code == "secret_key_name" && flagKeyFieldPathRE.MatchString(w.Path) {
			continue
		}
		out = append(out, w)
	}
	return out
}
