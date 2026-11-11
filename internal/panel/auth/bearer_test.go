package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type fakeBearer map[string]*Bearer

func (f fakeBearer) AuthenticateBearer(_ context.Context, tok string) (*Bearer, error) {
	if b, ok := f[tok]; ok {
		return b, nil
	}
	return nil, core.ErrUnauthorized
}

func TestLoadUserAudience(t *testing.T) {
	u := &core.User{ID: "usr_1"}
	m := &Middleware{
		Bearer: fakeBearer{
			"cli": {User: u, GrantID: "grt_cli", ClientID: "berth-cli"},
			"mcp": {User: u, GrantID: "grt_mcp", ClientID: "https://client.example/meta.json", Resource: store.OAuthResourceMCP},
		},
		OnError: func(w http.ResponseWriter, _ *http.Request, err error) {
			if errors.Is(err, core.ErrUnauthorized) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
		},
	}
	var seen *Bearer
	h := m.LoadUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { seen = BearerFrom(r.Context()) }))
	for _, tc := range []struct {
		name, tok string
		internal  bool
		want      int
		grant     string
	}{
		{"cli token", "cli", false, http.StatusOK, "grt_cli"},
		{"cli token, internal", "cli", true, http.StatusOK, "grt_cli"},
		{"mcp token from outside", "mcp", false, http.StatusUnauthorized, ""},
		{"mcp token, internal", "mcp", true, http.StatusOK, "grt_mcp"},
		{"unknown token", "nope", true, http.StatusUnauthorized, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seen = nil
			req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
			req.Header.Set("Authorization", "Bearer "+tc.tok)
			if tc.internal {
				req = req.WithContext(WithInternalDispatch(req.Context()))
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status %d, want %d", rec.Code, tc.want)
			}
			if tc.grant == "" && seen != nil || tc.grant != "" && (seen == nil || seen.GrantID != tc.grant) {
				t.Fatalf("bearer %+v", seen)
			}
		})
	}
	if IsInternalDispatch(context.Background()) || !IsInternalDispatch(WithInternalDispatch(context.Background())) {
		t.Fatal("internal dispatch mark")
	}
}
