// Package redact removes secret values from log output before it leaves the agent.
//
// For every secret value the Redactor also matches its standard, URL-safe and unpadded base64
// encodings and its URL query- and path-escaped forms. Values shorter than MinLen bytes are
// ignored: short values ("1", "true", "dev") occur everywhere in normal output and redacting them
// would make logs unreadable without protecting anything meaningful.
//
// Matching uses an Aho–Corasick automaton, so the cost per byte does not grow with the number of
// secrets. Every byte covered by any match is replaced, overlapping matches are merged, and each
// merged run becomes a single "***".
//
// Output is matched within a line (callers buffer whole lines), so a value that spans lines (a
// PEM key, a JSON service account) would never match whole. Each line of such a value of at
// least MinLineLen bytes, trimmed of surrounding whitespace and \r, is therefore also a pattern
// of its own, which also catches the value behind per-line prefixes (BuildKit's "#5 0.123 ").
//
// Known limits: lines of a multi-line value shorter than MinLineLen survive; base64 of a secret embedded at a non-multiple-of-3 offset inside a larger base64
// blob encodes differently and is not caught; percent-encoding with lower-case hex is not caught.
package redact

import (
	"encoding/base64"
	"net/url"
	"sort"
	"strings"
)

// MinLen is the shortest secret value that is redacted.
const MinLen = 4

// MinLineLen is the shortest line of a multi-line value that is redacted on its own. It is
// higher than MinLen because such lines are often structure ("{", "},", `"a": 1,`) that would
// otherwise blank common output, while key material lines (64 base64 bytes in PEM) are long.
const MinLineLen = 8

// Mask replaces every redacted run.
var Mask = []byte("***")

// Redactor is immutable after New and safe for concurrent use. A nil *Redactor redacts nothing.
type Redactor struct {
	// trie states; state 0 is the root
	next   []map[byte]int32
	fail   []int32
	outLen []int32    // longest pattern ending at this state (including via fail links)
	depth  []int32    // length of the prefix this state stands for
	root   [256]int32 // dense root transitions; most bytes of normal output stop here
	maxLen int
}

// New builds a Redactor for the given secret values and their encoded forms.
func New(values []string) *Redactor {
	seen := map[string]struct{}{}
	for _, v := range values {
		for _, p := range variants(v) {
			if len(p) >= MinLen {
				seen[p] = struct{}{}
			}
		}
		for _, l := range Lines(v) {
			seen[l] = struct{}{}
		}
	}
	patterns := make([]string, 0, len(seen))
	for p := range seen {
		patterns = append(patterns, p)
	}
	sort.Strings(patterns) // deterministic automaton
	r := &Redactor{next: []map[byte]int32{{}}, fail: []int32{0}, outLen: []int32{0}, depth: []int32{0}}
	for _, p := range patterns {
		r.insert(p)
	}
	r.build()
	for c := range r.root {
		r.root[c] = r.next[0][byte(c)] // 0 when absent: stay at root
	}
	return r
}

// Lines returns the lines of a multi-line value that are redacted on their own: trimmed of
// whitespace (including \r of CRLF), at least MinLineLen bytes. A single-line value has none.
func Lines(v string) []string {
	if !strings.ContainsAny(v, "\r\n") {
		return nil
	}
	var out []string
	for _, l := range strings.FieldsFunc(v, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if l = strings.TrimSpace(l); len(l) >= MinLineLen {
			out = append(out, l)
		}
	}
	return out
}

func variants(v string) []string {
	b := []byte(v)
	return []string{
		v,
		base64.StdEncoding.EncodeToString(b),
		base64.URLEncoding.EncodeToString(b),
		base64.RawStdEncoding.EncodeToString(b),
		base64.RawURLEncoding.EncodeToString(b),
		url.QueryEscape(v),
		url.PathEscape(v),
	}
}

func (r *Redactor) insert(p string) {
	if len(r.depth) == 0 {
		r.depth = []int32{0}
	}
	s := int32(0)
	for i := 0; i < len(p); i++ {
		c := p[i]
		n, ok := r.next[s][c]
		if !ok {
			n = int32(len(r.next))
			r.next = append(r.next, map[byte]int32{})
			r.fail = append(r.fail, 0)
			r.outLen = append(r.outLen, 0)
			r.depth = append(r.depth, r.depth[s]+1)
			r.next[s][c] = n
		}
		s = n
	}
	if int32(len(p)) > r.outLen[s] {
		r.outLen[s] = int32(len(p))
	}
	if len(p) > r.maxLen {
		r.maxLen = len(p)
	}
}

func (r *Redactor) build() {
	queue := make([]int32, 0, len(r.next))
	for _, n := range r.next[0] {
		r.fail[n] = 0
		queue = append(queue, n)
	}
	for len(queue) > 0 {
		s := queue[0]
		queue = queue[1:]
		for c, n := range r.next[s] {
			f := r.fail[s]
			for {
				if t, ok := r.next[f][c]; ok && t != n {
					r.fail[n] = t
					break
				}
				if f == 0 {
					r.fail[n] = 0
					break
				}
				f = r.fail[f]
			}
			if r.outLen[r.fail[n]] > r.outLen[n] {
				r.outLen[n] = r.outLen[r.fail[n]]
			}
			queue = append(queue, n)
		}
	}
}

// Empty reports whether the Redactor has no patterns.
func (r *Redactor) Empty() bool { return r == nil || r.maxLen == 0 }

// MaxLen is the length of the longest pattern.
func (r *Redactor) MaxLen() int {
	if r == nil {
		return 0
	}
	return r.maxLen
}

type span struct{ start, end int }

// spans returns the merged, sorted byte ranges of b covered by matches.
func (r *Redactor) spans(b []byte) []span {
	out, _ := r.scan(b)
	return out
}

// scan is spans plus the automaton state after the last byte, whose depth is the length of the
// longest suffix of b that could still grow into a match.
func (r *Redactor) scan(b []byte) ([]span, int32) {
	if r.Empty() {
		return nil, 0
	}
	var out []span
	s := int32(0)
	for i := 0; i < len(b); i++ {
		c := b[i]
		if s == 0 {
			s = r.root[c]
			if s == 0 {
				continue
			}
		} else {
			r.step(&s, c)
		}
		if l := int(r.outLen[s]); l > 0 {
			sp := span{i + 1 - l, i + 1}
			if k := len(out) - 1; k >= 0 && sp.start <= out[k].end {
				if sp.start < out[k].start {
					out[k].start = sp.start
				}
				out[k].end = sp.end
				// a longer match can swallow earlier spans
				for k > 0 && out[k].start <= out[k-1].end {
					if out[k-1].start < out[k].start {
						out[k].start = out[k-1].start
					}
					out[k-1] = out[k]
					out = out[:k]
					k--
				}
			} else {
				out = append(out, sp)
			}
		}
	}
	return out, s
}

func (r *Redactor) step(s *int32, c byte) {
	for {
		if n, ok := r.next[*s][c]; ok {
			*s = n
			return
		}
		if *s == 0 {
			return
		}
		*s = r.fail[*s]
		if *s == 0 {
			*s = r.root[c]
			return
		}
	}
}

// Redact returns b with every match replaced by Mask. It returns b itself when nothing matched.
func (r *Redactor) Redact(b []byte) []byte {
	sp := r.spans(b)
	if len(sp) == 0 {
		return b
	}
	return apply(b, sp)
}

// String is Redact for strings.
func (r *Redactor) String(s string) string {
	return string(r.Redact([]byte(s)))
}

func apply(b []byte, sp []span) []byte {
	out := make([]byte, 0, len(b))
	prev := 0
	for _, s := range sp {
		out = append(out, b[prev:s.start]...)
		out = append(out, Mask...)
		prev = s.end
	}
	return append(out, b[prev:]...)
}
