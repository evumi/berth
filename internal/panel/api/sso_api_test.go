package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/sso"
	"github.com/evumi/berth/internal/panel/sso/ssotest"
)

type ssoEnv struct {
	h     *harness
	fake  *ssotest.Provider
	admin *client
}

// newSSOEnv configures the generic OIDC provider against a fake identity provider.
func newSSOEnv(t *testing.T) *ssoEnv {
	t.Helper()
	fake := ssotest.New()
	t.Cleanup(fake.Close)
	var svc *sso.Service
	h := newHarness(t, func(d *Deps) {
		svc = sso.New(d.Store, d.Secrets.(sso.Box))
		svc.Client = fake.Client()
		d.SSO = svc
	})
	e := &ssoEnv{h: h, fake: fake}
	e.admin = e.browser(setupAdmin(t, h, "admin@example.com", "password-1"))
	var v sso.View
	e.admin.must(200, "PUT", "/platform/sso/oidc", map[string]any{"enabled": true, "issuer": fake.URL, "client_id": fake.ClientID,
		"client_secret": fake.ClientSecret, "display_name": "Corp SSO"}, &v)
	if !v.SecretSet || v.SecretLast4 != "1234" {
		t.Fatalf("view = %+v", v)
	}
	if h.rec.contains(fake.ClientSecret) {
		t.Fatal("client secret was sent back")
	}
	return e
}

// browser makes c trust the fake provider's TLS certificate.
func (e *ssoEnv) browser(c *client) *client {
	c.hc.Transport = e.fake.Client().Transport
	return c
}

// signIn runs the sign-in flow in c and returns where the panel finally sends the browser.
func (e *ssoEnv) signIn(t *testing.T, c *client) string {
	t.Helper()
	st, to := c.browse("/auth/sso/oidc/start?next=/o/x/projects")
	if st != 302 || !strings.HasPrefix(to, e.fake.URL+"/authorize") {
		t.Fatalf("start: %d %s", st, to)
	}
	_, cb := c.browse(to)
	_, final := c.browse(cb)
	return final
}

// link binds the fake identity to c's user and returns the final redirect.
func (e *ssoEnv) link(t *testing.T, c *client) string {
	t.Helper()
	var out struct{ URL string }
	c.must(200, "POST", "/account/sso/oidc/link", map[string]string{"return_to": "/o/x/account"}, &out)
	_, cb := c.browse(out.URL)
	_, final := c.browse(cb)
	return final
}

func TestSSOSettingsAdminOnly(t *testing.T) {
	e := newSSOEnv(t)
	e.h.createUser("user@example.com", "password-2")
	u := e.h.login("user@example.com", "password-2")
	if r := u.do("GET", "/platform/sso", nil); r.status != 403 {
		t.Fatalf("non-admin read: %d", r.status)
	}
	if r := u.do("PUT", "/platform/sso/google", map[string]any{"enabled": false}); r.status != 403 {
		t.Fatalf("non-admin write: %d", r.status)
	}
	var got struct {
		Providers    []sso.View        `json:"providers"`
		CallbackURLs map[string]string `json:"callback_urls"`
	}
	r := e.admin.must(200, "GET", "/platform/sso", nil, &got)
	if r.header.Get("Cache-Control") != "no-store" || len(got.Providers) != 2 || !strings.HasSuffix(got.CallbackURLs["oidc"], "/api/v1/auth/sso/oidc/callback") {
		t.Fatalf("settings = %+v", got)
	}
	if strings.Contains(string(r.body), e.fake.ClientSecret) {
		t.Fatal("secret in settings")
	}
	if strings.Contains(string(e.h.rawDB()), e.fake.ClientSecret) {
		t.Fatal("client secret stored in plaintext")
	}
	var m struct {
		SSO []sso.Public `json:"sso"`
	}
	e.h.client().must(200, "GET", "/auth/methods", nil, &m)
	if len(m.SSO) != 1 || m.SSO[0].Name != "Corp SSO" {
		t.Fatalf("methods = %+v", m)
	}
	assertAudit(t, e.h, "platform.sso.update")
}

func TestSSOLinkThenSignIn(t *testing.T) {
	e := newSSOEnv(t)
	if final := e.link(t, e.admin); final != "/o/x/account?sso=linked" {
		t.Fatalf("link: %s", final)
	}
	var sec struct {
		SSO []ssoMethodView `json:"sso"`
	}
	e.admin.must(200, "GET", "/account/security", nil, &sec)
	if len(sec.SSO) != 1 || sec.SSO[0].Linked == nil || sec.SSO[0].Linked.Email != "someone@example.com" {
		t.Fatalf("security = %+v", sec)
	}
	b := e.browser(e.h.client())
	if final := e.signIn(t, b); final != "/o/x/projects" {
		t.Fatalf("sign-in: %s", final)
	}
	var me struct {
		User struct{ Email string } `json:"user"`
	}
	b.must(200, "GET", "/me", nil, &me)
	if me.User.Email != "admin@example.com" {
		t.Fatalf("signed in as %q", me.User.Email)
	}
	assertAudit(t, e.h, "user.sso.link")
	assertAudit(t, e.h, "user.login")

	// The same identity cannot be bound to a second account.
	e.h.createUser("two@example.com", "password-2")
	two := e.browser(e.h.login("two@example.com", "password-2"))
	if final := e.link(t, two); final != "/o/x/account?sso_error=taken" {
		t.Fatalf("second binding: %s", final)
	}
	// Unlinking stops SSO sign-in; the password remains, so it is allowed.
	e.admin.must(204, "DELETE", "/account/sso/oidc", nil, nil)
	if final := e.signIn(t, e.browser(e.h.client())); final != "/login?sso_error=unbound" {
		t.Fatalf("after unlink: %s", final)
	}
	assertAudit(t, e.h, "user.sso.unlink")
}

func TestSSOUnboundIdentityNeverMatchesByEmail(t *testing.T) {
	e := newSSOEnv(t)
	// The provider asserts the admin's own email, verified, but nobody bound this subject.
	e.fake.Set(func(p *ssotest.Provider) { p.Email = "admin@example.com"; p.Subject = "fresh-subject" })
	b := e.browser(e.h.client())
	if final := e.signIn(t, b); final != "/login?sso_error=unbound" {
		t.Fatalf("unbound: %s", final)
	}
	if r := b.do("GET", "/me", nil); r.status != 401 {
		t.Fatalf("signed in by email: %d", r.status)
	}
	n, _ := e.h.db.System().CountUsers(context.Background())
	if n != 1 {
		t.Fatalf("users = %d; SSO must not create accounts", n)
	}
}

func TestSSOCallbackRejections(t *testing.T) {
	cases := []struct {
		name string
		run  func(t *testing.T, e *ssoEnv) string
		want string
	}{
		{"unknown state", func(t *testing.T, e *ssoEnv) string {
			_, to := e.browser(e.h.client()).browse("/auth/sso/oidc/callback?state=forged&code=x")
			return to
		}, "/login?sso_error=expired"},
		{"other browser", func(t *testing.T, e *ssoEnv) string {
			a := e.browser(e.h.client())
			_, to := a.browse("/auth/sso/oidc/start")
			_, cb := a.browse(to)
			_, final := e.browser(e.h.client()).browse(cb) // no binding cookie
			return final
		}, "/login?sso_error=mismatch"},
		{"state replay", func(t *testing.T, e *ssoEnv) string {
			a := e.browser(e.h.client())
			_, to := a.browse("/auth/sso/oidc/start")
			_, cb := a.browse(to)
			a.browse(cb)
			_, final := a.browse(cb)
			return final
		}, "/login?sso_error=expired"},
		{"provider error", func(t *testing.T, e *ssoEnv) string {
			a := e.browser(e.h.client())
			_, to := a.browse("/auth/sso/oidc/start")
			_, cb := a.browse(to)
			_, final := a.browse(strings.Replace(cb, "code=", "error=access_denied&code=", 1))
			return final
		}, "/login?sso_error=cancelled"},
		{"wrong provider path", func(t *testing.T, e *ssoEnv) string {
			a := e.browser(e.h.client())
			_, to := a.browse("/auth/sso/oidc/start")
			_, cb := a.browse(to)
			_, final := a.browse(strings.Replace(cb, "/sso/oidc/", "/sso/google/", 1))
			return final
		}, "/login?sso_error=mismatch"},
		{"issuer mismatch", func(t *testing.T, e *ssoEnv) string {
			e.fake.Set(func(p *ssotest.Provider) { p.Issuer = "https://evil.example.com" })
			return e.signIn(t, e.browser(e.h.client()))
		}, "/login?sso_error=failed"},
		{"audience mismatch", func(t *testing.T, e *ssoEnv) string {
			e.fake.Set(func(p *ssotest.Provider) { p.Audience = "another-client" })
			return e.signIn(t, e.browser(e.h.client()))
		}, "/login?sso_error=failed"},
		{"nonce mismatch", func(t *testing.T, e *ssoEnv) string {
			e.fake.Set(func(p *ssotest.Provider) { p.Nonce = "attacker-nonce" })
			return e.signIn(t, e.browser(e.h.client()))
		}, "/login?sso_error=failed"},
		{"expired token", func(t *testing.T, e *ssoEnv) string {
			e.fake.Set(func(p *ssotest.Provider) { p.Expired = true })
			return e.signIn(t, e.browser(e.h.client()))
		}, "/login?sso_error=failed"},
		{"open redirect next", func(t *testing.T, e *ssoEnv) string {
			e.link(t, e.admin)
			a := e.browser(e.h.client())
			_, to := a.browse("/auth/sso/oidc/start?next=//evil.example.com/x")
			_, cb := a.browse(to)
			_, final := a.browse(cb)
			return final
		}, "/"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newSSOEnv(t)
			if got := tc.run(t, e); got != tc.want {
				t.Fatalf("redirect %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSSOLinkBoundToSession(t *testing.T) {
	e := newSSOEnv(t)
	var out struct{ URL string }
	e.admin.must(200, "POST", "/account/sso/oidc/link", map[string]string{"return_to": "/o/x/account"}, &out)
	_, cb := e.admin.browse(out.URL)
	// The admin signs out and someone else signs in in the same browser before the callback.
	e.admin.must(204, "POST", "/auth/logout", nil, nil)
	e.h.createUser("other@example.com", "password-2")
	e.admin.must(200, "POST", "/auth/login", map[string]string{"email": "other@example.com", "password": "password-2"}, nil)
	if _, final := e.admin.browse(cb); final != "/o/x/account?sso_error=mismatch" {
		t.Fatalf("link finished for another session: %s", final)
	}
	if _, err := e.h.db.System().SSOIdentityBySubject(context.Background(), "oidc", e.fake.URL, "sub-1"); err == nil {
		t.Fatal("identity bound")
	}
}

func TestSSOStartUnconfigured(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	if st, to := c.browse("/auth/sso/google/start"); st != http.StatusFound || to != "/login?sso_error=unavailable" {
		t.Fatalf("unconfigured start: %d %s", st, to)
	}
	if st, to := c.browse("/auth/sso/github/start"); st != http.StatusFound || to != "/login?sso_error=unavailable" {
		t.Fatalf("unknown provider: %d %s", st, to)
	}
}

// Link/unlink cycles and cancelled attempts are not failed logins: many of them from one
// address (a NAT) must not lock anyone out of SSO sign-in.
func TestSSOCallbackNotLockedOutByLinksOrCancels(t *testing.T) {
	e := newSSOEnv(t)
	for i := 0; i < 8; i++ {
		if final := e.link(t, e.admin); final != "/o/x/account?sso=linked" {
			t.Fatalf("link %d: %s", i, final)
		}
		e.admin.must(204, "DELETE", "/account/sso/oidc", nil, nil)
	}
	for i := 0; i < 8; i++ {
		a := e.browser(e.h.client())
		_, to := a.browse("/auth/sso/oidc/start")
		_, cb := a.browse(to)
		if _, final := a.browse(strings.Replace(cb, "code=", "error=access_denied&code=", 1)); final != "/login?sso_error=cancelled" {
			t.Fatalf("cancel %d: %s", i, final)
		}
	}
	e.link(t, e.admin)
	// Successful sign-ins are charged once, to the account, and reset it.
	for i := 0; i < 12; i++ {
		if final := e.signIn(t, e.browser(e.h.client())); final != "/o/x/projects" {
			t.Fatalf("sign-in %d: %s", i, final)
		}
	}
}

// Callbacks are still bounded per client.
func TestSSOCallbackLimitedPerClient(t *testing.T) {
	e := newSSOEnv(t)
	e.h.s.flowStarts = revealLimiter{limit: 3, window: time.Minute}
	c := e.browser(e.h.client())
	for i := 0; i < 3; i++ {
		if _, to := c.browse("/auth/sso/oidc/callback?state=forged&code=x"); to != "/login?sso_error=expired" {
			t.Fatalf("callback %d: %s", i, to)
		}
	}
	if _, to := c.browse("/auth/sso/oidc/callback?state=forged&code=x"); to != "/login?sso_error=rate_limited" {
		t.Fatalf("over the limit: %s", to)
	}
}
