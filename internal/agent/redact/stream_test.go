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
