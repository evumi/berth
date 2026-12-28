package redact

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

func fakePEMKey(rng *rand.Rand, lines int) string {
	const alpha = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	var b strings.Builder
	b.WriteString("-----BEGIN TEST DATA-----\n")
	for range lines {
		for range 64 {
			b.WriteByte(alpha[rng.IntN(len(alpha))])
		}
		b.WriteByte('\n')
	}
	b.WriteString("-----END TEST DATA-----")
	return b.String()
}

// A container with multi-KiB PEM/JSON secrets must stay on the flat prefix-DFA instead of
// spilling past maxDFACells into the slow failure-link fallback.
func TestPrefixDFAKeepsPEMInFlatDFA(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 99))
	pem1 := fakePEMKey(rng, 40) // ~2.6 KiB
	pem2 := fakePEMKey(rng, 40)
	pem3 := fakePEMKey(rng, 40)
	shortSecret := "test_placeholder_0123456"

	r := New([]string{pem1, pem2, pem3, shortSecret})
	if r.dfa16 == nil && r.dfa32 == nil {
		t.Fatalf("expected flat prefix-DFA for PEM secrets, got fallback automaton")
	}
	if len(r.long) == 0 {
		t.Fatalf("expected prefix-DFA long pattern table to be populated")
	}

	// Whole PEM, individual lines, base64, and short secret must all redact identically.
	lines := Lines(pem1)
	if len(lines) < 10 {
		t.Fatalf("expected PEM lines, got %d", len(lines))
	}
	sample := fmt.Sprintf("start %s mid %s tail %s end %s", shortSecret, lines[5], pem2, lines[20])
	got := r.String(sample)
	want := "start *** mid *** tail *** end ***"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	// Stream split mid-PEM and mid-line must match Redact bit-for-bit.
	for _, split := range []int{10, 31, 32, 33, 45, 100, len(sample) / 2, len(sample) - 10} {
		_, sgot := feed(NewStream(r), sample[:split], sample[split:])
		if sgot != want {
			t.Fatalf("stream split %d: got %q, want %q", split, sgot, want)
		}
	}
}

// Prefix-DFA must produce 100% bit-identical output to the failure-link fallback across
// overlapping short + long patterns, repeating characters, token-only values, and streaming splits.
func TestPrefixDFAMatchesFullAutomaton(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 13))
	for round := range 200 {
		var strict, token []string
		// Long patterns > prefixDFALen (32), including shared prefixes and repeating chars.
		sharedPref := randomValue(rng, "abc", 36)
		strict = append(strict, sharedPref+randomValue(rng, "abc", 10+rng.IntN(40)))
		strict = append(strict, sharedPref+randomValue(rng, "abc", 10+rng.IntN(40)))
		strict = append(strict, strings.Repeat("a", 40+rng.IntN(20)))
		for range 1 + rng.IntN(4) {
			strict = append(strict, randomValue(rng, "abc _\n", 4+rng.IntN(50)))
			token = append(token, randomValue(rng, "abc _", 4+rng.IntN(3)))
		}
		in := randomValue(rng, "abc _\n", rng.IntN(120))
		for _, v := range strict {
			in += " " + v[:min(len(v), 35)] // near-miss prefix!
			in += " " + v
		}
		for _, v := range token {
			in += " " + v + "x " + v
		}

		// Reference: fallback automaton (maxDFACells = 1 forces full fallback trie).
		orig := maxDFACells
		maxDFACells = 1
		ref := NewSplit(strict, token)
		// Force Prefix-DFA by setting maxDFACells between prefix-DFA size and full trie size.
		maxDFACells = 1500
		pref := NewSplit(strict, token)
		maxDFACells = orig

		want := ref.String(in)
		if got := pref.String(in); got != want {
			t.Fatalf("round %d String mismatch:\ngot:  %q\nwant: %q", round, got, want)
		}
		if got := string(pref.Redact([]byte(in))); got != want {
			t.Fatalf("round %d Redact mismatch:\ngot:  %q\nwant: %q", round, got, want)
		}
		k := rng.IntN(len(in) + 1)
		if _, got := feed(NewStream(pref), in[:k], in[k:]); got != want {
			t.Fatalf("round %d Stream split %d mismatch:\ngot:  %q\nwant: %q", round, k, got, want)
		}
	}
}

func BenchmarkRedactorWithPEMSecret64KiB(b *testing.B) {
	rng := rand.New(rand.NewPCG(100, 200))
	secrets := []string{
		fakePEMKey(rng, 40),
		fakePEMKey(rng, 40),
		fakePEMKey(rng, 40),
		"postgres://app:super_secret_pw_123456@db.internal:5432/prod",
		"test_placeholder_0123456789abcdef0123456",
	}
	r := New(secrets)
	if r.dfa16 == nil && r.dfa32 == nil {
		b.Fatal("expected flat prefix-DFA")
	}
	line := "2026-04-01T12:00:00Z INFO request_id=req_0192a3b4 method=GET path=/api/v1/items status=200 dur=4.2ms\n"
	buf := []byte(strings.Repeat(line, (64<<10)/len(line)+1)[:64<<10])
	b.SetBytes(int64(len(buf)))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_ = r.Redact(buf)
	}
}
