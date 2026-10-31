package api

// Tests for GET /platform/orgs (T7): the platform admin UI's organization picker, which lets
// the HTTPS provider "share into organizations" field become a checklist instead of a
// free-text org id box.

import (
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/oauth"
)

func TestPlatformOrgsAdminOnly(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	path := "/platform/orgs"
	h.client().must(401, "GET", path, nil, nil)
	h.login("member@example.com", "member "+"pass"+"word").must(403, "GET", path, nil, nil)
	h.createUser("orgs-other@example.net", "other fixture login")
	other := h.login("orgs-other@example.net", "other fixture login")
	other.must(201, "POST", "/orgs", map[string]string{"name": "Other owner"}, nil)
	other.must(403, "GET", path, nil, nil)
	w.owner.must(200, "GET", path, nil, nil)
}

type platformOrgsView struct {
	Items []struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		Slug      string `json:"slug"`
		CreatedAt string `json:"created_at"`
	} `json:"items"`
	Truncated bool `json:"truncated"`
}

func TestPlatformOrgsSortedByName(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	// w.orgA (setupWorld) is named "Acme Inc".
	var zed, beta core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Zed Co"}, &zed)
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Beta Inc"}, &beta)

	var v platformOrgsView
	w.owner.must(200, "GET", "/platform/orgs", nil, &v)
	if len(v.Items) != 3 || v.Truncated {
		t.Fatalf("items: %+v", v)
	}
	want := []string{"Acme Inc", "Beta Inc", "Zed Co"}
	for i, item := range v.Items {
		if item.Name != want[i] {
			t.Fatalf("not sorted by name: %+v", v.Items)
		}
		if item.ID == "" || item.Slug == "" || item.CreatedAt == "" {
			t.Fatalf("missing field: %+v", item)
		}
	}
}

func TestPlatformOrgsBearerScope(t *testing.T) {
	h, op := oauthHarness(t)
	w := setupWorld(t, h)
	// requireScope resolves the route pattern via chi's Find, which (like the router's own
	// trailing-slash handling of every other r.Get("/", ...) leaf under here) wants the
	// trailing slash to report the registered pattern; the bare path still reaches the handler
	// through ordinary routing (TestPlatformOrgsAdminOnly), but scope lookup needs the exact
	// pattern to find bearerScopes["GET /platform/orgs/"].
	path := "/platform/orgs/"

	cli := cliLogin(t, h, op, w.owner, []string{w.orgA}, oauth.ScopeProjectsRead)
	var e errorBody
	cli.must(403, "GET", path, nil, &e)
	if e.Error.RequiredScope != oauth.ScopePlatformAdmin {
		t.Fatalf("missing scope: %+v", e)
	}

	admin := cliLogin(t, h, op, w.owner, []string{w.orgA}, oauth.ScopePlatformAdmin)
	var v platformOrgsView
	admin.must(200, "GET", path, nil, &v)
	if len(v.Items) != 1 || v.Items[0].ID != w.orgA {
		t.Fatalf("items: %+v", v)
	}
}
