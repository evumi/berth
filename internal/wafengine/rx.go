package wafengine

import (
	"regexp"
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/corazawaf/coraza/v3/experimental/plugins"
	"github.com/corazawaf/coraza/v3/experimental/plugins/plugintypes"
	"rsc.io/binaryregexp"
)

// The @rx operator. Most of what an inspection costs is regular expressions that do not match:
// CRS runs more than a hundred over every argument, and Go's engine follows all threads of a
// pattern through every byte. rx first asks an automaton that reads each byte once whether the
// pattern matches at all, and runs Go's engine only when it does, for the captures and as the last
// word. The automaton decides the very same language (TestRxAgreesWithRegexp, FuzzRx), unlike
// Coraza's SecRxPreFilter, which looks for words and skips patterns that do match.
func init() {
	plugins.RegisterOperator("rx", newRx)
}

type rx struct {
	re  *regexp.Regexp
	dfa *dfa
}

func newRx(o plugintypes.OperatorOptions) (plugintypes.Operator, error) {
	memo := func(key string, f func() (any, error)) (any, error) {
		if o.Memoizer == nil {
			return f()
		}
		return o.Memoizer.Do(key, f)
	}
	// As Coraza compiles it.
	pattern := "(?sm)" + o.Arguments
	if matchesBytes(pattern) {
		re, err := memo("berth-brx:"+o.Arguments, func() (any, error) { return binaryregexp.Compile(o.Arguments) })
		if err != nil {
			return nil, err
		}
		return binaryRx{re.(*binaryregexp.Regexp)}, nil
	}
	v, err := memo("berth-rx:"+pattern, func() (any, error) {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, err
		}
		return &rx{re: re, dfa: newDFA(pattern)}, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*rx), nil
}

func (o *rx) Evaluate(tx plugintypes.TransactionState, value string) bool {
	if o.dfa != nil && !o.dfa.mayMatch(value) {
		return false
	}
	if !tx.Capturing() {
		return o.re.MatchString(value)
	}
	m := o.re.FindStringSubmatchIndex(value)
	if m == nil {
		return false
	}
	for i := 0; i < len(m)/2 && i < 9; i++ {
		if m[2*i] >= 0 {
			tx.CaptureField(i, value[m[2*i]:m[2*i+1]])
		} else {
			tx.CaptureField(i, "")
		}
	}
	return true
}

// binaryRx is for patterns with bytes that are no UTF-8.
type binaryRx struct{ re *binaryregexp.Regexp }

func (o binaryRx) Evaluate(tx plugintypes.TransactionState, value string) bool {
	if !tx.Capturing() {
		return o.re.MatchString(value)
	}
	m := o.re.FindStringSubmatch(value)
	for i := 0; i < len(m) && i < 9; i++ {
		tx.CaptureField(i, m[i])
	}
	return len(m) > 0
}

// matchesBytes is Coraza's test for a pattern whose \x escapes are no UTF-8.
func matchesBytes(expr string) bool {
	decoded := make([]byte, 0, len(expr))
	for i := 0; i < len(expr); i++ {
		if expr[i] != '\\' {
			decoded = append(decoded, expr[i])
			continue
		}
		if i+3 >= len(expr) {
			decoded = append(decoded, expr[i:]...)
			break
		}
		if expr[i+1] != 'x' {
			decoded = append(decoded, expr[i])
			continue
		}
		sub, advance := expr[i:], 3
		if len(sub) >= 6 && sub[2] == '{' {
			if end := strings.IndexByte(sub, '}'); end != -1 {
				sub, advance = `\x`+sub[3:end], end
			}
		}
		v, mb, _, err := strconv.UnquoteChar(sub, 0)
		if err != nil || mb {
			decoded = append(decoded, expr[i])
			continue
		}
		decoded = append(decoded, byte(v))
		i += advance
	}
	return !utf8.Valid(decoded)
}

// dfa says whether a pattern matches somewhere in a text. Its states are made when a text first
// needs them and kept, up to dfaBytes a pattern; then it starts over.
type dfa struct {
	prog   *syntax.Prog
	ascii  [utf8.RuneSelf]uint8
	bounds []rune  // from where on a rune is of classes[i]
	class  []uint8 // of the runes from bounds[i] to the next
	reps   []rune  // one rune of each class; the last class is the end of the text
	ctx    bool    // the pattern has ^, $ or \b: a state remembers what was before it
	cache  atomic.Pointer[dfaCache]
}

const (
	dfaBytes    = 128 << 10
	dfaRestarts = 2 // within one text; then Go's engine reads it
)

type dfaCache struct {
	mu     sync.Mutex
	states map[string]*dfaState
	bytes  int
	start  *dfaState
}

// dfaState is a set of places in the program, closed over everything but the empty-width tests:
// those need the next rune.
type dfaState struct {
	next  []atomic.Pointer[dfaState]
	insts []uint32
	prev  rune
}

// dfaMatched is the state after a match.
var dfaMatched = &dfaState{}

// newDFA returns nil for a pattern it does not handle.
func newDFA(pattern string) *dfa {
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return nil
	}
	prog, err := syntax.Compile(re.Simplify())
	if err != nil || len(prog.Inst) > 20_000 {
		return nil
	}
	d := &dfa{prog: prog}
	if !d.classify() {
		return nil
	}
	d.cache.Store(d.newCache())
	return d
}

// classify groups the runes no part of the pattern tells apart.
func (d *dfa) classify() bool {
	bounds := []rune{0}
	add := func(lo, hi rune) { bounds = append(bounds, lo, hi+1) }
	var runes []*syntax.Inst
	for i := range d.prog.Inst {
		in := &d.prog.Inst[i]
		switch in.Op {
		case syntax.InstEmptyWidth:
			d.ctx = true
			continue
		case syntax.InstRuneAny:
			continue
		case syntax.InstRuneAnyNotNL:
			add('\n', '\n')
		case syntax.InstRune, syntax.InstRune1:
			if len(in.Rune) == 1 {
				r := in.Rune[0]
				add(r, r)
				if syntax.Flags(in.Arg)&syntax.FoldCase != 0 {
					for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
						add(f, f)
					}
				}
			}
			for j := 0; j+1 < len(in.Rune); j += 2 {
				add(in.Rune[j], in.Rune[j+1])
			}
		default:
			continue
		}
		runes = append(runes, in)
	}
	if d.ctx {
		add('\n', '\n')
		add('0', '9')
		add('A', 'Z')
		add('_', '_')
		add('a', 'z')
	}
	slices.Sort(bounds)
	d.bounds = slices.Compact(bounds)
	seen := map[string]uint8{}
	sig := make([]byte, (len(runes)+7)/8+1)
	for _, r := range d.bounds {
		clear(sig)
		for i, in := range runes {
			if in.MatchRune(r) {
				sig[i/8] |= 1 << (i % 8)
			}
		}
		if d.ctx {
			if syntax.IsWordChar(r) {
				sig[len(sig)-1] |= 1
			}
			if r == '\n' {
				sig[len(sig)-1] |= 2
			}
		}
		c, ok := seen[string(sig)]
		if !ok {
			if len(d.reps) >= 250 {
				return false
			}
			c = uint8(len(d.reps))
			seen[string(sig)] = c
			d.reps = append(d.reps, r)
		}
		d.class = append(d.class, c)
	}
	d.reps = append(d.reps, -1)
	for r := range rune(utf8.RuneSelf) {
		d.ascii[r] = d.classOf(r)
	}
	return true
}

func (d *dfa) classOf(r rune) uint8 {
	i, ok := slices.BinarySearch(d.bounds, r)
	if !ok {
		i--
	}
	return d.class[i]
}

// mayMatch is false when the pattern does not match, and true when it does or when the text was
// too much for the cache.
func (d *dfa) mayMatch(s string) bool {
	c := d.cache.Load()
	st := c.start
	restarts := 0
	for i := 0; i <= len(s); {
		var class uint8
		switch {
		case i == len(s):
			class = uint8(len(d.reps) - 1)
			i++
		case s[i] < utf8.RuneSelf:
			class = d.ascii[s[i]]
			i++
		default:
			r, n := utf8.DecodeRuneInString(s[i:])
			class = d.classOf(r)
			i += n
		}
		if st == dfaMatched {
			return true
		}
		next := st.next[class].Load()
		if next == nil {
			if next = d.step(c, st, class); next == nil {
				if restarts++; restarts > dfaRestarts {
					return true
				}
				fresh := d.newCache()
				d.cache.CompareAndSwap(c, fresh)
				c = fresh
				c.mu.Lock()
				st = d.state(c, st.insts, st.prev)
				c.mu.Unlock()
				if next = d.step(c, st, class); next == nil {
					return true
				}
			}
		}
		st = next
	}
	return st == dfaMatched
}

func (d *dfa) newCache() *dfaCache {
	c := &dfaCache{states: map[string]*dfaState{}}
	w := walkers.Get().(*walker)
	defer walkers.Put(w)
	w.reset(len(d.prog.Inst))
	if w.add(d.prog, uint32(d.prog.Start), 0, false) {
		c.start = dfaMatched
		return c
	}
	c.start = d.state(c, w.insts, -1)
	return c
}

// state is the state of a set of places. The caller holds c.mu, or nobody else knows c.
func (d *dfa) state(c *dfaCache, insts []uint32, prev rune) *dfaState {
	insts = slices.Clone(insts)
	slices.Sort(insts)
	if !d.ctx {
		prev = 0
	}
	key := make([]byte, 0, 4*len(insts)+4)
	for _, x := range append(insts, uint32(prev)) {
		key = append(key, byte(x), byte(x>>8), byte(x>>16), byte(x>>24))
	}
	st := c.states[string(key)]
	if st == nil {
		st = &dfaState{next: make([]atomic.Pointer[dfaState], len(d.reps)), insts: insts, prev: prev}
		c.states[string(key)] = st
		c.bytes += 8*len(d.reps) + 8*len(insts) + 160
	}
	return st
}

// step makes the state after st and a rune of the class. Nil: the cache is full.
func (d *dfa) step(c *dfaCache, st *dfaState, class uint8) *dfaState {
	c.mu.Lock()
	defer c.mu.Unlock()
	if next := st.next[class].Load(); next != nil {
		return next
	}
	if c.bytes > dfaBytes {
		return nil
	}
	r := d.reps[class]
	now, then := walkers.Get().(*walker), walkers.Get().(*walker)
	defer walkers.Put(now)
	defer walkers.Put(then)
	now.reset(len(d.prog.Inst))
	then.reset(len(d.prog.Inst))
	var next *dfaState
	insts := st.insts
	if d.ctx {
		flags := syntax.EmptyOpContext(st.prev, r)
		for _, pc := range st.insts {
			if now.add(d.prog, pc, flags, true) {
				next = dfaMatched
			}
		}
		insts = now.insts
	}
	if next == nil {
		if r >= 0 {
			for _, pc := range insts {
				in := &d.prog.Inst[pc]
				if in.Op != syntax.InstEmptyWidth && in.MatchRune(r) && then.add(d.prog, in.Out, 0, false) {
					next = dfaMatched
				}
			}
			then.add(d.prog, uint32(d.prog.Start), 0, false) // a match may begin anywhere
		}
		if next == nil {
			next = d.state(c, then.insts, r)
		}
	}
	st.next[class].Store(next)
	return next
}

var walkers = sync.Pool{New: func() any { return new(walker) }}

// walker collects the places reachable without reading a rune.
type walker struct {
	seen  []uint32
	gen   uint32
	insts []uint32
	stack []uint32
}

func (w *walker) reset(n int) {
	if len(w.seen) < n {
		w.seen, w.gen = make([]uint32, n), 0
	}
	if w.gen++; w.gen == 0 {
		clear(w.seen)
		w.gen = 1
	}
	w.insts, w.stack = w.insts[:0], w.stack[:0]
}

// add reports whether pc leads to a match. test passes the empty-width tests flags satisfies and
// drops the others; without it they are kept, to be tested when the next rune is known.
func (w *walker) add(p *syntax.Prog, pc uint32, flags syntax.EmptyOp, test bool) bool {
	w.stack = append(w.stack, pc)
	matched := false
	for len(w.stack) > 0 {
		pc := w.stack[len(w.stack)-1]
		w.stack = w.stack[:len(w.stack)-1]
		if w.seen[pc] == w.gen {
			continue
		}
		w.seen[pc] = w.gen
		in := &p.Inst[pc]
		switch in.Op {
		case syntax.InstAlt, syntax.InstAltMatch:
			w.stack = append(w.stack, in.Out, in.Arg)
		case syntax.InstCapture, syntax.InstNop:
			w.stack = append(w.stack, in.Out)
		case syntax.InstEmptyWidth:
			if !test {
				w.insts = append(w.insts, pc)
			} else if syntax.EmptyOp(in.Arg)&^flags == 0 {
				w.stack = append(w.stack, in.Out)
			}
		case syntax.InstMatch:
			matched = true
		case syntax.InstFail:
		default:
			w.insts = append(w.insts, pc)
		}
	}
	return matched
}
