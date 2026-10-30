package deploy

import (
	"encoding/base64"
	"net/url"
	"sort"
	"strings"
)

// Redactor removes secret values from text that leaves the orchestrator (errors, events, build
// logs). It matches each value and its base64 and URL-encoded forms, and each line of a
// multi-line value on its own (a PEM key printed line by line), like the agent does.
type Redactor struct {
	needles []string
}

// NewRedactor builds a Redactor; empty values are ignored.
func NewRedactor(values ...[]string) *Redactor {
	seen := map[string]bool{}
	var n []string
	add := func(s string) {
		if s != "" && !seen[s] {
			seen[s] = true
			n = append(n, s)
		}
	}
	for _, vs := range values {
		for _, v := range vs {
			if v == "" {
				continue
			}
			add(v)
			add(base64.StdEncoding.EncodeToString([]byte(v)))
			add(base64.RawStdEncoding.EncodeToString([]byte(v)))
			add(base64.URLEncoding.EncodeToString([]byte(v)))
			add(url.QueryEscape(v))
			add(url.PathEscape(v))
			for _, l := range lines(v) {
				add(l)
			}
		}
	}
	// Longest first so a value that contains another is replaced whole.
	sort.Slice(n, func(i, j int) bool { return len(n[i]) > len(n[j]) })
	return &Redactor{needles: n}
}

// minLineLen is redact.MinLineLen (internal/agent/redact): shorter lines of a multi-line value
// are mostly structure ("{", "},") and would blank ordinary output.
const minLineLen = 8

// lines returns the lines of a multi-line value redacted on their own, trimmed of whitespace
// and \r. They are in Values too, so the agent matches them even before it splits values itself.
func lines(v string) []string {
	if !strings.ContainsAny(v, "\r\n") {
		return nil
	}
	var out []string
	for _, l := range strings.FieldsFunc(v, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if l = strings.TrimSpace(l); len(l) >= minLineLen {
			out = append(out, l)
		}
	}
	return out
}

// Add returns a Redactor that also covers values.
func (r *Redactor) Add(values ...string) *Redactor {
	return NewRedactor(r.needles, values)
}

// Values returns the plain values (and encodings) the Redactor matches.
func (r *Redactor) Values() []string { return append([]string(nil), r.needles...) }

// String scrubs s.
func (r *Redactor) String(s string) string {
	if r == nil {
		return s
	}
	for _, v := range r.needles {
		if strings.Contains(s, v) {
			s = strings.ReplaceAll(s, v, "***")
		}
	}
	return s
}

// Bytes scrubs b.
func (r *Redactor) Bytes(b []byte) []byte {
	if r == nil || len(r.needles) == 0 {
		return b
	}
	return []byte(r.String(string(b)))
}
