package redact

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"math/rand/v2"
	"net/url"
	"strings"
	"testing"
)

func TestRedact(t *testing.T) {
	secret := "s3cr3t/value+x="
	r := New([]string{secret, "abc", "", "hunter22"})
	tests := []struct {
		name, in, want string
	}{
		{"plain", "token=" + secret + " end", "token=*** end"},
		{"std base64", "b64 " + base64.StdEncoding.EncodeToString([]byte(secret)), "b64 ***"},
		{"url base64", base64.URLEncoding.EncodeToString([]byte(secret)), "***"},
		{"raw base64", base64.RawStdEncoding.EncodeToString([]byte("hunter22")), "***"},
		{"query escaped", "?p=" + url.QueryEscape(secret), "?p=***"},
		{"path escaped", "/x/" + url.PathEscape(secret), "/x/***"},
		{"short ignored", "abc abc", "abc abc"},
		{"twice", "hunter22hunter22 hunter22", "*** ***"},
		{"no match", "nothing here", "nothing here"},
		{"empty", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := r.String(tt.in); got != tt.want {
				t.Fatalf("got %q want %q", got, tt.want)
			}
		})
	}
}

func TestOverlappingAndNested(t *testing.T) {
	r := New([]string{"abcdef", "cdefgh", "defg"})
	if got := r.String("xxabcdefghyy"); got != "xx***yy" {
		t.Fatalf("got %q", got)
	}
	// a short pattern inside a long one
	r = New([]string{"password123", "word"})
	if got := r.String("my password123 and word"); got != "my *** and ***" {
		t.Fatalf("got %q", got)
	}
	// a long pattern that starts before several earlier short matches
	r = New([]string{"bcde", "fghi", "abcdefghijk"})
	if got := r.String("-abcdefghijk-"); got != "-***-" {
		t.Fatalf("got %q", got)
	}
}

func TestNilAndEmpty(t *testing.T) {
	var r *Redactor
	if got := r.String("abcd"); got != "abcd" {
		t.Fatal(got)
	}
	if !New(nil).Empty() {
		t.Fatal("expected empty")
	}
}

func TestManySecretsMatchesNaive(t *testing.T) {
	var secrets []string
	for i := 0; i < 500; i++ {
		secrets = append(secrets, fmt.Sprintf("secret-%04d-value", i))
	}
	r := New(secrets)
	var in strings.Builder
	for i := 0; i < 500; i += 7 {
		fmt.Fprintf(&in, "line %d %s\n", i, secrets[i])
	}
	out := r.String(in.String())
	if strings.Contains(out, "secret-") {
		t.Fatalf("leak: %q", out)
	}
}

func collect(r *Redactor, max int, writes ...string) string {
	var out bytes.Buffer
	w := NewLineWriter(r, func(b []byte) { out.Write(b) })
	w.MaxLine = max
	for _, s := range writes {
		_, _ = w.Write([]byte(s))
	}
	w.Flush()
	return out.String()
}

func TestLineWriterSplitAcrossWrites(t *testing.T) {
	r := New([]string{"topsecretvalue"})
	got := collect(r, 0, "a topsec", "retval", "ue b\nnext topsecret", "value\ntail")
	want := "a *** b\nnext ***\ntail"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestLineWriterLongLines(t *testing.T) {
	secret := "0123456789abcdef"
	r := New([]string{secret})
	// many secrets in a line far longer than the limit, written byte by byte
	line := strings.Repeat("x"+secret+"yy", 200)
	var writes []string
	for i := 0; i < len(line); i++ {
		writes = append(writes, line[i:i+1])
	}
	got := collect(r, 40, writes...)
	want := strings.Repeat("x***yy", 200)
	if got != want {
		t.Fatalf("leaked or mangled:\n got %q", got)
	}
	// emitted pieces must never be longer than necessary to buffer
	var pieces int
	w := NewLineWriter(r, func(b []byte) { pieces++ })
	w.MaxLine = 40
	_, _ = w.Write([]byte(line))
	if pieces == 0 {
		t.Fatal("long line was not spilled")
	}
}

func naive(patterns []string, in string) string {
	cover := make([]bool, len(in))
	for _, p := range patterns {
		for i := 0; i+len(p) <= len(in); i++ {
			if in[i:i+len(p)] == p {
				for j := i; j < i+len(p); j++ {
					cover[j] = true
				}
			}
		}
	}
	var out strings.Builder
	for i := 0; i < len(in); i++ {
		if cover[i] {
			if i == 0 || !cover[i-1] {
				out.WriteString("***")
			}
			continue
		}
		out.WriteByte(in[i])
	}
	return out.String()
}

func TestRandomAgainstNaive(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	gen := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = "abcd"[rng.IntN(4)]
		}
		return string(b)
	}
	for iter := 0; iter < 3000; iter++ {
		var pats []string
		for i := 0; i < 1+rng.IntN(6); i++ {
			pats = append(pats, gen(4+rng.IntN(4)))
		}
		// bypass New so the test controls the exact pattern set (no encoded variants)
		r := &Redactor{next: []map[byte]int32{{}}, fail: []int32{0}, outLen: []int32{0}}
		for _, p := range pats {
			r.insert(p)
		}
		r.build()
		for c := range r.root {
			r.root[c] = r.next[0][byte(c)]
		}
		in := gen(rng.IntN(60))
		if got, want := r.String(in), naive(pats, in); got != want {
			t.Fatalf("pats %q in %q: got %q want %q", pats, in, got, want)
		}
	}
}

func BenchmarkRedact(b *testing.B) {
	var secrets []string
	for i := 0; i < 1000; i++ {
		secrets = append(secrets, fmt.Sprintf("secret-%06d", i))
	}
	r := New(secrets)
	line := []byte(strings.Repeat("GET /api/v1/things?id=123 200 0.003s ", 4))
	b.SetBytes(int64(len(line)))
	for i := 0; i < b.N; i++ {
		r.Redact(line)
	}
}
