package deploy

import (
	"encoding/base64"
	"net/url"
	"sort"
	"strings"

	"github.com/evumi/berth/internal/core"
)

// Redactor removes secret values from text that leaves the orchestrator (errors, events, build
// logs). It matches each value and its base64 and URL-encoded forms, and each line of a
// multi-line value on its own (a PEM key printed line by line), like the agent does. Every form
// of every value is replaced as a substring, except the plain form of a value that Relax found
// only under names without a secret marker (core.LogRelaxedValues): that replaces as a whole token.
type Redactor struct {
	raw     []string // the values and value lines as given; what Values returns
	relaxed map[string]bool
	needles []needle
}

type needle struct {
	s     string
	token bool
}

// NewRedactor builds a Redactor; empty values are ignored.
func NewRedactor(values ...[]string) *Redactor { return newRedactor(nil, values...) }

func newRedactor(relaxed map[string]bool, values ...[]string) *Redactor {
	idx := map[string]int{}
	var n []needle
	add := func(s string, token bool) {
		if i, ok := idx[s]; ok {
			if n[i].token && !token { // a substring source wins
				n[i].token = false
			}
			return
		}
		idx[s] = len(n)
		n = append(n, needle{s, token})
	}
	rawSeen := map[string]bool{}
	var raw []string
	addRaw := func(s string) {
		if !rawSeen[s] {
			rawSeen[s] = true
			raw = append(raw, s)
		}
	}
	for _, vs := range values {
		for _, v := range vs {
			if v == "" {
				continue
			}
			addRaw(v)
			add(v, relaxed[v])
			for _, e := range []string{
				base64.StdEncoding.EncodeToString([]byte(v)),
				base64.RawStdEncoding.EncodeToString([]byte(v)),
				base64.URLEncoding.EncodeToString([]byte(v)),
				url.QueryEscape(v),
				url.PathEscape(v),
			} {
				if e != v { // an escape that equals v is v
					add(e, false)
				}
			}
			for _, l := range lines(v) {
				addRaw(l)
				add(l, false)
			}
		}
	}
	// Longest first so a value that contains another is replaced whole.
	sort.SliceStable(n, func(i, j int) bool { return len(n[i].s) > len(n[j].s) })
	return &Redactor{raw: raw, relaxed: relaxed, needles: n}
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
	relaxed := map[string]bool{}
	for v := range r.relaxed {
		relaxed[v] = true
	}
	for _, v := range values { // a value added without its names is strict
		delete(relaxed, v)
	}
	return newRedactor(relaxed, r.raw, values)
}

// Relax returns a Redactor in which the plain form of every value that env holds only under
// names without a secret marker (and that is short) replaces as a whole token. Values env does
// not hold stay strict.
func (r *Redactor) Relax(env map[string]string) *Redactor {
	relaxed := core.LogRelaxedValues(env)
	for v := range r.relaxed {
		relaxed[v] = true
	}
	return newRedactor(relaxed, r.raw)
}

// Values returns the plain values (and lines of multi-line values) the Redactor matches. The
// agent derives the encoded forms itself, which keeps the whole-token rule tied to the value.
func (r *Redactor) Values() []string { return append([]string(nil), r.raw...) }

// String scrubs s.
func (r *Redactor) String(s string) string {
	if r == nil {
		return s
	}
	for _, n := range r.needles {
		if !strings.Contains(s, n.s) {
			continue
		}
		if n.token {
			s = replaceToken(s, n.s)
		} else {
			s = strings.ReplaceAll(s, n.s, "***")
		}
	}
	return s
}

// replaceToken replaces v where it is not embedded in a longer run of word characters.
func replaceToken(s, v string) string {
	var b strings.Builder
	prev := 0
	for i := 0; ; {
		j := strings.Index(s[i:], v)
		if j < 0 {
			break
		}
		start, end := i+j, i+j+len(v)
		before, after := -1, -1
		if start > 0 {
			before = int(s[start-1])
		}
		if end < len(s) {
			after = int(s[end])
		}
		if core.LogTokenFits(v[0], v[len(v)-1], before, after) {
			b.WriteString(s[prev:start])
			b.WriteString("***")
			prev = end
			i = end
		} else {
			i = start + 1
		}
	}
	b.WriteString(s[prev:])
	return b.String()
}

// Bytes scrubs b.
func (r *Redactor) Bytes(b []byte) []byte {
	if r == nil || len(r.needles) == 0 {
		return b
	}
	return []byte(r.String(string(b)))
}
