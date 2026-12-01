package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/store"
)

type meWithGrant struct {
	User  core.User `json:"user"`
	Grant *meGrant  `json:"grant"`
}

// mintGrantToken stores a grant for the user and returns one of its access tokens; it stands
// in for an authorization flow that sets the grant's audience.
func mintGrantToken(t *testing.T, h *harness, userID, resource string, orgs, scopes []string) (token, grantID string) {
	t.Helper()
	ctx := t.Context()
	g := &store.OAuthGrant{UserID: userID, ClientID: "https://client.example/meta.json", Resource: resource, Scopes: scopes, OrgIDs: orgs}
	must(t, h.db.System().CreateOAuthGrant(ctx, g))
	b := make([]byte, 24)
	rand.Read(b)
	token = oauth.AccessPrefix + hex.EncodeToString(b)
	must(t, h.db.System().CreateOAuthTokens(ctx, &store.OAuthToken{Hash: auth.HashToken(token), GrantID: g.ID,
		Kind: store.OAuthAccess, ExpiresAt: time.Now().Add(time.Hour)}))
	return token, g.ID
}

func TestMeGrant(t *testing.T) {
	h, op := oauthHarness(t)
	w := setupWorld(t, h)

	// Cookie session: no grant.
	var me meWithGrant
	w.owner.must(200, "GET", "/me", nil, &me)
	if me.Grant != nil {
		t.Fatalf("cookie /me has a grant: %+v", me.Grant)
	}

	cli := cliLogin(t, h, op, w.owner, []string{w.orgA}, oauth.ScopeAccountRead, oauth.ScopeProjectsRead, oauth.ScopeSecretsReveal)
	me = meWithGrant{}
	cli.must(200, "GET", "/me", nil, &me)
	g := me.Grant
	if g == nil || g.ID == "" || g.ClientID != oauth.ClientID || g.ClientName != "Berth CLI" || g.Resource != "" ||
		len(g.OrgIDs) != 1 || g.OrgIDs[0] != w.orgA || len(g.Scopes) != 3 || g.HighRiskExpiresAt == nil {
		t.Fatalf("bearer /me grant: %+v", g)
	}

	// The grants list carries the audience too.
	var list struct {
		Items []oauthGrant `json:"items"`
	}
	w.owner.must(200, "GET", "/oauth/grants", nil, &list)
	if len(list.Items) != 1 || list.Items[0].ID != g.ID || list.Items[0].Resource != "" {
		t.Fatalf("grants %+v", list.Items)
	}
}

func TestMCPAudienceIsolation(t *testing.T) {
	h, _ := oauthHarness(t)
	w := setupWorld(t, h)
	var me meWithGrant
	w.owner.must(200, "GET", "/me", nil, &me)
	scopes := []string{oauth.ScopeAccountRead, oauth.ScopeProjectsRead}
	mcpTok, mcpGrant := mintGrantToken(t, h, me.User.ID, store.OAuthResourceMCP, []string{w.orgA}, scopes)
	cliTok, _ := mintGrantToken(t, h, me.User.ID, "", []string{w.orgA}, scopes)

	routes := h.s.routes()
	call := func(tok string, internal bool, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1"+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		if internal {
			req = req.WithContext(auth.WithInternalDispatch(req.Context()))
		}
		rec := httptest.NewRecorder()
		routes.ServeHTTP(rec, req)
		return rec
	}

	for _, tc := range []struct {
		name     string
		tok      string
		internal bool
		path     string
		want     int
	}{
		{"mcp token over the network", mcpTok, false, "/me", http.StatusUnauthorized},
		{"mcp token on a tenant route", mcpTok, false, "/orgs/" + w.orgA + "/projects", http.StatusUnauthorized},
		{"mcp token dispatched by /mcp", mcpTok, true, "/me", http.StatusOK},
		{"mcp token dispatched to a tenant route", mcpTok, true, "/orgs/" + w.orgA + "/projects", http.StatusOK},
		{"cli token", cliTok, false, "/me", http.StatusOK},
		{"cli token dispatched by /mcp", cliTok, true, "/me", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := call(tc.tok, tc.internal, tc.path)
			if rec.Code != tc.want {
				t.Fatalf("status %d, want %d: %s", rec.Code, tc.want, rec.Body)
			}
		})
	}

	// The real server never sees the mark: a network request is always external.
	c := h.client()
	c.bearer, c.noCSRF = mcpTok, true
	c.must(401, "GET", "/me", nil, nil)

	rec := call(mcpTok, true, "/me")
	var got meWithGrant
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Grant == nil || got.Grant.ID != mcpGrant || got.Grant.Resource != store.OAuthResourceMCP || got.Grant.ClientName != "client.example" {
		t.Fatalf("dispatched /me grant: %+v", got.Grant)
	}
}

func TestMeFiltersOrgsByBearerGrant(t *testing.T) {
	h, op := oauthHarness(t)
	w := setupWorld(t, h)
	var orgB core.Org
	w.owner.must(201, "POST", "/orgs", map[string]string{"name": "Second Org"}, &orgB)

	type meOrgs struct {
		Orgs []struct {
			Org core.Org `json:"org"`
		} `json:"orgs"`
	}
	// Session sees both orgs.
	var sessMe meOrgs
	w.owner.must(200, "GET", "/me", nil, &sessMe)
	if len(sessMe.Orgs) < 2 {
		t.Fatalf("session orgs = %+v, want >= 2", sessMe.Orgs)
	}

	// Bearer token scoped only to orgA must not reveal orgB.
	cli := cliLogin(t, h, op, w.owner, []string{w.orgA}, oauth.ScopeAccountRead)
	var bearerMe meOrgs
	cli.must(200, "GET", "/me", nil, &bearerMe)
	if len(bearerMe.Orgs) != 1 || bearerMe.Orgs[0].Org.ID != w.orgA {
		t.Fatalf("bearer /me leaked ungranted orgs: %+v", bearerMe.Orgs)
	}
}
