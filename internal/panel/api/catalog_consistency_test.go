package api

import (
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/evumi/berth/cli/catalog"
	"github.com/evumi/berth/internal/panel/oauth"
)

// TestCatalogMatchesBearerScopes keeps the CLI's command table (which MCP tools also serve)
// in step with the router: every command resolves to a route that bearer tokens may use,
// under the same scope, and the catalog's high-risk mirror equals oauth.Catalog.
func TestCatalogMatchesBearerScopes(t *testing.T) {
	h := newHarness(t)
	mux := h.s.routes().(*chi.Mux)
	if len(catalog.All()) < 200 {
		t.Fatalf("catalog has %d commands", len(catalog.All()))
	}
	fill := strings.NewReplacer("{", "x", "}", "")
	for _, c := range catalog.All() {
		path := apiPrefix + fill.Replace(c.Path)
		pattern := mux.Find(chi.NewRouteContext(), c.Method, path)
		if pattern == "" {
			t.Errorf("%s: %s %s is not a route", c.Name, c.Method, c.Path)
			continue
		}
		key := c.Method + " " + strings.TrimPrefix(pattern, apiPrefix)
		scope, ok := bearerScopes[key]
		switch {
		case !ok:
			t.Errorf("%s: %s is session-only; CLI and MCP tokens cannot call it", c.Name, key)
		case scope != c.Scope:
			t.Errorf("%s: catalog says scope %q, bearerScopes says %q for %s", c.Name, c.Scope, scope, key)
		}
	}
	var want []string
	for _, s := range oauth.Catalog {
		if s.HighRisk {
			want = append(want, s.Name)
		}
	}
	slices.Sort(want)
	if got := catalog.HighRiskScopes(); !slices.Equal(got, want) {
		t.Errorf("catalog high-risk scopes %v, oauth.Catalog %v", got, want)
	}
	// berth login asks for exactly what the one-click consent grants: the defaults.
	login := []string{"openid", "offline_access"}
	for _, s := range oauth.Catalog {
		if s.Default {
			login = append(login, s.Name)
		}
	}
	if got := catalog.LoginScopes(); !slices.Equal(got, login) {
		t.Errorf("catalog.LoginScopes() %v, want openid, offline_access and the oauth.Catalog defaults %v", got, login)
	}
}
