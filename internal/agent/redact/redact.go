// Package redact removes secret values from log output before it leaves the agent.
//
// For every secret value the Redactor also matches its standard, URL-safe and unpadded base64
// encodings and its URL query- and path-escaped forms. Values shorter than MinLen bytes are
// ignored: short values ("1", "true", "dev") occur everywhere in normal output and redacting them
// would make logs unreadable without protecting anything meaningful.
//
// Matching uses an Aho–Corasick automaton compiled into a flat alphabet-compressed DFA with
// pre-multiplied row offsets and an inline output bit, so every non-matching input byte is a
// single array load and a sign-bit test with zero multiplies, failure loops, or map probes.
// Every byte covered by any match is replaced, overlapping matches are merged, and each merged
// run becomes a single "***".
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
	"bytes"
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

// tokFlag is set in outLen[s] when state s has whole-token-only matches in tok[s].
const tokFlag = int32(1 << 30)

// longFlag is set in outLen[s] when state s triggers tail verification for patterns longer than
// prefixDFALen in long[s].
const longFlag = int32(1 << 29)

// prefixDFALen is the prefix length compiled into the flat DFA when long multi-line/PEM/JSON
// secrets would otherwise push the full trie past maxDFACells. Matching a prefix triggers an
// exact tail check, keeping the flat DFA small and L1-cache-friendly with bit-identical output.
const prefixDFALen = 32

// Inline output bits stored in pre-multiplied DFA entries so non-matching bytes never load outLen.
const (
	dfa16OutBit = uint16(1 << 15)
	dfa32OutBit = uint32(1 << 31)
)

// maxDFACells caps the flat DFA table (2M cells = 8 MiB for uint32).
// Pathologically huge secret sets fall back to failure-link transitions without OOMing.
var maxDFACells int64 = 2 << 20

// Mask replaces every redacted run.
var Mask = []byte("***")

const maskStr = "***"

type longPattern struct {
	pat   string
	token bool
}

// Redactor is immutable after New and safe for concurrent use. A nil *Redactor redacts nothing.
type Redactor struct {
	// Alphabet-compressed flat DFA: entries hold (nextState * stride) | outBit.
	alpha  [256]uint8
	stride uint32
	dfa16  []uint16 // used when numStates*stride <= 32767
	dfa32  []uint32 // used when numStates*stride <= maxDFACells

	// Fallback failure-link automaton (populated only when flat DFA would exceed maxDFACells).
	// The states are numbered breadth first, so the children of s are the states
	// kids[s]..kids[s+1]-1 and label holds the byte that leads to each. A value of tens of KiB
	// makes hundreds of thousands of states, so a state must stay a few bytes, not a map.
	kids  []int32
	label []byte
	fail  []int32
	root  [256]int32

	outLen []int32         // longest substring match length ending at state (with tokFlag/longFlag)
	tok    [][]int32       // dense slice indexed by state; nil when no token-only patterns exist
	long   [][]longPattern // dense slice indexed by state; nil unless prefix-DFA mode is active
	depth  []int32         // length of the prefix this state stands for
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
	return compilePatterns(seen)
}

// newRawRedactor builds a Redactor for the exact given patterns without encoded variants (tests).
func newRawRedactor(patterns []string) *Redactor {
	seen := make(map[string]bool, len(patterns))
	for _, p := range patterns {
		if len(p) > 0 {
			seen[p] = false
		}
	}
	return compilePatterns(seen)
}

// estimateTrieSize computes exact trie state count, alphabet stride, and max pattern length
// over already-sorted non-empty patterns without allocating the trie.
func estimateTrieSize(patterns []string) (numStates, stride, maxLen int) {
	numStates = 1
	var used [256]bool
	prev := ""
	for _, p := range patterns {
		if len(p) > maxLen {
			maxLen = len(p)
		}
		n := 0
		for n < len(p) && n < len(prev) && p[n] == prev[n] {
			n++
		}
		numStates += len(p) - n
		for i := n; i < len(p); i++ {
			used[p[i]] = true
		}
		prev = p
	}
	usedCount := 0
	for _, u := range used {
		if u {
			usedCount++
		}
	}
	if usedCount == 256 {
		stride = 256
	} else {
		stride = usedCount + 1
	}
	return numStates, stride, maxLen
}

func compilePatterns(seen map[string]bool) *Redactor {
	if len(seen) == 0 {
		return &Redactor{outLen: []int32{0}, depth: []int32{0}}
	}
	patterns := make([]string, 0, len(seen))
	for p := range seen {
		if len(p) > 0 {
			patterns = append(patterns, p)
		}
	}
	if len(patterns) == 0 {
		return &Redactor{outLen: []int32{0}, depth: []int32{0}}
	}
	sort.Strings(patterns) // deterministic automaton

	numStates, estStride, fullMaxLen := estimateTrieSize(patterns)
	if int64(numStates)*int64(estStride) > maxDFACells && fullMaxLen > prefixDFALen {
		if pr := compilePrefixDFA(patterns, seen, fullMaxLen); pr != nil {
			return pr
		}
	}
	return compileTrie(patterns, seen, nil, fullMaxLen)
}

// compilePrefixDFA compiles patterns longer than prefixDFALen into a flat DFA keyed by their
// prefixDFALen-byte prefixes plus exact tail verification. Returns nil if even the prefix DFA
// would exceed maxDFACells (letting compilePatterns fall back to the failure-link automaton).
func compilePrefixDFA(patterns []string, seen map[string]bool, fullMaxLen int) *Redactor {
	// Map every pattern <= prefixDFALen directly; map patterns > prefixDFALen to their prefix.
	prefSet := make(map[string]struct{}, len(patterns))
	shortSeen := make(map[string]bool, len(patterns))
	longByPrefix := map[string][]longPattern{}
	for _, p := range patterns {
		tok := seen[p]
		if len(p) <= prefixDFALen {
			prefSet[p] = struct{}{}
			shortSeen[p] = tok
		} else {
			pref := p[:prefixDFALen]
			prefSet[pref] = struct{}{}
			longByPrefix[pref] = append(longByPrefix[pref], longPattern{pat: p, token: tok})
		}
	}
	prefPatterns := make([]string, 0, len(prefSet))
	for p := range prefSet {
		prefPatterns = append(prefPatterns, p)
	}
	sort.Strings(prefPatterns)
	pStates, pStride, _ := estimateTrieSize(prefPatterns)
	if int64(pStates)*int64(pStride) > maxDFACells {
		return nil
	}
	return compileTrie(prefPatterns, shortSeen, longByPrefix, fullMaxLen)
}

func compileTrie(patterns []string, seen map[string]bool, longByPrefix map[string][]longPattern, fullMaxLen int) *Redactor {
	// Build the trie level by level from the sorted patterns. under[s] is the range of
	// patterns that pass through state s.
	numStates := 1
	prev := ""
	for _, p := range patterns {
		n := 0
		for n < len(p) && n < len(prev) && p[n] == prev[n] {
			n++
		}
		numStates += len(p) - n
		prev = p
	}
	kids := make([]int32, numStates+1)
	label := make([]byte, numStates)
	outLen := make([]int32, numStates)
	depth := make([]int32, numStates)
	under := make([]struct{ lo, hi int32 }, numStates)
	under[0].hi = int32(len(patterns))
	var tokMap map[int32][]int32
	var longMap map[int32][]longPattern
	var used [256]bool

	states := int32(1)
	for s := range int32(numStates) {
		kids[s] = states
		lo, hi, d := under[s].lo, under[s].hi, int(depth[s])
		// The one pattern that ends here sorts before those that go on.
		if lo < hi && len(patterns[lo]) == d {
			pat := patterns[lo]
			if tok, ok := seen[pat]; ok {
				if tok {
					if tokMap == nil {
						tokMap = map[int32][]int32{}
					}
					tokMap[s] = append(tokMap[s], int32(d))
				} else {
					outLen[s] = int32(d)
				}
			}
			if lp := longByPrefix[pat]; len(lp) > 0 {
				if longMap == nil {
					longMap = map[int32][]longPattern{}
				}
				longMap[s] = append(longMap[s], lp...)
			}
			lo++
		}
		for lo < hi {
			c := patterns[lo][d]
			used[c] = true
			end := lo + 1
			for end < hi && patterns[end][d] == c {
				end++
			}
			label[states], depth[states] = c, int32(d+1)
			under[states].lo, under[states].hi = lo, end
			states++
			lo = end
		}
	}
	kids[numStates] = states

	fail := make([]int32, numStates)
	r := &Redactor{
		outLen: outLen,
		depth:  depth,
		maxLen: fullMaxLen,
	}

	// Build byte -> equivalence class map. All bytes absent from every pattern share class 0.
	usedCount := 0
	for _, u := range used {
		if u {
			usedCount++
		}
	}
	if usedCount == 256 {
		for i := range 256 {
			r.alpha[i] = uint8(i)
		}
		r.stride = 256
	} else {
		cls := uint32(1)
		for i := range 256 {
			if used[i] {
				r.alpha[i] = uint8(cls)
				cls++
			}
		}
		r.stride = cls
	}

	stride := int(r.stride)
	cells := int64(numStates) * int64(stride)

	// inherit gives state n what its failure state fn also matches.
	inherit := func(n, fn int32) {
		fail[n] = fn
		if outLen[fn] > outLen[n] {
			outLen[n] = outLen[fn]
		}
		if t := tokMap[fn]; len(t) > 0 {
			tokMap[n] = append(tokMap[n], t...)
		}
		if lp := longMap[fn]; len(lp) > 0 {
			if longMap == nil {
				longMap = map[int32][]longPattern{}
			}
			longMap[n] = append(longMap[n], lp...)
		}
	}

	if cells <= maxDFACells {
		// Build flat state-ID DFA first, propagating fail links and outputs in BFS order.
		raw := make([]int32, numStates*stride)
		for n := kids[0]; n < kids[1]; n++ {
			raw[int(r.alpha[label[n]])] = n
		}
		for s := 1; s < numStates; s++ {
			sOff := s * stride
			fOff := int(fail[s]) * stride
			copy(raw[sOff:sOff+stride], raw[fOff:fOff+stride])
			for n := kids[s]; n < kids[s+1]; n++ {
				cls := int(r.alpha[label[n]])
				inherit(n, raw[fOff+cls])
				raw[sOff+cls] = n
			}
		}
		if len(tokMap) > 0 {
			r.tok = make([][]int32, numStates)
			for st, lens := range tokMap {
				r.tok[st] = lens
				outLen[st] |= tokFlag
			}
		}
		if len(longMap) > 0 {
			r.long = make([][]longPattern, numStates)
			for st, pats := range longMap {
				r.long[st] = pats
				outLen[st] |= longFlag
			}
		}
		// Pre-multiply state IDs by stride and fold the output presence flag into the sign bit.
		if cells <= 0x7fff {
			dfa16 := make([]uint16, len(raw))
			for i, st := range raw {
				v := uint16(int(st) * stride)
				if outLen[st] != 0 {
					v |= dfa16OutBit
				}
				dfa16[i] = v
			}
			r.dfa16 = dfa16
		} else {
			dfa32 := make([]uint32, len(raw))
			for i, st := range raw {
				v := uint32(int(st) * stride)
				if outLen[st] != 0 {
					v |= dfa32OutBit
				}
				dfa32[i] = v
			}
			r.dfa32 = dfa32
		}
		return r
	}

	// Fallback failure-link automaton for huge secret counts exceeding maxDFACells.
	r.kids, r.label, r.fail = kids, label, fail
	for n := kids[0]; n < kids[1]; n++ {
		r.root[label[n]] = n
	}
	for s := 1; s < numStates; s++ {
		for n := kids[s]; n < kids[s+1]; n++ {
			f := fail[s]
			r.step(&f, label[n])
			inherit(n, f)
		}
	}
	if len(tokMap) > 0 {
		r.tok = make([][]int32, numStates)
		for st, lens := range tokMap {
			r.tok[st] = lens
			outLen[st] |= tokFlag
		}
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

// scan is spans plus the length of the longest suffix of b that could still grow into a match
// (for Stream lookback).
//
// prev is the byte that precedes b (already emitted by a Stream), or -1: whole-token matches
// need it to tell a token from the end of a longer word.
func (r *Redactor) scan(b []byte, prev int) ([]span, int) {
	if r.Empty() || len(b) == 0 {
		return nil, 0
	}
	var out []span
	pending := 0
	if dfa := r.dfa32; dfa != nil {
		alpha := &r.alpha
		var row uint32
		for i := 0; i < len(b); i++ {
			row = dfa[row+uint32(alpha[b[i]])]
			if int32(row) < 0 {
				row &^= dfa32OutBit
				st := int32(row / r.stride)
				out, pending = r.recordMatchBytes(out, b, i, st, r.outLen[st], prev, pending)
			}
		}
		st := int32(row / r.stride)
		return out, max(int(r.depth[st]), pending)
	}
	if dfa := r.dfa16; dfa != nil {
		alpha := &r.alpha
		var row uint16
		for i := 0; i < len(b); i++ {
			row = dfa[uint32(row)+uint32(alpha[b[i]])]
			if int16(row) < 0 {
				row &^= dfa16OutBit
				st := int32(uint32(row) / r.stride)
				out, pending = r.recordMatchBytes(out, b, i, st, r.outLen[st], prev, pending)
			}
		}
		st := int32(uint32(row) / r.stride)
		return out, max(int(r.depth[st]), pending)
	}
	outLen := r.outLen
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
		if o := outLen[s]; o != 0 {
			out, pending = r.recordMatchBytes(out, b, i, s, o, prev, pending)
		}
	}
	return out, max(int(r.depth[s]), pending)
}

func (r *Redactor) scanString(b string, prev int) ([]span, int) {
	if r.Empty() || len(b) == 0 {
		return nil, 0
	}
	var out []span
	pending := 0
	if dfa := r.dfa32; dfa != nil {
		alpha := &r.alpha
		var row uint32
		for i := 0; i < len(b); i++ {
			row = dfa[row+uint32(alpha[b[i]])]
			if int32(row) < 0 {
				row &^= dfa32OutBit
				st := int32(row / r.stride)
				out, pending = r.recordMatchString(out, b, i, st, r.outLen[st], prev, pending)
			}
		}
		st := int32(row / r.stride)
		return out, max(int(r.depth[st]), pending)
	}
	if dfa := r.dfa16; dfa != nil {
		alpha := &r.alpha
		var row uint16
		for i := 0; i < len(b); i++ {
			row = dfa[uint32(row)+uint32(alpha[b[i]])]
			if int16(row) < 0 {
				row &^= dfa16OutBit
				st := int32(uint32(row) / r.stride)
				out, pending = r.recordMatchString(out, b, i, st, r.outLen[st], prev, pending)
			}
		}
		st := int32(uint32(row) / r.stride)
		return out, max(int(r.depth[st]), pending)
	}
	outLen := r.outLen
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
		if o := outLen[s]; o != 0 {
			out, pending = r.recordMatchString(out, b, i, s, o, prev, pending)
		}
	}
	return out, max(int(r.depth[s]), pending)
}

func bytesEqualString(b []byte, s string) bool {
	return len(b) == len(s) && string(b) == s
}

func (r *Redactor) recordMatchBytes(out []span, b []byte, i int, s, o int32, prev, pending int) ([]span, int) {
	l := int(o &^ (tokFlag | longFlag))
	if o&tokFlag != 0 {
		for _, t := range r.tok[s] {
			if int(t) > l && i+1-int(t) >= 0 && tokenFitsBytes(b, i+1-int(t), i+1, prev) {
				l = int(t)
			}
		}
	}
	if l > 0 {
		out = mergeSpan(out, span{i + 1 - l, i + 1})
	}
	if o&longFlag != 0 {
		start := i + 1 - prefixDFALen
		for _, lp := range r.long[s] {
			end := start + len(lp.pat)
			if end <= len(b) {
				if n := len(out); n > 0 && out[n-1].start <= start && out[n-1].end >= end {
					continue
				}
				if bytesEqualString(b[start+prefixDFALen:end], lp.pat[prefixDFALen:]) {
					if !lp.token || tokenFitsBytes(b, start, end, prev) {
						out = mergeSpan(out, span{start, end})
					}
				}
			} else {
				avail := len(b) - (start + prefixDFALen)
				if avail == 0 || bytesEqualString(b[start+prefixDFALen:], lp.pat[prefixDFALen:prefixDFALen+avail]) {
					if d := len(b) - start; d > pending {
						pending = d
					}
				}
			}
		}
	}
	return out, pending
}

func (r *Redactor) recordMatchString(out []span, b string, i int, s, o int32, prev, pending int) ([]span, int) {
	l := int(o &^ (tokFlag | longFlag))
	if o&tokFlag != 0 {
		for _, t := range r.tok[s] {
			if int(t) > l && i+1-int(t) >= 0 && tokenFitsString(b, i+1-int(t), i+1, prev) {
				l = int(t)
			}
		}
	}
	if l > 0 {
		out = mergeSpan(out, span{i + 1 - l, i + 1})
	}
	if o&longFlag != 0 {
		start := i + 1 - prefixDFALen
		for _, lp := range r.long[s] {
			end := start + len(lp.pat)
			if end <= len(b) {
				if n := len(out); n > 0 && out[n-1].start <= start && out[n-1].end >= end {
					continue
				}
				if b[start+prefixDFALen:end] == lp.pat[prefixDFALen:] {
					if !lp.token || tokenFitsString(b, start, end, prev) {
						out = mergeSpan(out, span{start, end})
					}
				}
			} else {
				avail := len(b) - (start + prefixDFALen)
				if avail == 0 || b[start+prefixDFALen:] == lp.pat[prefixDFALen:prefixDFALen+avail] {
					if d := len(b) - start; d > pending {
						pending = d
					}
				}
			}
		}
	}
	return out, pending
}

func mergeSpan(out []span, sp span) []span {
	if k := len(out) - 1; k >= 0 && sp.start <= out[k].end {
		if sp.start < out[k].start {
			out[k].start = sp.start
		}
		if sp.end > out[k].end {
			out[k].end = sp.end
		}
		// a longer match can swallow earlier spans
		for k > 0 && out[k].start <= out[k-1].end {
			if out[k-1].start < out[k].start {
				out[k].start = out[k-1].start
			}
			if out[k-1].end > out[k].end {
				out[k].end = out[k-1].end
			}
			out[k-1] = out[k]
			out = out[:k]
			k--
		}
		return out
	}
	return append(out, sp)
}

// tokenFitsBytes reports whether b[start:end] is not embedded in a longer run of word bytes. The
// edge of b counts as a boundary, so a buffer that cuts a run only over-redacts.
func tokenFitsBytes(b []byte, start, end, prev int) bool {
	before, after := prev, -1
	if start > 0 {
		before = int(b[start-1])
	}
	if end < len(b) {
		after = int(b[end])
	}
	return core.LogTokenFits(b[start], b[end-1], before, after)
}

func tokenFitsString(b string, start, end, prev int) bool {
	before, after := prev, -1
	if start > 0 {
		before = int(b[start-1])
	}
	if end < len(b) {
		after = int(b[end])
	}
	return core.LogTokenFits(b[start], b[end-1], before, after)
}

// step advances the fallback automaton's state *s by c.
func (r *Redactor) step(s *int32, c byte) {
	for *s != 0 {
		lo, hi := r.kids[*s], r.kids[*s+1]
		if i := bytes.IndexByte(r.label[lo:hi], c); i >= 0 {
			*s = lo + int32(i)
			return
		}
		*s = r.fail[*s]
	}
	*s = r.root[c]
}

// Redact returns b with every match replaced by Mask. It returns b itself when nothing matched.
func (r *Redactor) Redact(b []byte) []byte {
	sp := r.spans(b)
	if len(sp) == 0 {
		return b
	}
	return apply(b, sp)
}

// String is Redact for strings. It returns s directly with zero allocations when nothing matches.
func (r *Redactor) String(s string) string {
	if r.Empty() || len(s) == 0 {
		return s
	}
	sp, _ := r.scanString(s, -1)
	if len(sp) == 0 {
		return s
	}
	return applyString(s, sp)
}

func apply(b []byte, sp []span) []byte {
	finalLen := len(b)
	for _, s := range sp {
		finalLen += len(Mask) - (s.end - s.start)
	}
	out := make([]byte, 0, finalLen)
	prev := 0
	for _, s := range sp {
		out = append(out, b[prev:s.start]...)
		out = append(out, Mask...)
		prev = s.end
	}
	return append(out, b[prev:]...)
}

func applyString(b string, sp []span) string {
	finalLen := len(b)
	for _, s := range sp {
		finalLen += len(maskStr) - (s.end - s.start)
	}
	var out strings.Builder
	out.Grow(finalLen)
	prev := 0
	for _, s := range sp {
		out.WriteString(b[prev:s.start])
		out.WriteString(maskStr)
		prev = s.end
	}
	out.WriteString(b[prev:])
	return out.String()
}
