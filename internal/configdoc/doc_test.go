package configdoc

import (
	"errors"
	"strings"
	"testing"
)

func TestCanonical(t *testing.T) {
	for _, tc := range []struct {
		in, want, field string
	}{
		{`{"b": 1, "a": {"y": [3, 2, {"d": null, "c": true}], "x": "<&>"}}`, `{"a":{"x":"<&>","y":[3,2,{"c":true,"d":null}]},"b":1}`, ""},
		{"{}", "{}", ""},
		{`{"n": 1.50e3, "big": 123456789012345678901234567890}`, `{"big":123456789012345678901234567890,"n":1.50e3}`, ""},
		{`{"s": "é\n\"q\""}`, `{"s":"é\n\"q\""}`, ""},
		{`[1]`, "", "document"},
		{`"x"`, "", "document"},
		{`{"a":1} {"b":2}`, "", "document"},
		{`{"a":`, "", "document"},
		{`{"bad key": 1}`, "", "document.bad key"},
		{`{"": 1}`, "", "document."},
		{`{"ok.key-1_x": {"nested key ok": 1}}`, `{"ok.key-1_x":{"nested key ok":1}}`, ""},
		{`{"` + strings.Repeat("k", 257) + `": 1}`, "", "document." + strings.Repeat("k", 64)},
	} {
		got, err := Canonical([]byte(tc.in), "document")
		if tc.field != "" {
			var fe *FieldError
			if !errors.As(err, &fe) || fe.Field != tc.field {
				t.Errorf("%s: want field %q, got %v", tc.in, tc.field, err)
			}
			continue
		}
		if err != nil || string(got) != tc.want {
			t.Errorf("%s: got %s %v, want %s", tc.in, got, err, tc.want)
		}
	}
	// size limit counts the canonical form: whitespace does not count against it
	big := `{"a": "` + strings.Repeat("x", MaxDocumentBytes-8) + `"}`
	if _, err := Canonical([]byte(big), "document"); err != nil {
		t.Fatalf("at the limit: %v", err)
	}
	if _, err := Canonical([]byte(`{"a": "`+strings.Repeat("x", MaxDocumentBytes)+`"}`), "document"); err == nil {
		t.Fatal("over the limit accepted")
	}
}

func TestDigest(t *testing.T) {
	a, _ := Canonical([]byte(`{"b":1,"a":2}`), "d")
	b, _ := Canonical([]byte("{ \"a\" : 2,\n \"b\" : 1 }"), "d")
	if Digest(a) != Digest(b) || len(Digest(a)) != 32 {
		t.Fatalf("digest of equal documents differ: %s %s", Digest(a), Digest(b))
	}
	// the documented value: first 16 bytes of SHA-256("{}")
	if Digest(Empty) != "44136fa355b3678a1146ad16f7e8649e" {
		t.Fatalf("digest of {}: %s", Digest(Empty))
	}
}

func TestDiff(t *testing.T) {
	added, removed, changed := Diff([]byte(`{"a":1,"b":{"x":1},"c":3}`), []byte(`{"a":1,"b":{"x":2},"d":4}`))
	if strings.Join(added, ",") != "d" || strings.Join(removed, ",") != "c" || strings.Join(changed, ",") != "b" {
		t.Fatalf("diff: %v %v %v", added, removed, changed)
	}
}

func TestScan(t *testing.T) {
	doc, _ := Canonical([]byte(`{
		"stripe": {"publishable": "pk_live_123", "secret": "sk_live_51HxYzAbCdEfGh"},
		"aws": ["AKIAABCDEFGHIJKLMNOP"],
		"github_token": "ghp_0123456789abcdefghijABCDEFGHIJ",
		"slack": "xoxb-12345678-abcdef",
		"cert": "-----BEGIN PRIVATE KEY-----\nabc",
		"api_key": "Zx8#qL2!vN9@wP4$",
		"password_hint": "the name of my dog",
		"keyboard": "us",
		"title": "Hello world, a long sentence that is not secret"
	}`), "d")
	got := map[string]string{}
	for _, w := range Scan(doc) {
		got[w.Path] = w.Code
	}
	want := map[string]string{
		"stripe.secret": "secret_pattern", "aws[0]": "secret_pattern", "github_token": "secret_pattern",
		"slack": "secret_pattern", "cert": "secret_pattern", "api_key": "secret_key_name",
	}
	if len(got) != len(want) {
		t.Fatalf("warnings %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("warnings %v, want %v", got, want)
		}
	}
	for _, w := range Scan(doc) {
		if strings.Contains(w.Path, "sk_live") {
			t.Fatal("a warning carries a value")
		}
	}
}

func TestTokens(t *testing.T) {
	a, err := NewToken()
	if err != nil || !WellFormed(a) || len(a) != len(TokenPrefix)+43 {
		t.Fatalf("token %q %v", a, err)
	}
	b, _ := NewToken()
	if a == b || HashEqual(HashToken(a), HashToken(b)) || !HashEqual(HashToken(a), HashToken(a)) {
		t.Fatal("tokens not distinct")
	}
	for _, bad := range []string{"", "bcfg_", "xcfg_" + a[5:], a + "x", "bcfg_" + strings.Repeat("!", 43)} {
		if WellFormed(bad) {
			t.Fatalf("%q accepted", bad)
		}
	}
}
