package redact

import (
	"bytes"
	"math/rand/v2"
	"testing"
)

// rawRedactor builds a Redactor for exactly these patterns (no encoded variants), so tests can
// use tiny alphabets where overlaps are common.
func rawRedactor(pats []string) *Redactor {
	r := &Redactor{next: []map[byte]int32{{}}, fail: []int32{0}, outLen: []int32{0}}
	for _, p := range pats {
		r.insert(p)
	}
	r.build()
	for c := range r.root {
		r.root[c] = r.next[0][byte(c)]
	}
	return r
}

func writeChunks(r *Redactor, in []byte, chunk func() int) []byte {
	var out []byte
	w := &LineWriter{R: r, Emit: func(l []byte) { out = append(out, l...) }, MaxLine: 1}
	for i := 0; i < len(in); {
		n := min(chunk(), len(in)-i)
		_, _ = w.Write(in[i : i+n])
		i += n
	}
	w.Flush()
	return out
}

// A run of overlapping matches filling the whole buffer used to be emitted entirely, so a
// secret starting in its tail and finishing in the next write leaked.
func TestLineWriterOverlapRunKeepsTail(t *testing.T) {
	pats := []string{"aaacc", "cbbca", "babca"}
	in := []byte("bacacbcbbcaaaccacbbcabbacbab")
	for _, n := range []int{1, 2, 3} {
		out := writeChunks(rawRedactor(pats), in, func() int { return n })
		for _, p := range pats {
			if bytes.Contains(out, []byte(p)) {
				t.Fatalf("chunk %d: %q leaked in %q", n, p, out)
			}
		}
	}
}

func TestLineWriterRandomNoLeak(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	const alpha = "abc"
	for it := 0; it < 50000; it++ {
		var pats []string
		for k := 0; k < 1+rng.IntN(4); k++ {
			p := make([]byte, 4+rng.IntN(4))
			for i := range p {
				p[i] = alpha[rng.IntN(len(alpha))]
			}
			pats = append(pats, string(p))
		}
		in := make([]byte, rng.IntN(40))
		for i := range in {
			in[i] = alpha[rng.IntN(len(alpha))]
		}
		out := writeChunks(rawRedactor(pats), in, func() int { return 1 + rng.IntN(3) })
		for _, p := range pats {
			if bytes.Contains(out, []byte(p)) {
				t.Fatalf("pats=%q in=%q: %q leaked in %q", pats, in, p, out)
			}
		}
	}
}
