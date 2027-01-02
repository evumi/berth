package wafengine

import (
	"io/fs"
	"math/rand"
	"regexp"
	"regexp/syntax"
	"strings"
	"sync"
	"testing"
	"unicode"

	coreruleset "github.com/corazawaf/coraza-coreruleset/v4"
)

// crsPatterns are the patterns of every @rx rule in the core rule set.
func crsPatterns(t testing.TB) []string {
	t.Helper()
	op := regexp.MustCompile(`"!?@rx ((?:[^"\\]|\\.)*)"`)
	seen := map[string]bool{}
	var out []string
	err := fs.WalkDir(coreruleset.FS, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".conf") {
			return err
		}
		b, err := fs.ReadFile(coreruleset.FS, p)
		for _, m := range op.FindAllStringSubmatch(string(b), -1) {
			if x := "(?sm)" + strings.ReplaceAll(m[1], `\"`, `"`); !seen[x] && !strings.Contains(x, "%{") && !matchesBytes(x) {
				seen[x] = true
				out = append(out, x)
			}
		}
		return err
	})
	if err != nil || len(out) < 150 {
		t.Fatalf("%d patterns, %v", len(out), err)
	}
	return out
}

// sample writes a text the pattern matches, or nearly: it walks the syntax tree with random choices.
func sample(r *rand.Rand, re *syntax.Regexp, b *strings.Builder) {
	if b.Len() > 400 {
		return
	}
	switch re.Op {
	case syntax.OpLiteral:
		for _, c := range re.Rune {
			if re.Flags&syntax.FoldCase != 0 && r.Intn(2) == 0 {
				c = unicode.SimpleFold(c)
			}
			b.WriteRune(c)
		}
	case syntax.OpCharClass:
		if n := len(re.Rune) / 2; n > 0 {
			i := r.Intn(n)
			lo, hi := re.Rune[2*i], re.Rune[2*i+1]
			if hi > lo+300 {
				hi = lo + 300
			}
			b.WriteRune(lo + rune(r.Intn(int(hi-lo)+1)))
		}
	case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		b.WriteByte("a1 _-'\"<\n\xff"[r.Intn(10)])
	case syntax.OpCapture, syntax.OpConcat:
		for _, s := range re.Sub {
			sample(r, s, b)
		}
	case syntax.OpAlternate:
		sample(r, re.Sub[r.Intn(len(re.Sub))], b)
	case syntax.OpStar, syntax.OpPlus, syntax.OpQuest, syntax.OpRepeat:
		lo, n := 0, 2
		switch re.Op {
		case syntax.OpPlus:
			lo = 1
		case syntax.OpQuest:
			n = 1
		case syntax.OpRepeat:
			lo = re.Min
		}
		for range lo + r.Intn(n+1) {
			sample(r, re.Sub[0], b)
		}
	}
}

func agree(t testing.TB, pattern string, re *regexp.Regexp, d *dfa, s string) bool {
	t.Helper()
	want := re.MatchString(s)
	// Only a text that fills the cache may get a mere maybe; a short one does not.
	if got := d.mayMatch(s); got != want && (want || len(s) <= 200) {
		t.Fatalf("%q on %q: %v, regexp says %v", pattern, s, got, want)
	}
	return want
}

// The automaton must never say no to what Go's engine matches, over every pattern of the core rule
// set: texts made from the pattern itself, those with a byte changed, and texts of other patterns.
func TestRxAgreesWithRegexp(t *testing.T) {
	patterns := crsPatterns(t)
	r := rand.New(rand.NewSource(1))
	var others []string
	type compiled struct {
		src  string
		tree *syntax.Regexp
		re   *regexp.Regexp
		d    *dfa
	}
	var all []compiled
	for _, p := range patterns {
		tree, err := syntax.Parse(p, syntax.Perl)
		if err != nil {
			t.Fatal(err)
		}
		c := compiled{p, tree, regexp.MustCompile(p), newDFA(p)}
		if c.d == nil {
			t.Errorf("no automaton for %q", p)
			continue
		}
		all = append(all, c)
		var b strings.Builder
		sample(r, tree, &b)
		others = append(others, b.String())
	}
	matched, unmatched := 0, 0
	for _, c := range all {
		for range 60 {
			var b strings.Builder
			b.WriteString([]string{"", "x", " ", "\n", "a=", "é"}[r.Intn(6)])
			sample(r, c.tree, &b)
			b.WriteString([]string{"", "x", " ", "\n", ";b", "\xc3"}[r.Intn(6)])
			s := b.String()
			if agree(t, c.src, c.re, c.d, s) {
				matched++
			} else {
				unmatched++
			}
			if len(s) > 0 {
				m := []byte(s)
				m[r.Intn(len(m))] = byte(r.Intn(256))
				agree(t, c.src, c.re, c.d, string(m))
			}
		}
		for _, s := range others {
			agree(t, c.src, c.re, c.d, s)
		}
	}
	t.Logf("%d patterns, %d matching and %d other samples", len(all), matched, unmatched)
	if matched < unmatched {
		t.Error("the samples hardly match: this proves little")
	}
}

func FuzzRx(f *testing.F) {
	for _, p := range []string{`\bor\b`, `^a$`, `(?i)s(?:\d+elect|leep)`, `[^\x00-\x7f]{2}`, `\Aab\z`, `a\B.`, `(?:x|)$`, `(?i)k`} {
		f.Add(p, "a 1select or\nab")
	}
	f.Fuzz(func(t *testing.T, p, s string) {
		p = "(?sm)" + p
		re, err := regexp.Compile(p)
		if err != nil || len(p) > 200 || len(s) > 200 {
			return
		}
		if d := newDFA(p); d != nil {
			agree(t, p, re, d, s)
		}
	})
}

// A text that needs many states is read by Go's engine in the end, and the cache stays small.
func TestRxCacheIsBounded(t *testing.T) {
	p := `(?sm)(?:a|b)*a(?:a|b){14}c`
	re, d := regexp.MustCompile(p), newDFA(p)
	r := rand.New(rand.NewSource(2))
	var wg sync.WaitGroup
	for range 4 {
		seed := r.Int63()
		wg.Go(func() {
			r := rand.New(rand.NewSource(seed))
			for range 40 {
				b := make([]byte, 3000)
				for i := range b {
					b[i] = "ab"[r.Intn(2)]
				}
				if r.Intn(2) == 0 {
					b[len(b)-1] = 'c'
				}
				if re.MatchString(string(b)) && !d.mayMatch(string(b)) {
					t.Error("missed a match")
				}
			}
		})
	}
	wg.Wait()
	if c := d.cache.Load(); c.bytes > dfaBytes+4096 {
		t.Errorf("%d bytes", c.bytes)
	}
}
