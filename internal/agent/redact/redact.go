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
// A Redactor sees values, not names. Callers drop what PublicLogVariable calls public, and use
// NewSplit for the plain values of at most core.LogTokenMaxLen-1 bytes that core.SplitLogValues
// finds only under names without a secret marker: their plain form matches only as a whole
// token, not inside a longer run of [A-Za-z0-9_]. Everything else, and the encoded forms of
// every value, is matched as a plain substring.
//
// Known limits: lines of a multi-line value shorter than MinLineLen survive; base64 of a secret embedded at a non-multiple-of-3 offset inside a larger base64
// blob encodes differently and is not caught; percent-encoding with lower-case hex is not caught.
package redact

import (
	"encoding/base64"
	"net/url"
	"sort"
	"strings"

	"github.com/evumi/berth/internal/core"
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
	outLen []int32           // longest substring pattern ending at this state (including via fail links)
	tok    map[int32][]int32 // state -> lengths of whole-token-only patterns ending at this state (including via fail links)
	depth  []int32           // length of the prefix this state stands for
	root   [256]int32        // dense root transitions; most bytes of normal output stop here
	maxLen int
}

// New builds a Redactor for the given secret values and their encoded forms; every form is
// matched as a substring.
func New(values []string) *Redactor { return NewSplit(values, nil) }

// NewSplit is New with tokenOnly values (see the package comment) whose plain form matches
// whole tokens only. A value in both lists is strict.
func NewSplit(values, tokenOnly []string) *Redactor {
	return NewSplitMinLen(values, tokenOnly, MinLen)
}

// NewSplitMinLen is NewSplit with an explicit minimum pattern length (clamped to >= 1).
func NewSplitMinLen(values, tokenOnly []string, minLen int) *Redactor {
	if minLen < 1 {
		minLen = 1
	}
	seen := map[string]bool{} // pattern -> whole token only
	add := func(p string, token bool) {
		if old, ok := seen[p]; !ok || old && !token {
			seen[p] = token
		}
	}
	for _, v := range values {
		for _, p := range variants(v) {
			if len(p) >= minLen {
				add(p, false)
			}
		}
		for _, l := range Lines(v) {
			add(l, false)
		}
	}
	for _, v := range tokenOnly {
		if !core.LogTokenOnly(v) {
			for _, p := range variants(v) {
				if len(p) >= minLen {
					add(p, false)
				}
			}
			continue
		}
		for i, p := range variants(v) {
			if len(p) >= minLen && (i == 0 || p != v) { // an escape that equals v is v
				add(p, i == 0)
			}
		}
	}
	patterns := make([]string, 0, len(seen))
	for p := range seen {
		patterns = append(patterns, p)
	}
	sort.Strings(patterns) // deterministic automaton
	r := &Redactor{next: []map[byte]int32{{}}, fail: []int32{0}, outLen: []int32{0}, depth: []int32{0}}
	for _, p := range patterns {
		r.insertPattern(p, seen[p])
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

func (r *Redactor) insert(p string) { r.insertPattern(p, false) }

func (r *Redactor) insertPattern(p string, token bool) {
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
	if token {
		if r.tok == nil {
			r.tok = map[int32][]int32{}
		}
		r.tok[s] = append(r.tok[s], int32(len(p)))
	} else if int32(len(p)) > r.outLen[s] {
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
			if t := r.tok[r.fail[n]]; len(t) > 0 {
				r.tok[n] = append(r.tok[n], t...)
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
	out, _ := r.scan(b, -1)
	return out
}

// scan is spans plus the automaton state after the last byte, whose depth is the length of the
// longest suffix of b that could still grow into a match.
//
// prev is the byte that precedes b (already emitted by a Stream), or -1: whole-token matches
// need it to tell a token from the end of a longer word.
func (r *Redactor) scan(b []byte, prev int) ([]span, int32) {
	if r.Empty() {
		return nil, 0
	}
	var out []span
	s := int32(0)
	for i := range b {
		c := b[i]
		if s == 0 {
			s = r.root[c]
			if s == 0 {
				continue
			}
		} else {
			r.step(&s, c)
		}
		l := int(r.outLen[s])
		var toks []int32
		if r.tok != nil {
			toks = r.tok[s]
		}
		for _, t := range toks {
			if int(t) > l && i+1-int(t) >= 0 && r.tokenFits(b, i+1-int(t), i+1, prev) {
				l = int(t)
			}
		}
		if l > 0 {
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

// tokenFits reports whether b[start:end] is not embedded in a longer run of word bytes. The
// edge of b counts as a boundary, so a buffer that cuts a run only over-redacts.
func (r *Redactor) tokenFits(b []byte, start, end, prev int) bool {
	before, after := prev, -1
	if start > 0 {
		before = int(b[start-1])
	}
	if end < len(b) {
		after = int(b[end])
	}
	return core.LogTokenFits(b[start], b[end-1], before, after)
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
