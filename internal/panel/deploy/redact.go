package deploy

import (
	"maps"

	agentredact "github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/core"
)

// Redactor removes secret values from text that leaves the orchestrator (errors, events, build
// logs). It delegates matching to the single-pass Aho-Corasick agent redactor (internal/agent/redact),
// so the panel and agent apply the exact same variants (plain, standard/URL/raw-std/raw-URL
// base64, query/path URL-escape, and multi-line fragments) and whole-token rules.
//
// Values explicitly added via Add (registry passwords, git tokens, build secrets, TLS files,
// etc.) are recorded in strict and are never downgraded to whole-token-only by Relax.
type Redactor struct {
	raw     []string // plain values and multi-line fragments; what Values returns
	strict  map[string]bool
	relaxed map[string]bool
	inner   *agentredact.Redactor
}

// NewRedactor builds a Redactor; empty values are ignored.
func NewRedactor(values ...[]string) *Redactor {
	return buildRedactor(nil, nil, values...)
}

func buildRedactor(strictIn, relaxedIn map[string]bool, values ...[]string) *Redactor {
	rawSeen := map[string]bool{}
	var raw []string
	addRaw := func(s string) {
		if s == "" || rawSeen[s] {
			return
		}
		rawSeen[s] = true
		raw = append(raw, s)
	}
	for _, vs := range values {
		for _, v := range vs {
			if v == "" {
				continue
			}
			addRaw(v)
			for _, l := range agentredact.Lines(v) {
				addRaw(l)
			}
		}
	}
	strict := maps.Clone(strictIn)
	relaxed := map[string]bool{}
	for v := range relaxedIn {
		if !strict[v] {
			relaxed[v] = true
		}
	}
	var strictVals, tokenVals []string
	for _, v := range raw {
		if relaxed[v] && !strict[v] {
			tokenVals = append(tokenVals, v)
		} else {
			strictVals = append(strictVals, v)
		}
	}
	return &Redactor{
		raw:     raw,
		strict:  strict,
		relaxed: relaxed,
		inner:   agentredact.NewSplitMinLen(strictVals, tokenVals, 1),
	}
}

// Add returns a Redactor that also covers values as strict (substring) secrets. Values added
// without variable names are never relaxed by later Relax calls.
func (r *Redactor) Add(values ...string) *Redactor {
	var raw []string
	strict := map[string]bool{}
	relaxed := map[string]bool{}
	if r != nil {
		raw = r.raw
		maps.Copy(strict, r.strict)
		maps.Copy(relaxed, r.relaxed)
	}
	for _, v := range values {
		if v == "" {
			continue
		}
		strict[v] = true
		delete(relaxed, v)
		for _, l := range agentredact.Lines(v) {
			strict[l] = true
			delete(relaxed, l)
		}
	}
	return buildRedactor(strict, relaxed, raw, values)
}

// AddFromEnv returns a Redactor that adds values from an environment map and applies whole-token
// relaxation for values that env holds only under non-secret names. Values already marked strict
// via Add (e.g. git/registry credentials or build-only secrets) stay strict.
func (r *Redactor) AddFromEnv(values []string, env map[string]string) *Redactor {
	var raw []string
	strict := map[string]bool{}
	relaxed := map[string]bool{}
	if r != nil {
		raw = r.raw
		maps.Copy(strict, r.strict)
		maps.Copy(relaxed, r.relaxed)
	}
	envRelaxed := core.LogRelaxedValues(env)
	for k, v := range env {
		if v != "" && (core.LogSecretName(k) || !core.LogTokenOnly(v)) {
			strict[v] = true
			delete(relaxed, v)
		}
	}
	for v := range envRelaxed {
		if !strict[v] {
			relaxed[v] = true
		}
	}
	return buildRedactor(strict, relaxed, raw, values)
}

// Relax returns a Redactor in which the plain form of every value that env holds only under
// names without a secret marker (and that is short) replaces as a whole token, unless that
// value was explicitly marked strict (via Add or a secret-named variable in env).
func (r *Redactor) Relax(env map[string]string) *Redactor {
	return r.AddFromEnv(nil, env)
}

// Values returns the plain values (and lines of multi-line values) the Redactor matches. The
// agent derives the encoded forms itself, which keeps the whole-token rule tied to the value.
func (r *Redactor) Values() []string {
	if r == nil {
		return nil
	}
	return append([]string(nil), r.raw...)
}

// String scrubs s.
func (r *Redactor) String(s string) string {
	if r == nil || r.inner == nil {
		return s
	}
	return r.inner.String(s)
}

// Bytes scrubs b.
func (r *Redactor) Bytes(b []byte) []byte {
	if r == nil || r.inner == nil || r.inner.Empty() {
		return b
	}
	return r.inner.Redact(b)
}
