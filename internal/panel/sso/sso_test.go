package sso_test

import (
	"context"
	"crypto/rand"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/sso"
	"github.com/evumi/berth/internal/panel/sso/ssotest"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

func newService(t *testing.T) (*sso.Service, *ssotest.Provider) {
	t.Helper()
	db, err := sqlite.Open(testDBPath(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	kek := make([]byte, 32)
	rand.Read(kek)
	box, err := secrets.New(kek, db.System())
	if err != nil {
		t.Fatal(err)
	}
	fake := ssotest.New()
	t.Cleanup(fake.Close)
	s := sso.New(db, box)
	s.Client = fake.Client()
	return s, fake
}

//go:fix inline
func ptr(s string) *string { return new(s) }

func TestSaveValidation(t *testing.T) {
	s, fake := newService(t)
	ctx := context.Background()
	cases := []struct {
		name, provider, field string
		in                    sso.Input
	}{
		{"unknown provider", "github", "", sso.Input{}},
		{"http issuer", sso.OIDC, "issuer", sso.Input{Enabled: true, Issuer: "http://idp.example.com", ClientID: "c", ClientSecret: new("s3cret-value"), DisplayName: "Corp"}},
		{"issuer with query", sso.OIDC, "issuer", sso.Input{Enabled: true, Issuer: fake.URL + "?x=1", ClientID: "c", ClientSecret: new("s3cret-value"), DisplayName: "Corp"}},
		{"no display name", sso.OIDC, "display_name", sso.Input{Issuer: fake.URL, ClientID: "c"}},
		{"enable without client id", sso.Google, "client_id", sso.Input{Enabled: true, ClientSecret: new("s3cret-value")}},
		{"enable without secret", sso.OIDC, "client_secret", sso.Input{Enabled: true, Issuer: fake.URL, ClientID: "c", DisplayName: "Corp"}},
		{"secret with spaces", sso.OIDC, "client_secret", sso.Input{Issuer: fake.URL, ClientID: "c", DisplayName: "Corp", ClientSecret: new("a b")}},
		{"bad scope", sso.OIDC, "scopes", sso.Input{Issuer: fake.URL, ClientID: "c", DisplayName: "Corp", Scopes: []string{"email", "x y"}}},
		{"unreachable issuer", sso.OIDC, "issuer", sso.Input{Enabled: true, Issuer: "https://127.0.0.1:1", ClientID: "c", ClientSecret: new("s3cret-value"), DisplayName: "Corp"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.Save(ctx, tc.provider, tc.in)
			if tc.field == "" {
				if !errors.Is(err, core.ErrNotFound) {
					t.Fatalf("err = %v, want not found", err)
				}
				return
			}
			var ie *sso.ErrInvalid
			if !errors.As(err, &ie) || ie.Field != tc.field {
				t.Fatalf("err = %v, want invalid %s", err, tc.field)
			}
		})
	}
}

func TestSaveKeepsSecretSealed(t *testing.T) {
	s, fake := newService(t)
	ctx := context.Background()
	v, err := s.Save(ctx, sso.OIDC, sso.Input{Enabled: true, Issuer: " " + fake.URL + " ", ClientID: fake.ClientID, ClientSecret: new(fake.ClientSecret),
		DisplayName: "Corp SSO", Scopes: []string{"email", "profile", "email"}})
	if err != nil {
		t.Fatal(err)
	}
	if !v.SecretSet || v.SecretLast4 != "1234" || v.Issuer != fake.URL || strings.Join(v.Scopes, " ") != "openid email profile" {
		t.Fatalf("view = %+v", v)
	}
	// nil keeps the secret, a new display name is saved.
	v, err = s.Save(ctx, sso.OIDC, sso.Input{Enabled: true, Issuer: fake.URL, ClientID: fake.ClientID, DisplayName: "Corp"})
	if err != nil || !v.SecretSet || v.DisplayName != "Corp" {
		t.Fatalf("keep secret: %+v %v", v, err)
	}
	list, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range list {
		if strings.Contains(p.SecretLast4+p.ClientID+p.Issuer, fake.ClientSecret) {
			t.Fatal("secret leaked into the view")
		}
	}
	if got, _ := s.Enabled(ctx); len(got) != 1 || got[0].ID != sso.OIDC || got[0].Name != "Corp" {
		t.Fatalf("enabled = %+v", got)
	}
	// Google's issuer and name are fixed whatever the input says.
	g, err := s.Save(ctx, sso.Google, sso.Input{Issuer: "https://evil.example.com", DisplayName: "Evil", ClientID: "g"})
	if err != nil || g.Issuer != sso.GoogleIssuer || g.DisplayName != "Google" || g.Enabled {
		t.Fatalf("google = %+v %v", g, err)
	}
}

func TestValidateIssuer(t *testing.T) {
	cases := []struct {
		in, want string
		ok       bool
	}{
		{" https://tenant.auth0.com/ ", "https://tenant.auth0.com/", true},
		{"https://login.example.com/realms/corp", "https://login.example.com/realms/corp", true},
		{"http://localhost:8080/realms/dev", "http://localhost:8080/realms/dev", true},
		{"http://127.0.0.1:5556/dex", "http://127.0.0.1:5556/dex", true},
		{"http://idp.example.com", "", false},
		{"http://localhost.example.com", "", false},
		{"https://idp.example.com/?", "", false},
		{"https://user@idp.example.com", "", false},
		{"https://idp.example.com#x", "", false},
		{"ftp://idp.example.com", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		got, err := sso.ValidateIssuer(tc.in)
		if tc.ok != (err == nil) || got != tc.want {
			t.Errorf("ValidateIssuer(%q) = %q, %v", tc.in, got, err)
		}
	}
}

// An issuer whose discovery document names it with a trailing slash (Auth0 does) must be
// saved exactly so, and sign-in must work with it.
func TestIssuerWithTrailingSlash(t *testing.T) {
	s, fake := newService(t)
	fake.Set(func(p *ssotest.Provider) { p.DiscoveryIssuer = p.URL + "/" })
	ctx := context.Background()
	in := sso.Input{Enabled: true, Issuer: fake.URL, ClientID: fake.ClientID, ClientSecret: new(fake.ClientSecret), DisplayName: "Corp"}
	var ie *sso.ErrInvalid
	if _, err := s.Save(ctx, sso.OIDC, in); !errors.As(err, &ie) || ie.Field != "issuer" {
		t.Fatalf("issuer without the slash: err = %v, want invalid issuer", err)
	}
	in.Issuer = fake.URL + "/"
	v, err := s.Save(ctx, sso.OIDC, in)
	if err != nil || v.Issuer != fake.URL+"/" {
		t.Fatalf("save = %+v, %v", v, err)
	}
	code, verifier := flow(t, s, fake, "nonce-1")
	c, err := s.Finish(ctx, sso.OIDC, "https://panel.example.com/cb", code, verifier, "nonce-1")
	if err != nil || c.Issuer != fake.URL+"/" || c.Subject != "sub-1" {
		t.Fatalf("claims %+v err %v", c, err)
	}
}

// Google's ID tokens may name the issuer without the scheme; the identity key is the
// configured issuer either way, so one Google account never becomes two identities.
func TestGoogleIssuerAliasKeepsKey(t *testing.T) {
	s, fake := newService(t)
	fake.Set(func(p *ssotest.Provider) { p.DiscoveryIssuer = sso.GoogleIssuer; p.Issuer = "accounts.google.com" })
	// Every connection goes to the fake, which also serves a certificate for example.com.
	c := fake.Client()
	tr := c.Transport.(*http.Transport).Clone()
	addr := fake.Listener.Addr().String()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	tr.TLSClientConfig.ServerName = "example.com"
	c.Transport = tr
	s.Client = c
	ctx := context.Background()
	if _, err := s.Save(ctx, sso.Google, sso.Input{Enabled: true, ClientID: fake.ClientID, ClientSecret: new(fake.ClientSecret)}); err != nil {
		t.Fatal(err)
	}
	st, err := s.Begin(ctx, sso.Google, "https://panel.example.com/cb", "state-1", "nonce-1")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(st.URL)
	u.Scheme, u.Host = "https", strings.TrimPrefix(fake.URL, "https://")
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := c.Get(u.String())
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	loc, _ := url.Parse(res.Header.Get("Location"))
	claims, err := s.Finish(ctx, sso.Google, "https://panel.example.com/cb", loc.Query().Get("code"), st.Verifier, "nonce-1")
	if err != nil || claims.Issuer != sso.GoogleIssuer {
		t.Fatalf("claims %+v err %v", claims, err)
	}
}

// flow runs the authorization request against the fake and returns the code.
func flow(t *testing.T, s *sso.Service, fake *ssotest.Provider, nonce string) (code, verifier string) {
	t.Helper()
	st, err := s.Begin(context.Background(), sso.OIDC, "https://panel.example.com/cb", "state-1", nonce)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(st.URL)
	q := u.Query()
	if q.Get("state") != "state-1" || q.Get("nonce") != nonce || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" ||
		!strings.Contains(q.Get("scope"), "openid") {
		t.Fatalf("authorize url %s", st.URL)
	}
	c := fake.Client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := c.Get(st.URL)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	loc, _ := url.Parse(res.Header.Get("Location"))
	return loc.Query().Get("code"), st.Verifier
}

func TestFinishVerifiesIDToken(t *testing.T) {
	cases := []struct {
		name  string
		knob  func(p *ssotest.Provider)
		nonce string // nonce the panel expects, "" = the one it sent
		bad   bool
		wrong string // verifier override
	}{
		{name: "valid"},
		{name: "issuer mismatch", knob: func(p *ssotest.Provider) { p.Issuer = "https://other.example.com" }, bad: true},
		{name: "audience mismatch", knob: func(p *ssotest.Provider) { p.Audience = "someone-else" }, bad: true},
		{name: "nonce mismatch", knob: func(p *ssotest.Provider) { p.Nonce = "replayed-nonce" }, bad: true},
		{name: "expired", knob: func(p *ssotest.Provider) { p.Expired = true }, bad: true},
		{name: "expected other nonce", nonce: "another", bad: true},
		{name: "pkce verifier mismatch", wrong: "not-the-verifier-not-the-verifier-not-the-verifier", bad: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, fake := newService(t)
			ctx := context.Background()
			if _, err := s.Save(ctx, sso.OIDC, sso.Input{Enabled: true, Issuer: fake.URL, ClientID: fake.ClientID, ClientSecret: new(fake.ClientSecret), DisplayName: "Corp"}); err != nil {
				t.Fatal(err)
			}
			if tc.knob != nil {
				fake.Set(tc.knob)
			}
			code, verifier := flow(t, s, fake, "nonce-1")
			if tc.wrong != "" {
				verifier = tc.wrong
			}
			want := "nonce-1"
			if tc.nonce != "" {
				want = tc.nonce
			}
			c, err := s.Finish(ctx, sso.OIDC, "https://panel.example.com/cb", code, verifier, want)
			if tc.bad {
				if !errors.Is(err, sso.ErrRejected) {
					t.Fatalf("err = %v, want rejected", err)
				}
				return
			}
			if err != nil || c.Subject != "sub-1" || c.Issuer != fake.URL || c.Email != "someone@example.com" || !c.EmailVerified {
				t.Fatalf("claims %+v err %v", c, err)
			}
		})
	}
}

func TestDisabledProviderIsNotConfigured(t *testing.T) {
	s, fake := newService(t)
	ctx := context.Background()
	if _, err := s.Save(ctx, sso.OIDC, sso.Input{Issuer: fake.URL, ClientID: fake.ClientID, ClientSecret: new(fake.ClientSecret), DisplayName: "Corp"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Begin(ctx, sso.OIDC, "https://panel.example.com/cb", "s", "n"); !errors.Is(err, sso.ErrNotConfigured) {
		t.Fatalf("err = %v", err)
	}
	if s.IsEnabled(ctx, sso.OIDC) {
		t.Fatal("disabled provider reported enabled")
	}
}

func TestDefaultClientBlocksPrivateAddressesAndPlaintextRedirects(t *testing.T) {
	db, err := sqlite.Open(testDBPath(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s := sso.New(db, nil)

	// Default client refuses dialing loopback / metadata / private addresses.
	for _, target := range []string{"https://127.0.0.1:443", "https://169.254.169.254", "https://168.63.129.16"} {
		_, err := s.Client.Get(target)
		if err == nil {
			t.Fatalf("expected SSRF guard to refuse %s", target)
		}
	}
	// Redirects to plain HTTP must be refused.
	req, _ := http.NewRequest(http.MethodGet, "http://idp.example.com/callback", nil)
	prev, _ := http.NewRequest(http.MethodGet, "https://idp.example.com/.well-known/openid-configuration", nil)
	if err := s.Client.CheckRedirect(req, []*http.Request{prev}); err == nil {
		t.Fatal("expected CheckRedirect to refuse downgrade to http")
	}
}
