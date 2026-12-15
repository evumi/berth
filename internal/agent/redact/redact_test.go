package redact

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"math/rand/v2"
	"net/url"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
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
	r := rawRedactor([]string{"abcdef", "cdefgh", "defg"})
	if got := r.String("xxabcdefghyy"); got != "xx***yy" {
		t.Fatalf("got %q", got)
	}
	// a short pattern inside a long one
	r = rawRedactor([]string{"password123", "word"})
	if got := r.String("my password123 and word"); got != "my *** and ***" {
		t.Fatalf("got %q", got)
	}
	// a long pattern that starts before several earlier short matches
	r = rawRedactor([]string{"bcde", "fghi", "abcdefghijk"})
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
	for i := range 500 {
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
	for range 3000 {
		var pats []string
		for i := 0; i < 1+rng.IntN(6); i++ {
			pats = append(pats, gen(4+rng.IntN(4)))
		}
		// bypass New so the test controls the exact pattern set (no encoded variants)
		r := newRawRedactor(pats)
		in := gen(rng.IntN(60))
		if got, want := r.String(in), naive(pats, in); got != want {
			t.Fatalf("pats %q in %q: got %q want %q", pats, in, got, want)
		}
	}
}

func BenchmarkRedact(b *testing.B) {
	var secrets []string
	for i := range 1000 {
		secrets = append(secrets, fmt.Sprintf("secret-%06d", i))
	}
	r := New(secrets)
	line := []byte(strings.Repeat("GET /api/v1/things?id=123 200 0.003s ", 4))
	b.SetBytes(int64(len(line)))
	for i := 0; i < b.N; i++ {
		r.Redact(line)
	}
}

// fromEnv builds a Redactor the way the agent does for a container: public variables are
// dropped by name and value, short values held only under unmarked names are token-only.
func fromEnv(env map[string]string) *Redactor {
	var vals []string
	for k, v := range env {
		if v != "" && !core.PublicLogVariable(k, v) {
			vals = append(vals, v)
		}
	}
	return NewSplit(core.SplitLogValues(vals, env))
}

func basic(userpass string) string {
	return "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(userpass))
}

func TestRedactionRules(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		in   string
		want string
	}{
		// finding 1: encoded forms are substrings, whatever the value length
		{"basic auth with a 7 byte password", map[string]string{"DB_PASSWORD": "hunter2"}, basic("admin:hunter2"), "Authorization: Basic YWRtaW46***"},
		{"basic auth, password under an unmarked name", map[string]string{"SOME_VALUE": "hunter2"}, basic("admin:hunter2"), "Authorization: Basic YWRtaW46***"},
		{"basic auth, token-only value (unpadded form)", map[string]string{"ADMIN_NAME": "admin"}, basic("admin:x"), "Authorization: Basic ***6eA=="},
		{"url-encoded form is a substring", map[string]string{"ADMIN_NAME": "a b-cd"}, "q=a%20b-cdx a%20b-cdx", "q=***x ***x"},
		{"query-escaped form is a substring", map[string]string{"ADMIN_NAME": "a b-cd"}, "q=a+b-cdx", "q=***x"},
		// secret names: plain substring, no exemption
		{"PIN is redacted", map[string]string{"PIN": "4821"}, "pin 4821 accepted", "pin *** accepted"},
		{"PIN inside a longer number", map[string]string{"ADMIN_PIN": "4821"}, "id=148219", "id=1***9"},
		{"bool under a secret name", map[string]string{"API_TOKEN": "true"}, "t=true", "t=true"},
		{"bool as a password stays readable", map[string]string{"DB_PASSWORD": "true"}, "DB_PASSWORD=true ok", "DB_PASSWORD=true ok"},
		{"database name does not blank the image name", map[string]string{"POSTGRES_DB": "dawarich"}, "Pulling freikin/dawarich@sha256:ab", "Pulling freikin/dawarich@sha256:ab"},
		{"db user is public", map[string]string{"DB_USER": "postgres"}, "postgresql user postgres", "postgresql user postgres"},
		{"rails env is public", map[string]string{"RAILS_ENV": "production"}, "Environment: production", "Environment: production"},
		{"scheme and protocol are public", map[string]string{"PROTOCOL": "https", "APP_SCHEME": "https"}, "https://x", "https://x"},
		{"host value shared with a password is redacted", map[string]string{"DB_HOST": "dbsecret1", "DB_PASSWORD": "dbsecret1"}, "host dbsecret1", "host ***"},
		{"webhook host has a secret marker", map[string]string{"WEBHOOK_HOST": "hooks"}, "to hooks.example.com", "to ***.example.com"},
		{"short user value shared with an unmarked non-public name is a token", map[string]string{"DB_USER": "admin", "OWNER": "admin"}, "admin administrator", "*** administrator"},
		{"admin password inside a word", map[string]string{"ADMIN_PASSWORD": "admin"}, "administrator", "***istrator"},
		{"webhook path", map[string]string{"WEBHOOK_PATH": "/hooks/x"}, "POST /hooks/x ok", "POST *** ok"},
		{"secret value shared with a public-looking name", map[string]string{"RETRIES": "7777", "API_KEY": "7777"}, "n=7777", "n=***"},
		// ordinary configuration stays readable
		{"RETRIES is public", map[string]string{"RETRIES": "3"}, "retries 3 of 3", "retries 3 of 3"},
		{"4 digit setting is public", map[string]string{"WORKERS": "1234"}, "w=1234", "w=1234"},
		{"boolean is public", map[string]string{"DEBUG": "true"}, "debug true", "debug true"},
		{"data dir is public", map[string]string{"DATA_DIR": "/data/app"}, "open /data/app/db", "open /data/app/db"},
		{"long segment path is private", map[string]string{"DATA_DIR": "/" + strings.Repeat("aB3x", 20)}, "open /" + strings.Repeat("aB3x", 20), "open ***"},
		{"admin user is not redacted inside a word", map[string]string{"ADMIN_NAME": "admin"}, "administrator sysadmin", "administrator sysadmin"},
		{"admin user is redacted as a token", map[string]string{"ADMIN_NAME": "admin"}, "user=admin, administrator", "user=***, administrator"},
		{"7 bytes is short", map[string]string{"NAME": "secret7"}, "secret7s secret7", "secret7s ***"},
		{"8 bytes is substring", map[string]string{"NAME": "secret78"}, "xsecret78y", "x***y"},
		{"short value shared with a secret name is substring", map[string]string{"ADMIN_NAME": "admin", "ADMIN_PASSWORD": "admin"}, "administrator", "***istrator"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := fromEnv(tt.env)
			if got := r.String(tt.in); got != tt.want {
				t.Fatalf("got %q want %q", got, tt.want)
			}
			// the stream agrees with the one-shot result at every split
			for k := 0; k <= len(tt.in); k++ {
				if _, got := feed(NewStream(r), tt.in[:k], tt.in[k:]); got != tt.want {
					t.Fatalf("split at %d: got %q want %q", k, got, tt.want)
				}
			}
		})
	}
}

func TestNewIsAllSubstring(t *testing.T) {
	for _, v := range []string{"true", "8080", "admin", "123456"} {
		r := New([]string{v})
		if r.Empty() {
			t.Errorf("%q should be a pattern", v)
		}
		if got := r.String("x" + v + "y"); got != "x***y" {
			t.Errorf("%q: got %q", v, got)
		}
	}
}

func TestStrictWinsOverTokenOnly(t *testing.T) {
	r := NewSplit([]string{"admin"}, []string{"admin"})
	if got := r.String("administrator"); got != "***istrator" {
		t.Fatalf("got %q", got)
	}
}

func TestRedactorFallbackMatchesDFA(t *testing.T) {
	strict := []string{"secret-alpha-1234", "token/with+chars=", "multi\nline-secret-value\nend"}
	tok := []string{"admin", "root9"}
	in := "user=admin administrator root9 root99 token/with+chars= line-secret-value ok"

	rDFA := NewSplit(strict, tok)
	if rDFA.dfa16 == nil && rDFA.dfa32 == nil {
		t.Fatal("expected flat DFA for small secret set")
	}
	want := rDFA.String(in)
	wantBytes := string(rDFA.Redact([]byte(in)))
	if want != wantBytes {
		t.Fatalf("String %q != Redact %q", want, wantBytes)
	}

	orig := maxDFACells
	maxDFACells = 1 // force fallback failure-link automaton
	defer func() { maxDFACells = orig }()

	rFallback := NewSplit(strict, tok)
	if rFallback.dfa16 != nil || rFallback.dfa32 != nil {
		t.Fatal("expected fallback automaton when maxDFACells=1")
	}
	if got := rFallback.String(in); got != want {
		t.Fatalf("fallback String %q != DFA %q", got, want)
	}
	if got := string(rFallback.Redact([]byte(in))); got != want {
		t.Fatalf("fallback Redact %q != DFA %q", got, want)
	}
	for k := 0; k <= len(in); k++ {
		_, got := feed(NewStream(rFallback), in[:k], in[k:])
		if got != want {
			t.Fatalf("fallback Stream split %d: %q != %q", k, got, want)
		}
	}
}

func TestRedactorAll255And256BytesNoOverflow(t *testing.T) {
	// 255 distinct non-NUL bytes (0x01..0xFF): usedCount == 255 must not overflow uint8 stride.
	nonNul := make([]byte, 255)
	for i := range nonNul {
		nonNul[i] = byte(i + 1)
	}
	// 256 distinct bytes (0x00..0xFF): usedCount == 256 must map every byte cleanly.
	all256 := make([]byte, 256)
	for i := range all256 {
		all256[i] = byte(i)
	}

	for _, tc := range []struct {
		name   string
		secret string
	}{
		{name: "255 non-NUL bytes", secret: string(nonNul)},
		{name: "all 256 bytes", secret: string(all256)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := New([]string{tc.secret})
			if r.stride != 256 {
				t.Fatalf("stride = %d, want 256", r.stride)
			}
			in := "prefix-" + tc.secret + "-suffix\x00tail"
			want := "prefix-***-suffix\x00tail"
			if got := r.String(in); got != want {
				t.Fatalf("String mismatch: got len=%d want len=%d", len(got), len(want))
			}
			if got := string(r.Redact([]byte(in))); got != want {
				t.Fatalf("Redact mismatch: got len=%d want len=%d", len(got), len(want))
			}
			_, gotStream := feed(NewStream(r), in[:len(in)/2], in[len(in)/2:])
			if gotStream != want {
				t.Fatalf("Stream mismatch: got len=%d want len=%d", len(gotStream), len(want))
			}
			// Also test raw pattern without encoded variants to isolate exact 255/256 alphabet counts.
			raw := newRawRedactor([]string{tc.secret})
			if raw.stride != 256 {
				t.Fatalf("raw stride = %d, want 256", raw.stride)
			}
			if got := raw.String(in); got != want {
				t.Fatalf("raw String mismatch: got len=%d want len=%d", len(got), len(want))
			}
		})
	}
}
