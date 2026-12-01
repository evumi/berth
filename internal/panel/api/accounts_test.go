package api

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
)

type accountLinkTest struct {
	URL        string          `json:"url"`
	Delivery   string          `json:"delivery"`
	Invitation core.Invitation `json:"invitation"`
}

func linkInput(t *testing.T, link string) map[string]string {
	t.Helper()
	u, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	q, err := url.ParseQuery(u.Fragment)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{"org": q.Get("org"), "token": q.Get("token")}
}
func TestInvitationsLifecycle(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	owner := w.owner
	public := h.client()
	path := "/orgs/" + w.orgA + "/invitations"
	var link accountLinkTest
	owner.must(201, "POST", path, map[string]any{"email": "New@Example.com", "role": "member", "send_email": true}, &link)
	if link.Delivery != "failed" {
		t.Fatal("unconfigured mail should be reported as failed")
	}
	in := linkInput(t, link.URL)
	if strings.Contains(string(h.rawDB()), in["token"]) {
		t.Fatal("plaintext invitation token stored")
	}
	var info struct {
		Email    string `json:"email"`
		Existing bool   `json:"existing_user"`
	}
	public.must(200, "POST", "/auth/invitations/inspect", in, &info)
	if info.Email != "new@example.com" || info.Existing {
		t.Fatalf("bad inspection: %+v", info)
	}
	owner.must(409, "POST", path, map[string]any{"email": "new@example.com", "role": "viewer"}, nil)
	in["name"] = "Invited developer"
	in["password"] = "invited password 2026"
	public.must(200, "POST", "/auth/invitations/accept", in, nil)
	public.must(404, "POST", "/auth/invitations/accept", in, nil)
	var me struct {
		User core.User `json:"user"`
		Orgs []orgRole `json:"orgs"`
	}
	public.must(200, "GET", "/me", nil, &me)
	if len(me.Orgs) != 1 || me.Orgs[0].Role != core.RoleMember || me.Orgs[0].Org.ID != w.orgA {
		t.Fatalf("wrong membership %+v", me)
	}
	public.must(403, "GET", path, nil, nil)
	public.must(403, "GET", "/platform/accounts", nil, nil)
	public.must(403, "GET", "/platform/accounts/users", nil, nil)
	public.must(403, "PUT", "/platform/mail", map[string]any{}, nil)
	owner.must(201, "POST", path, map[string]any{"email": "rotate@example.com", "role": "viewer"}, &link)
	old := linkInput(t, link.URL)
	owner.must(201, "POST", path+"/"+link.Invitation.ID+"/renew", map[string]bool{"send_email": false}, &link)
	public.must(404, "POST", "/auth/invitations/inspect", old, nil)
	current := linkInput(t, link.URL)
	public.must(200, "POST", "/auth/invitations/inspect", current, nil)
	owner.must(204, "DELETE", path+"/"+link.Invitation.ID, nil, nil)
	public.must(404, "POST", "/auth/invitations/inspect", current, nil)
	owner.must(404, "POST", path+"/"+link.Invitation.ID+"/renew", map[string]bool{}, nil)
}
func TestInvitationExistingAccountAndTenantBoundary(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	user := h.createUser("existing@example.com", "original password")
	c := h.login(user.Email, "original password")
	var org core.Org
	c.must(201, "POST", "/orgs", map[string]string{"name": "Other team"}, &org)
	var link accountLinkTest
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/invitations", map[string]string{"email": user.Email, "role": "viewer"}, &link)
	c.must(404, "DELETE", "/orgs/"+org.ID+"/invitations/"+link.Invitation.ID, nil, nil)
	c.must(404, "POST", "/orgs/"+org.ID+"/invitations/"+link.Invitation.ID+"/renew", map[string]bool{}, nil)
	in := linkInput(t, link.URL)
	in["password"] = "replacement password"
	in["name"] = "Replacement"
	anon := h.client()
	anon.must(401, "POST", "/auth/invitations/accept", in, nil)
	in["password"] = "original password"
	anon.must(200, "POST", "/auth/invitations/accept", in, nil)
	unchanged, err := h.db.System().UserByID(context.Background(), user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if unchanged.PasswordHash != user.PasswordHash || unchanged.Name != user.Name {
		t.Fatal("invite modified existing account")
	}
}
func TestRegistrationPolicyAndAdminCSRF(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	anon := h.client()
	body := map[string]string{"email": "signup@example.com", "password": "registration password", "name": "Registered user", "org_name": "Registered team"}
	anon.must(403, "POST", "/auth/register", body, nil)
	w.owner.noCSRF = true
	w.owner.must(403, "PATCH", "/platform/accounts", map[string]bool{"allow_registration": true}, nil)
	w.owner.noCSRF = false
	w.owner.must(200, "PATCH", "/platform/accounts", map[string]bool{"allow_registration": true}, nil)
	var p accountPolicy
	anon.must(200, "GET", "/auth/registration", nil, &p)
	if !p.AllowRegistration {
		t.Fatal("policy not saved")
	}
	body["org_slug"] = "admin"
	anon.must(422, "POST", "/auth/register", body, nil)
	body["org_slug"] = "signup99"
	var registered struct {
		Org core.Org `json:"org"`
	}
	anon.must(201, "POST", "/auth/register", body, &registered)
	if registered.Org.Slug != "signup99" {
		t.Fatalf("registration namespace %q", registered.Org.Slug)
	}
	var me struct {
		Admin bool `json:"platform_admin"`
	}
	anon.must(200, "GET", "/me", nil, &me)
	if me.Admin {
		t.Fatal("registration granted platform admin")
	}
	anon.must(403, "POST", "/platform/mail/test", nil, nil)
	w.owner.must(200, "PATCH", "/platform/accounts", map[string]bool{"allow_registration": false}, nil)
	body["email"] = "blocked@example.com"
	h.client().must(403, "POST", "/auth/register", body, nil)
}
func TestPasswordResetRevokesSessionsAndOldLinks(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	u := h.createUser("reset@example.com", "old password")
	session1 := h.login(u.Email, "old password")
	session2 := h.login(u.Email, "old password")
	path := "/platform/accounts/users/" + u.ID + "/reset-password"
	var first, second accountLinkTest
	w.owner.must(201, "POST", path, map[string]bool{}, &first)
	w.owner.must(201, "POST", path, map[string]bool{}, &second)
	anon := h.client()
	in := linkInput(t, first.URL)
	in["password"] = "new password"
	delete(in, "org")
	anon.must(404, "POST", "/auth/reset-password", in, nil)
	in = linkInput(t, second.URL)
	delete(in, "org")
	in["password"] = "new password"
	if strings.Contains(string(h.rawDB()), in["token"]) {
		t.Fatal("plaintext reset token stored")
	}
	anon.must(204, "POST", "/auth/reset-password", in, nil)
	anon.must(404, "POST", "/auth/reset-password", in, nil)
	session1.must(401, "GET", "/me", nil, nil)
	session2.must(401, "GET", "/me", nil, nil)
	anon.must(401, "POST", "/auth/login", map[string]string{"email": u.Email, "password": "old password"}, nil)
	anon.must(200, "POST", "/auth/login", map[string]string{"email": u.Email, "password": "new password"}, nil)
	// Expired reset tokens cannot change the password.
	token, hash := auth.NewToken()
	if err := h.db.System().PutPasswordReset(context.Background(), u.ID, hash, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	anon.must(404, "POST", "/auth/reset-password", map[string]string{"token": token, "password": "another password"}, nil)
}
func TestAccountSecretsAndRateLimits(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	secret := "re_test_only_account_key_123456789"
	input := map[string]any{"enabled": true, "provider": "resend", "from": "Berth <team@example.com>", "reply_to": "reply@example.com", "api_key": secret}
	w.owner.must(200, "PUT", "/platform/mail", input, nil)
	r := w.owner.must(200, "GET", "/platform/mail", nil, nil)
	if !strings.Contains(string(r.body), `"key_set":true`) || h.rec.contains(secret) || strings.Contains(string(h.rawDB()), secret) {
		t.Fatal("mail key leaked or was not saved")
	}
	delete(input, "api_key")
	w.owner.must(200, "PUT", "/platform/mail", input, nil)
	input["provider"] = "smtp"
	w.owner.must(422, "PUT", "/platform/mail", input, nil)
	input["provider"] = "resend"
	input["api_key"] = ""
	w.owner.must(422, "PUT", "/platform/mail", input, nil)
	input["enabled"] = false
	w.owner.must(200, "PUT", "/platform/mail", input, nil)
	anon := h.client()
	for range 10 {
		anon.must(404, "POST", "/auth/reset-password", map[string]string{"token": "invalid", "password": "long password"}, nil)
	}
	anon.must(429, "POST", "/auth/reset-password", map[string]string{"token": "invalid", "password": "long password"}, nil)
}

func TestInvitationExpiryAndConcurrentAcceptance(t *testing.T) {
	h := newHarness(t)
	w := setupWorld(t, h)
	path := "/orgs/" + w.orgA + "/invitations"
	var link accountLinkTest
	w.owner.must(201, "POST", path, map[string]string{"email": "racing@example.com", "role": "member"}, &link)
	in := linkInput(t, link.URL)
	in["name"] = "Concurrent invite"
	in["password"] = "concurrent password"
	statuses := make(chan int, 2)
	for range 2 {
		go func() { statuses <- h.client().do("POST", "/auth/invitations/accept", in).status }()
	}
	a, b := <-statuses, <-statuses
	if !((a == 200 && b == 404) || (a == 404 && b == 200)) {
		t.Fatalf("token accepted more than once: %d %d", a, b)
	}
	w.owner.must(201, "POST", path, map[string]string{"email": "expired@example.com", "role": "viewer"}, &link)
	token, hash := auth.NewToken()
	if err := h.db.Org(w.orgA).RotateInvitation(context.Background(), link.Invitation.ID, hash, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	h.client().must(404, "POST", "/auth/invitations/inspect", map[string]string{"org": w.orgA, "token": token}, nil)
	var list struct {
		Items []core.Invitation `json:"items"`
	}
	w.owner.must(200, "GET", path, nil, &list)
	if len(list.Items) != 1 || list.Items[0].Status != "expired" {
		t.Fatalf("expired invite not labeled: %+v", list)
	}
	w.owner.must(201, "POST", path+"/"+link.Invitation.ID+"/renew", map[string]bool{}, &link)
	h.client().must(200, "POST", "/auth/invitations/inspect", linkInput(t, link.URL), nil)
}

func TestLoginCannotRecreateSessionAfterPasswordReset(t *testing.T) {
	h := newHarness(t)
	setupWorld(t, h)
	stale := h.createUser("stale-login@example.com", "old verified password")
	token, hash := auth.NewToken()
	if err := h.db.System().PutPasswordReset(context.Background(), stale.ID, hash, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	h.client().must(204, "POST", "/auth/reset-password", map[string]string{"token": token, "password": "new reset password"}, nil)
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/api/v1/auth/login", nil)
	if err := h.s.startSession(w, r, stale); err != errBadLogin {
		t.Fatalf("stale password created session: %v", err)
	}
	if len(w.Result().Cookies()) != 0 {
		t.Fatal("stale login set cookies")
	}
}

type accountMailTransport func(*http.Request) (*http.Response, error)

func (f accountMailTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestAccountEmailUsesConfiguredOriginAndTestRecipient(t *testing.T) {
	h := newHarness(t, func(d *Deps) { d.PanelOrigin = "https://panel.example.com" })
	w := setupWorld(t, h)
	w.owner.must(200, "PUT", "/platform/mail", map[string]any{"enabled": true, "provider": "resend", "from": "team@example.com", "api_key": "re_test_only_delivery_key"}, nil)
	var recipient, body string
	h.s.d.Mail.Client = &http.Client{Transport: accountMailTransport(func(r *http.Request) (*http.Response, error) {
		var payload struct {
			To   []string `json:"to"`
			Text string   `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		recipient = payload.To[0]
		body = payload.Text
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":"local-test-only"}`)), Header: make(http.Header)}, nil
	})}
	w.owner.must(204, "POST", "/platform/mail/test", nil, nil)
	if recipient != "owner@example.com" {
		t.Fatal("test email did not target current admin")
	}
	var link accountLinkTest
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/invitations", map[string]any{"email": "mail-recipient@example.com", "role": "viewer", "send_email": true}, &link)
	if link.Delivery != "sent" || recipient != "mail-recipient@example.com" || !strings.HasPrefix(link.URL, "https://panel.example.com/invite#") || !strings.Contains(body, link.URL) {
		t.Fatal("email did not contain expected invitation URL")
	}
}

func TestPlatformSMTPMailSettingsAndTestEndpoint(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	received := make(chan string, 2)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				say := func(s string) { _, _ = c.Write([]byte(s + "\r\n")) }
				say("220 test ESMTP")
				var rcpt string
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					u := strings.ToUpper(strings.TrimSpace(line))
					switch {
					case strings.HasPrefix(u, "EHLO"), strings.HasPrefix(u, "HELO"):
						say("250 test")
					case strings.HasPrefix(u, "AUTH"):
						say("235 ok")
					case strings.HasPrefix(u, "MAIL FROM"):
						say("250 ok")
					case strings.HasPrefix(u, "RCPT TO"):
						rcpt = strings.TrimSpace(line)
						say("250 ok")
					case u == "DATA":
						say("354 data")
						for {
							l, err := r.ReadString('\n')
							if err != nil || l == ".\r\n" {
								break
							}
						}
						say("250 queued")
						received <- rcpt
					case u == "QUIT":
						say("221 bye")
						return
					default:
						say("250 ok")
					}
				}
			}(c)
		}
	}()

	h := newHarness(t)
	h.s.d.Mail.AllowPrivateHosts = []string{"127.0.0.1"}
	w := setupWorld(t, h)

	secret := "smtp_test_only_secret_987654"
	// Private host not allowlisted is rejected.
	w.owner.must(422, "PUT", "/platform/mail", map[string]any{
		"enabled": true, "provider": "smtp", "from": "Berth <ops@example.com>",
		"smtp": map[string]any{"host": "10.0.0.2", "port": 587, "tls_mode": "starttls"},
	}, nil)

	// Allowlisted private host with tls_mode=none and auth succeeds.
	w.owner.must(200, "PUT", "/platform/mail", map[string]any{
		"enabled": true, "provider": "smtp", "from": "Berth <ops@example.com>", "reply_to": "reply@example.com",
		"smtp": map[string]any{"host": "127.0.0.1", "port": port, "tls_mode": "none", "username": "mailer", "password": secret},
	}, nil)

	r := w.owner.must(200, "GET", "/platform/mail", nil, nil)
	if !strings.Contains(string(r.body), `"provider":"smtp"`) || !strings.Contains(string(r.body), `"password_set":true`) || h.rec.contains(secret) || strings.Contains(string(h.rawDB()), secret) {
		t.Fatalf("SMTP password leaked or not saved: %s", r.body)
	}

	// Host change without re-entering password is rejected.
	w.owner.must(422, "PUT", "/platform/mail", map[string]any{
		"enabled": true, "provider": "smtp", "from": "Berth <ops@example.com>",
		"smtp": map[string]any{"host": "smtp.example.org", "port": 587, "tls_mode": "starttls", "username": "mailer"},
	}, nil)

	// Test mail delivers over SMTP to the authenticated admin.
	w.owner.must(204, "POST", "/platform/mail/test", nil, nil)
	select {
	case rcpt := <-received:
		if !strings.Contains(rcpt, "owner@example.com") {
			t.Fatalf("unexpected recipient: %q", rcpt)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for SMTP test mail")
	}
}
