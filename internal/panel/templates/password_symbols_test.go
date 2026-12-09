package templates

import (
	"strings"
	"testing"
)

func TestGeneratePasswordSymbols(t *testing.T) {
	const unsafe = "$@:/?#%\"'`\\ \t\n;&|<>(){}[]^,"
	for range 5000 {
		p := generate("password_symbols")
		if len(p) != 24 {
			t.Fatalf("length %d: %q", len(p), p)
		}
		var upper, lower, digit, symbol bool
		for _, c := range p {
			switch {
			case c >= 'A' && c <= 'Z':
				upper = true
			case c >= 'a' && c <= 'z':
				lower = true
			case c >= '0' && c <= '9':
				digit = true
			case strings.ContainsRune(PasswordSymbols, c):
				symbol = true
			default:
				t.Fatalf("character %q outside the alphabet: %q", c, p)
			}
			if strings.ContainsRune(unsafe, c) {
				t.Fatalf("unsafe character %q: %q", c, p)
			}
		}
		if !upper || !lower || !digit || !symbol {
			t.Fatalf("missing a class: %q", p)
		}
		if strings.ContainsRune(PasswordSymbols, rune(p[0])) {
			t.Fatalf("starts with a symbol: %q", p)
		}
	}
}

func TestPasswordGeneratorAcceptedAndPlainPasswordUnchanged(t *testing.T) {
	doc := derivedHead + "compose: |\n  services:\n    app:\n      image: a:1\n      ports: [\"8080\"]\nvariables:\n  - key: P\n    description: {en: e, zh: z}\n    generate: password_symbols\n"
	tpl, err := ParseCustom([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	got, err := tpl.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.ContainsAny(got["P"], PasswordSymbols) {
		t.Fatalf("resolved %q has no symbol", got["P"])
	}
	if strings.ContainsAny(generate("password"), PasswordSymbols) {
		t.Fatal("generate: password must stay alphanumeric")
	}
}
