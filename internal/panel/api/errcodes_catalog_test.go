package api

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/evumi/berth/cli/catalog"
)

// Every error code the panel defines and documents must be one the CLI (and so MCP) shows:
// otherwise a user or a model sees "API returned HTTP 409" without the panel's reason.
func TestDocumentedErrorCodesReachTheCLI(t *testing.T) {
	doc, err := os.ReadFile("../../../docs/API.md")
	if err != nil {
		t.Fatal(err)
	}
	def := regexp.MustCompile(`Error\{\s*http\.Status\w+\s*,\s*"([a-z][a-z0-9_]+)"|\bCode:\s*"([a-z][a-z0-9_]+)"`)
	// Session-only flows (no bearer token reaches them) and internal codes are not CLI concerns.
	skip := map[string]bool{"bad_code": true, "reauth_required": true, "invalid_token": true, "email_code_unavailable": true}
	seen := map[string]string{}
	err = filepath.WalkDir("../..", func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, m := range def.FindAllStringSubmatch(string(b), -1) {
			c := m[1] + m[2]
			if !skip[c] && strings.Contains(string(doc), "`"+c+"`") {
				seen[c] = p
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) < 20 || seen["quorum"] == "" || seen["cluster_busy"] == "" {
		t.Fatalf("the scan found too few codes (%d); the patterns no longer match the panel's errors", len(seen))
	}
	for c, p := range seen {
		if !catalog.IsKnownErrorCode(c) {
			t.Errorf("%s (%s) is documented but cli/catalog does not show its message: add it to knownErrorCodes", c, p)
		}
	}
}
