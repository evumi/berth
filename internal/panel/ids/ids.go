// Package ids generates opaque identifiers. Their spelling never grants access.
package ids

import (
	"crypto/rand"
	"encoding/base32"
	"strings"
)

// Prefixes in use. The prefix tells a human what kind of object an ID names; code must not
// rely on it for authorization.
const (
	User                = "usr"
	Org                 = "org"
	Project             = "prj"
	Environment         = "env"
	Service             = "svc"
	Deployment          = "dep"
	Instance            = "ins"
	Variable            = "var"
	OrgVariable         = "ovr"
	ServiceFile         = "sfl"
	Domain              = "dom"
	Node                = "nod"
	JoinToken           = "jtk"
	Certificate         = "crt"
	Audit               = "aud"
	GitHubInst          = "ghi"
	GitConnection       = "gcn"
	AnalyticsProvider   = "anp"
	AnalyticsConnection = "anc"
	AnalyticsBinding    = "anb"
	ErrorIssue          = "err"
	Sandbox             = "sbx"
	SandboxSnapshot     = "sbs"
	SandboxTemplate     = "stpl"
	SandboxToken        = "bst"
	SandboxProcess      = "sbp"
	SandboxUsage        = "sbu"
	SandboxCheckpoint   = "sbc"
	CloudProvider       = "cpr"
	MachinePool         = "mpl"
	Machine             = "mch"
	MachineLease        = "mls"
	RunnerProfile       = "rpf"
	RunnerJob           = "rjb"
)

var enc = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// New returns prefix_ followed by 20 random base32 chars (100 bits of entropy).
func New(prefix string) string {
	return prefix + "_" + Random(20)
}

// OrgSlug is a permanent public namespace, independent of the display name.
func OrgSlug(s string) bool {
	if len(s) < 5 || len(s) > 8 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
			return false
		}
	}
	switch s {
	case "admin", "admins", "super", "system", "support", "public", "private", "default", "owner", "owners", "staff", "billing", "status", "static", "assets", "berth", "login", "logout", "signup", "account", "accounts", "settings", "security", "internal", "official", "api", "root", "www", "db":
		return false
	}
	return true
}

// NewService keeps the legacy format for organizations with older slug spellings.
// The database primary key is the final collision check, including across organizations.
func NewService(orgSlug string) string {
	if !OrgSlug(orgSlug) {
		return New(Service)
	}
	return Service + "_" + orgSlug + "_" + Random(6)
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
	if ok && prefix == Service {
		if slug, suffix, short := strings.Cut(rest, "_"); short {
			if !OrgSlug(slug) || len(suffix) != 6 {
				return false
			}
			for _, c := range suffix {
				if !(c >= 'a' && c <= 'z' || c >= '2' && c <= '7') {
					return false
				}
			}
			return true
		}
	}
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
