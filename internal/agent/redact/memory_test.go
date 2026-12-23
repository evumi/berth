package redact

import (
	"math/rand/v2"
	"runtime"
	"strings"
	"testing"
)

func randomValue(rng *rand.Rand, alphabet string, n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[rng.IntN(len(alphabet))]
	}
	return string(b)
}

// A variable may hold 64 KiB, and every container and deployment builds a redactor over its
// values: the automaton must cost a small multiple of them, not kilobytes per byte.
func TestLargeValueMemory(t *testing.T) {
	v := randomValue(rand.New(rand.NewPCG(1, 2)), "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789+/=", 64<<10)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	r := New([]string{v})
	runtime.ReadMemStats(&after)
	if mib := (after.TotalAlloc - before.TotalAlloc) >> 20; mib > 32 {
		t.Fatalf("building a redactor for one 64 KiB value allocated %d MiB", mib)
	}
	if got := r.String("a " + v + " b"); got != "a *** b" {
		t.Fatalf("got %d bytes", len(got))
	}
}

// The compact fallback automaton redacts exactly what the flat DFA does.
func TestFallbackMatchesDFA(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	for round := range 300 {
		var strict, token []string
		for range 1 + rng.IntN(8) {
			strict = append(strict, randomValue(rng, "ab _.", 4+rng.IntN(6)))
			token = append(token, randomValue(rng, "ab _.", 4+rng.IntN(3)))
		}
		in := randomValue(rng, "ab _.\n=", rng.IntN(200))
		for _, v := range append(strict, token...) {
			in += strings.Repeat(" ", rng.IntN(2)) + v
		}
		want := NewSplit(strict, token).String(in)
		orig := maxDFACells
		maxDFACells = 1
		fallback := NewSplit(strict, token)
		maxDFACells = orig
		if got := fallback.String(in); got != want {
			t.Fatalf("round %d: %q != %q (values %q %q, input %q)", round, got, want, strict, token, in)
		}
		k := rng.IntN(len(in) + 1)
		if _, got := feed(NewStream(fallback), in[:k], in[k:]); got != want {
			t.Fatalf("round %d split %d: %q != %q", round, k, got, want)
		}
	}
}
