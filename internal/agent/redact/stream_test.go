package redact

import (
	"encoding/base64"
	"strings"
	"testing"
)

func feed(s *Stream, parts ...string) (immediate []string, all string) {
	var b strings.Builder
	for _, p := range parts {
		out := string(s.Write([]byte(p)))
		immediate = append(immediate, out)
		b.WriteString(out)
	}
	b.Write(s.Flush())
	return immediate, b.String()
}

func TestStream(t *testing.T) {
	secret := "hunter2-supersecret"
	cases := []struct {
		name  string
		parts []string
		want  string
	}{
		{"whole", []string{"pw=" + secret + "\r\n"}, "pw=***\r\n"},
		{"split", []string{"pw=hunter2-su", "persecret done"}, "pw=*** done"},
		{"byte by byte", strings.Split("x"+secret+"y", ""), "x***y"},
		{"base64", []string{base64.StdEncoding.EncodeToString([]byte(secret))}, "***"},
		{"prefix only", []string{"hunt", "ing season"}, "hunting season"},
		{"no secret", []string{"/ # ", "ls\r\n"}, "/ # ls\r\n"},
		{"two", []string{secret + secret}, "***"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, got := feed(NewStream(New([]string{secret})), c.parts...)
			if got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}

// A prompt must not wait for a newline: only a possible secret prefix is held back.
func TestStreamEmitsPromptAtOnce(t *testing.T) {
	s := NewStream(New([]string{"hunter2-supersecret"}))
	if out := string(s.Write([]byte("/app # "))); out != "/app # " {
		t.Fatalf("prompt held back: %q", out)
	}
	if out := string(s.Write([]byte("echo hun"))); out != "echo " {
		t.Fatalf("got %q, want the bytes before the possible secret", out)
	}
	if !s.Pending() {
		t.Fatal("expected a held tail")
	}
	if out := string(s.Flush()); out != "hun" {
		t.Fatalf("flush %q", out)
	}
}

func TestStreamNilRedactor(t *testing.T) {
	s := NewStream(nil)
	p := []byte("abc")
	out := s.Write(p)
	p[0] = 'z'
	if string(out) != "abc" || s.Pending() {
		t.Fatalf("got %q", out)
	}
}

// A value printed over and over without a newline (yes "$TOKEN" | tr -d '\n') is one run of
// adjacent matches that never ends. Stream must not hold the run back whole: the held tail
// stays below MaxLen and no fragment of the value or its encodings is emitted.
func TestStreamBoundedUnderRepeatedValue(t *testing.T) {
	for _, n := range []int{32, 64} {
		secret := randomish(n)
		r := New([]string{secret})
		for _, form := range variants(secret) {
			for _, chunk := range []int{4096, 1000, 33, 1} {
				s := NewStream(r)
				stream := strings.Repeat(form, 64<<10/len(form)+1)
				var out strings.Builder
				for p := stream; len(p) > 0; {
					k := min(chunk, len(p))
					out.Write(s.Write([]byte(p[:k])))
					p = p[k:]
					if len(s.held) >= r.MaxLen() {
						t.Fatalf("n=%d chunk=%d: held %d bytes, MaxLen %d", n, chunk, len(s.held), r.MaxLen())
					}
				}
				out.Write(s.Flush())
				if got := out.String(); got != "***" {
					t.Fatalf("n=%d chunk=%d form=%q: got %q", n, chunk, form, got[:min(len(got), 80)])
				}
			}
		}
	}
}

// randomish is a deterministic value of n bytes that has no short self-overlaps.
func randomish(n int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789+/=&% "
	b := make([]byte, n)
	x := uint32(2463534242)
	for i := range b {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		b[i] = alphabet[x%uint32(len(alphabet))]
	}
	return string(b)
}

// However the output is chunked, Stream emits what Redact makes of the whole, so ordinary text
// is unchanged and a value in it is masked once.
func TestStreamMatchesRedact(t *testing.T) {
	secrets := []string{randomish(32), "hunter2-supersecret", "abcd-efgh"}
	r := New(secrets)
	var pieces []string
	for _, v := range secrets {
		pieces = append(pieces, variants(v)...)
	}
	pieces = append(pieces, "a", "ab", "abc", "abcd-", "hunter", " ", "\r\n", "/app # ", "plain text ")
	x := uint32(1)
	next := func(n int) int {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		return int(x % uint32(n))
	}
	for range 500 {
		var in strings.Builder
		for j := next(60); j >= 0; j-- {
			in.WriteString(pieces[next(len(pieces))])
		}
		var parts []string
		for p := in.String(); len(p) > 0; {
			k := min(1+next(70), len(p))
			parts = append(parts, p[:k])
			p = p[k:]
		}
		_, got := feed(NewStream(r), parts...)
		if want := r.String(in.String()); got != want {
			t.Fatalf("parts %q:\ngot  %q\nwant %q", parts, got, want)
		}
	}
}
