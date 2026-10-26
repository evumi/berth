// Package ids generates opaque, prefixed identifiers: prefix + "_" + 20 lowercase base32 chars.
package ids

import (
	"crypto/rand"
	"encoding/base32"
	"strings"
)

// Prefixes in use. The prefix tells a human what kind of object an ID names; code must not
// rely on it for authorization.
const (
	User        = "usr"
	Org         = "org"
	Project     = "prj"
	Environment = "env"
	Service     = "svc"
	Deployment  = "dep"
	Instance    = "ins"
	Variable    = "var"
	Domain      = "dom"
	Node        = "nod"
	JoinToken   = "jtk"
	Certificate = "crt"
	Audit       = "aud"
	GitHubInst  = "ghi"
)

var enc = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// New returns prefix_ followed by 20 random base32 chars (100 bits of entropy).
func New(prefix string) string {
	return prefix + "_" + Random(20)
}

// Random returns n random lowercase base32 chars.
func Random(n int) string {
	b := make([]byte, (n*5+7)/8)
	if _, err := rand.Read(b); err != nil {
		panic("ids: crypto/rand failed: " + err.Error())
	}
	return enc.EncodeToString(b)[:n]
}

// Valid reports whether s looks like an ID with the given prefix.
func Valid(prefix, s string) bool {
	rest, ok := strings.CutPrefix(s, prefix+"_")
	if !ok || len(rest) != 20 {
		return false
	}
	for _, c := range rest {
		if !(c >= 'a' && c <= 'z' || c >= '2' && c <= '7') {
			return false
		}
	}
	return true
}
