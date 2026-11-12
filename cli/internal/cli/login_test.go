package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func saveToken(t *testing.T, s store, panel, access, refresh, grantID string) {
	t.Helper()
	if err := os.Chmod(s.dir, 0700); err != nil {
		t.Fatal(err)
	}
	unlock, err := s.lock(context.Background(), panel)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := s.save(&credentials{Panel: panel, GrantID: grantID, Token: &oauth2.Token{AccessToken: access, RefreshToken: refresh, TokenType: "Bearer", Expiry: time.Now().Add(time.Hour)}}); err != nil {
		t.Fatal(err)
	}
}

func newToken(name string) *oauth2.Token {
	return &oauth2.Token{AccessToken: "access-" + name, RefreshToken: "refresh-" + name, TokenType: "Bearer", Expiry: time.Now().Add(time.Hour)}
}

// fakeGrants answers /me per access token (access-<name> is grant grt_<name>) and records
// revocations.
type fakeGrants struct {
	mu        sync.Mutex
	revoked   []string
	revokeErr bool
}

func (f *fakeGrants) handler(t *testing.T) http.HandlerFunc {
	grant := func(email string, orgs []string, extra ...string) map[string]any {
		return map[string]any{"email": email, "orgs": orgs, "scopes": append(slices.Clone(defaultScopes[2:]), extra...)}
	}
	me := map[string]map[string]any{
		"old":   grant("a@example.com", []string{"org_1", "org_2"}, "org:admin", "terminal"),
		"new":   grant("b@example.com", []string{"org_1"}, "org:admin", "api_tokens:write"),
		"a":     grant("a@example.com", []string{"org_1", "org_2"}, "org:admin", "terminal", "api_tokens:write"),
		"b":     grant("a@example.com", []string{"org_1", "org_2"}, "org:admin", "terminal", "projects:delete"),
		"other": grant("b@example.com", []string{"org_1"}),
	}
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/me":
			name := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer access-")
			g, ok := me[name]
			if !ok {
				w.WriteHeader(401)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"user": map[string]any{"email": g["email"]},
				"grant": map[string]any{"id": "grt_" + name, "scopes": g["scopes"], "org_ids": g["orgs"]}})
		case "/oauth/revoke":
			_ = r.ParseForm()
			f.mu.Lock()
			f.revoked = append(f.revoked, r.Form.Get("token"))
			fail := f.revokeErr
			f.mu.Unlock()
			if fail {
				w.WriteHeader(500)
			}
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	}
}

func (f *fakeGrants) revokedTokens() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.revoked)
}

func TestSignInReplacesTheCurrentSignIn(t *testing.T) {
	for _, tc := range []struct {
		name        string
		savedID     string // "" for credentials saved before grant ids were stored
		revokeFails bool
		wantMsg     string // in the revoke failure message
	}{
		{"grant id saved", "grt_old", false, ""},
		{"legacy credentials", "", false, ""},
		{"revoke fails: the saved id is named", "grt_old", true, "grant grt_old"},
		{"revoke fails: legacy credentials get the generic text", "", true, "the older entry for this device"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeGrants{revokeErr: tc.revokeFails}
			server := testPanel(t, f.handler(t))
			s := store{dir: t.TempDir()}
			saveToken(t, s, server.URL, "access-old", "refresh-old", tc.savedID)
			var out, errOut bytes.Buffer
			flow := func(ctx context.Context, cfg *oauth2.Config) (*oauth2.Token, error) {
				for _, want := range []string{"org:admin", "terminal", "api_tokens:write", "deploy"} {
					if !slices.Contains(cfg.Scopes, want) {
						t.Errorf("request lacks %s: %v", want, cfg.Scopes)
					}
				}
				// While the browser is open, other commands still get the current sign-in.
				quick, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				if tok, err := accessToken(quick, s, server.URL, transport()); err != nil || tok != "access-old" {
					t.Errorf("accessToken during the flow: %q, %v", tok, err)
				}
				// A command rotates the refresh token meanwhile (keeping the grant id); the
				// switch must revoke that one.
				saveToken(t, s, server.URL, "access-old", "refresh-rotated", tc.savedID)
				return newToken("new"), nil
			}
			if err := signIn(context.Background(), s, server.URL, transport(), "api_tokens:write", flow, &out, &errOut); err != nil {
				t.Fatal(err)
			}
			c, err := s.read(server.URL)
			if err != nil || c.Token.AccessToken != "access-new" || c.GrantID != "grt_new" {
				t.Fatalf("saved %+v, %v", c, err)
			}
			if got := f.revokedTokens(); !slices.Equal(got, []string{"refresh-rotated"}) {
				t.Fatalf("revoked %v, want the rotated old token only", got)
			}
			for _, want := range []string{
				"Your current permissions org:admin, terminal are offered again unticked",
				"No longer granted: terminal.",
				"Signed in as b@example.com (was a@example.com).",
				"covers 1 of the 2 organizations",
			} {
				if !strings.Contains(errOut.String(), want) {
					t.Errorf("stderr lacks %q:\n%s", want, errOut.String())
				}
			}
			failed := strings.Contains(errOut.String(), "could not be revoked")
			if failed != tc.revokeFails || tc.wantMsg != "" && !strings.Contains(errOut.String(), tc.wantMsg) {
				t.Errorf("revoke failure reported = %v, want %v with %q:\n%s", failed, tc.revokeFails, tc.wantMsg, errOut.String())
			}
			if tc.savedID == "" && strings.Contains(errOut.String(), "grant grt_") {
				t.Errorf("named a grant id not known to be the revoked one:\n%s", errOut.String())
			}
			if !strings.Contains(out.String(), "as b@example.com") {
				t.Errorf("stdout %q", out.String())
			}
			if strings.Contains(out.String()+errOut.String(), "refresh-") || strings.Contains(out.String()+errOut.String(), "access-") {
				t.Fatal("token leaked")
			}
		})
	}
}

// Two signed-in `berth login --scopes` runs overlap: A finishes while B's browser is open.
// A's switch stands; B discards its own new grant instead of revoking A's.
func TestTwoSignedInScopeLoginsKeepTheWinner(t *testing.T) {
	for _, savedID := range []string{"grt_old", ""} {
		t.Run("saved id "+savedID, func(t *testing.T) {
			f := &fakeGrants{}
			server := testPanel(t, f.handler(t))
			s := store{dir: t.TempDir()}
			saveToken(t, s, server.URL, "access-old", "refresh-old", savedID)
			flowB := func(context.Context, *oauth2.Config) (*oauth2.Token, error) {
				flowA := func(context.Context, *oauth2.Config) (*oauth2.Token, error) { return newToken("a"), nil }
				if err := signIn(context.Background(), s, server.URL, transport(), "api_tokens:write", flowA, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
					t.Errorf("first login: %v", err)
				}
				return newToken("b"), nil
			}
			err := signIn(context.Background(), s, server.URL, transport(), "projects:delete", flowB, &bytes.Buffer{}, &bytes.Buffer{})
			if !errors.Is(err, errSignInChanged) {
				t.Fatalf("second login: %v, want errSignInChanged", err)
			}
			c, err := s.read(server.URL)
			if err != nil || c.Token.RefreshToken != "refresh-a" || c.GrantID != "grt_a" {
				t.Fatalf("saved %+v, %v; want the first login's", c, err)
			}
			if got := f.revokedTokens(); !slices.Equal(got, []string{"refresh-old", "refresh-b"}) {
				t.Fatalf("revoked %v, want the original and the discarded second grant only", got)
			}
		})
	}
}

func TestSignInLeavesASignInChangedElsewhere(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, s store, panel string)
		want   string // refresh token saved afterwards, "" for none
	}{
		{"logged out and in as another account", func(t *testing.T, s store, panel string) {
			_ = removeCredentials(s, panel)
			saveToken(t, s, panel, "access-other", "refresh-other", "grt_other")
		}, "refresh-other"},
		{"logged out", func(t *testing.T, s store, panel string) { _ = removeCredentials(s, panel) }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeGrants{}
			server := testPanel(t, f.handler(t))
			s := store{dir: t.TempDir()}
			saveToken(t, s, server.URL, "access-old", "refresh-old", "grt_old")
			flow := func(context.Context, *oauth2.Config) (*oauth2.Token, error) {
				tc.change(t, s, server.URL)
				return newToken("new"), nil
			}
			if err := signIn(context.Background(), s, server.URL, transport(), "org:admin", flow, &bytes.Buffer{}, &bytes.Buffer{}); !errors.Is(err, errSignInChanged) {
				t.Fatalf("got %v, want errSignInChanged", err)
			}
			c, err := s.read(server.URL)
			switch {
			case tc.want == "" && err == nil:
				t.Fatalf("saved %+v after a logout", c)
			case tc.want != "" && (err != nil || c.Token.RefreshToken != tc.want):
				t.Fatalf("saved %+v, %v; want %s kept", c, err, tc.want)
			}
			if got := f.revokedTokens(); !slices.Equal(got, []string{"refresh-new"}) {
				t.Fatalf("revoked %v, want only the discarded new grant", got)
			}
		})
	}
}

func TestSignInKeepsTheCurrentSignInWhenTheFlowFails(t *testing.T) {
	f := &fakeGrants{}
	server := testPanel(t, f.handler(t))
	s := store{dir: t.TempDir()}
	saveToken(t, s, server.URL, "access-old", "refresh-old", "grt_old")
	flow := func(context.Context, *oauth2.Config) (*oauth2.Token, error) { return nil, errLoginDenied }
	if err := signIn(context.Background(), s, server.URL, transport(), "org:admin", flow, &bytes.Buffer{}, &bytes.Buffer{}); !errors.Is(err, errLoginDenied) {
		t.Fatalf("got %v", err)
	}
	if c, err := s.read(server.URL); err != nil || c.Token.RefreshToken != "refresh-old" || len(f.revokedTokens()) != 0 {
		t.Fatalf("current sign-in changed: %v %v, revoked %v", c, err, f.revokedTokens())
	}
}

func TestSignInWarnsWhenCurrentPermissionsAreUnknown(t *testing.T) {
	f := &fakeGrants{}
	server := testPanel(t, f.handler(t))
	s := store{dir: t.TempDir()}
	saveToken(t, s, server.URL, "access-unknown", "refresh-unknown", "")
	var errOut bytes.Buffer
	flow := func(context.Context, *oauth2.Config) (*oauth2.Token, error) { return nil, errLoginExpired }
	_ = signIn(context.Background(), s, server.URL, transport(), "org:admin", flow, &bytes.Buffer{}, &errOut)
	if !strings.Contains(errOut.String(), "Could not read your current permissions") {
		t.Fatalf("no warning:\n%s", errOut.String())
	}
}

func TestSignInRefusesToOverwriteAConcurrentLogin(t *testing.T) {
	f := &fakeGrants{}
	server := testPanel(t, f.handler(t))
	s := store{dir: t.TempDir()}
	flow := func(context.Context, *oauth2.Config) (*oauth2.Token, error) {
		saveToken(t, s, server.URL, "access-old", "refresh-other", "grt_old") // another berth login won the race
		return newToken("new"), nil
	}
	if err := signIn(context.Background(), s, server.URL, transport(), "", flow, &bytes.Buffer{}, &bytes.Buffer{}); !errors.Is(err, errSignInChanged) {
		t.Fatalf("got %v, want errSignInChanged", err)
	}
	if c, _ := s.read(server.URL); c == nil || c.Token.RefreshToken != "refresh-other" {
		t.Fatal("concurrent login replaced")
	}
	if got := f.revokedTokens(); !slices.Equal(got, []string{"refresh-new"}) {
		t.Fatalf("revoked %v, want the discarded new grant", got)
	}
}
