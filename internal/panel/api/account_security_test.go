package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/store"
)

type secClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *secClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *secClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// auth11 is just past the step-up window.
const auth11 = auth.StepUpWindow + time.Minute

// setupAdmin runs /setup, so the first org exists and platform audit entries are kept.
func setupAdmin(t *testing.T, h *harness, email, password string) *client {
	t.Helper()
	c := h.client()
	c.must(201, "POST", "/setup", map[string]string{"email": email, "password": password, "name": "Admin", "org_name": "Ops"}, nil)
	return c
}

func assertAudit(t *testing.T, h *harness, action string) {
	t.Helper()
	org, err := h.db.System().FirstOrgID(context.Background())
	if err != nil || org == "" {
		t.Fatalf("no first org: %v", err)
	}
	log, err := h.db.Org(org).AuditLog(context.Background(), 200, store.AuditCursor{})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range log {
		if e.Action == action {
			if strings.Contains(e.Meta, "password") || strings.Contains(e.Meta, "secret") {
				t.Fatalf("audit %s carries a credential: %s", action, e.Meta)
			}
			return
		}
	}
	t.Fatalf("no %s audit entry", action)
}

func TestChangeEmail(t *testing.T) {
	h := newHarness(t)
	c := setupAdmin(t, h, "admin@example.com", "password-1")
	h.createUser("taken@example.com", "password-2")
	cases := []struct {
		name, email string
		status      int
		code        string
	}{
		{"invalid", "not-an-email", 422, "invalid"},
		{"display form", "Admin <x@example.com>", 422, "invalid"},
		{"taken", "taken@example.com", 409, "conflict"},
		{"taken other case", "TAKEN@example.com", 409, "conflict"},
		{"same address", "ADMIN@example.com", 200, ""},
		{"new address", " New@Example.com ", 200, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := c.do("PUT", "/account/email", map[string]string{"email": tc.email})
			if r.status != tc.status || (tc.code != "" && r.errCode() != tc.code) {
				t.Fatalf("status %d %s, want %d %s", r.status, r.body, tc.status, tc.code)
			}
		})
	}
	var me struct {
		User struct{ Email string } `json:"user"`
	}
	c.must(200, "GET", "/me", nil, &me)
	if me.User.Email != "new@example.com" {
		t.Fatalf("email = %q", me.User.Email)
	}
	if r := h.client().do("POST", "/auth/login", map[string]string{"email": "admin@example.com", "password": "password-1"}); r.status != 401 {
		t.Fatalf("old email still signs in: %d", r.status)
	}
	h.login("new@example.com", "password-1")
	// Members lists read the users table, so they show the new address at once.
	var members struct {
		Items []struct {
			User struct {
				Email string `json:"email"`
			} `json:"user"`
		} `json:"items"`
	}
	org, _ := h.db.System().FirstOrgID(context.Background())
	c.must(200, "GET", "/orgs/"+org+"/members", nil, &members)
	if len(members.Items) != 1 || members.Items[0].User.Email != "new@example.com" {
		t.Fatalf("members = %+v", members)
	}
	assertAudit(t, h, "user.email.change")
}

func TestStepUpRequired(t *testing.T) {
	clk := &secClock{t: time.Now().UTC()}
	h := newHarness(t, func(d *Deps) { d.Clock = clk.now })
	c := setupAdmin(t, h, "admin@example.com", "password-1")
	var sec struct {
		ReauthUntil *time.Time `json:"reauth_until"`
	}
	c.must(200, "GET", "/account/security", nil, &sec)
	if sec.ReauthUntil == nil {
		t.Fatal("a fresh sign-in counts as recent authentication")
	}
	clk.add(auth11)
	c.must(200, "GET", "/account/security", nil, &sec)
	if sec.ReauthUntil != nil {
		t.Fatal("reauth window still open")
	}
	sensitive := []struct{ method, path string }{
		{"PUT", "/account/email"},
		{"POST", "/account/passkeys/begin"},
		{"POST", "/account/passkeys/finish"},
		{"DELETE", "/account/passkeys/pky_x"},
		{"POST", "/account/sso/oidc/link"},
		{"DELETE", "/account/sso/google"},
	}
	bodies := map[string]any{"PUT /account/email": map[string]string{"email": "x@example.com"}, "POST /account/passkeys/finish": map[string]string{"flow": "x"}}
	for _, tc := range sensitive {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			r := c.do(tc.method, tc.path, bodies[tc.method+" "+tc.path])
			// SSO linking reports an unconfigured provider first; everything else wants step-up.
			if tc.path == "/account/sso/oidc/link" {
				if r.status != 404 {
					t.Fatalf("link without provider: %d %s", r.status, r.body)
				}
				return
			}
			if r.status != 403 || r.errCode() != codeReauthRequired {
				t.Fatalf("status %d %s, want 403 reauth_required", r.status, r.body)
			}
		})
	}
	if r := c.do("POST", "/account/reauth", map[string]string{"password": "wrong"}); r.status != 422 {
		t.Fatalf("wrong password: %d", r.status)
	}
	c.must(200, "POST", "/account/reauth", map[string]string{"password": "password-1"}, &sec)
	if sec.ReauthUntil == nil || !sec.ReauthUntil.Equal(clk.now().Add(auth.StepUpWindow)) {
		t.Fatalf("reauth_until = %v", sec.ReauthUntil)
	}
	c.must(200, "PUT", "/account/email", map[string]string{"email": "x@example.com"}, nil)
	// Step-up is per session: another browser of the same user is still stale.
	o := h.login("x@example.com", "password-1")
	clk.add(auth11)
	c.must(200, "POST", "/account/reauth", map[string]string{"password": "password-1"}, nil)
	if r := o.do("PUT", "/account/email", map[string]string{"email": "y@example.com"}); r.errCode() != codeReauthRequired {
		t.Fatalf("other session: %d %s", r.status, r.body)
	}
}

func TestStepUpRateLimited(t *testing.T) {
	h := newHarness(t)
	c := setupAdmin(t, h, "admin@example.com", "password-1")
	for i := 0; i < stepUpLimit; i++ {
		c.do("POST", "/account/reauth", map[string]string{"password": "wrong"})
	}
	if r := c.do("POST", "/account/reauth", map[string]string{"password": "password-1"}); r.status != 429 {
		t.Fatalf("status %d, want 429", r.status)
	}
}

func TestChangePassword(t *testing.T) {
	cases := []struct {
		name        string
		body        map[string]any
		status      int
		field       string
		othersAlive bool
	}{
		{name: "wrong current", body: map[string]any{"current_password": "nope", "new_password": "new-password-1"}, status: 422, field: "current_password", othersAlive: true},
		{name: "too short", body: map[string]any{"current_password": "password-1", "new_password": "short"}, status: 422, field: "new_password", othersAlive: true},
		{name: "default signs out others", body: map[string]any{"current_password": "password-1", "new_password": "new-password-1"}, status: 200},
		{name: "keep other sessions", body: map[string]any{"current_password": "password-1", "new_password": "new-password-1", "sign_out_others": false}, status: 200, othersAlive: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			c := setupAdmin(t, h, "admin@example.com", "password-1")
			other := h.login("admin@example.com", "password-1")
			r := c.do("POST", "/account/password", tc.body)
			if r.status != tc.status {
				t.Fatalf("status %d %s", r.status, r.body)
			}
			if tc.field != "" {
				var e errorBody
				r.json(t, &e)
				if e.Error.Field != tc.field {
					t.Fatalf("field = %q", e.Error.Field)
				}
			}
			if got := other.do("GET", "/me", nil).status == 200; got != tc.othersAlive {
				t.Fatalf("other session alive = %v", got)
			}
			c.must(200, "GET", "/me", nil, nil)
			if tc.status != 200 {
				return
			}
			if r := h.client().do("POST", "/auth/login", map[string]string{"email": "admin@example.com", "password": "password-1"}); r.status != 401 {
				t.Fatalf("old password still works: %d", r.status)
			}
			h.login("admin@example.com", "new-password-1")
			assertAudit(t, h, "user.password.change")
		})
	}
}

func TestLastSignInMethodGuard(t *testing.T) {
	h := localhostHarness(t)
	setupAdmin(t, h, "admin@example.com", "password-1")
	u := h.createUser("pk@example.com", "password-2")
	c := h.login("pk@example.com", "password-2")
	a := newAuthenticator(t, h.srv.URL)
	p := registerPasskey(t, c, a, "Only key")
	ctx := context.Background()

	// Password + passkey: the passkey can go.
	c.must(204, "DELETE", "/account/passkeys/"+p.ID, nil, nil)
	if r := c.do("DELETE", "/account/passkeys/"+p.ID, nil); r.status != 404 {
		t.Fatalf("deleted twice: %d", r.status)
	}

	// Without a password, the only passkey cannot be removed.
	a2 := newAuthenticator(t, h.srv.URL)
	p2 := registerPasskey(t, c, a2, "Key 2")
	cur, _ := h.db.System().UserByID(ctx, u.ID)
	if err := h.db.System().ChangePassword(ctx, u.ID, cur.PasswordHash, "", nil, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	r := c.do("DELETE", "/account/passkeys/"+p2.ID, nil)
	if r.status != 409 {
		t.Fatalf("last method removed: %d %s", r.status, r.body)
	}
	// An identity of a disabled provider is not a way to sign in, so it does not count.
	must(t, h.db.System().CreateSSOIdentity(ctx, &store.SSOIdentity{ID: "sid_1", UserID: u.ID, Provider: "oidc", Issuer: "https://idp.example.com", Subject: "s1"}))
	if r := c.do("DELETE", "/account/passkeys/"+p2.ID, nil); r.status != 409 {
		t.Fatalf("disabled identity counted: %d %s", r.status, r.body)
	}
	// ...and can always be unlinked.
	c.must(204, "DELETE", "/account/sso/oidc", nil, nil)

	// A second passkey makes the first removable again.
	a3 := newAuthenticator(t, h.srv.URL)
	registerPasskey(t, c, a3, "Key 3")
	c.must(204, "DELETE", "/account/passkeys/"+p2.ID, nil, nil)
	assertAudit(t, h, "user.passkey.delete")
}

func TestPasskeyRenameAndOwnership(t *testing.T) {
	h := localhostHarness(t)
	h.createUser("a@example.com", "password-1")
	h.createUser("b@example.com", "password-2")
	ca, cb := h.login("a@example.com", "password-1"), h.login("b@example.com", "password-2")
	p := registerPasskey(t, ca, newAuthenticator(t, h.srv.URL), "Key")
	cases := []struct {
		name   string
		c      *client
		body   map[string]string
		status int
	}{
		{"too long", ca, map[string]string{"name": strings.Repeat("x", 65)}, 422},
		{"control character", ca, map[string]string{"name": "a\x07b"}, 422},
		{"other user", cb, map[string]string{"name": "Mine now"}, 404},
		{"rename", ca, map[string]string{"name": "Work laptop"}, 204},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if r := tc.c.do("PATCH", "/account/passkeys/"+p.ID, tc.body); r.status != tc.status {
				t.Fatalf("status %d %s", r.status, r.body)
			}
		})
	}
	if r := cb.do("DELETE", "/account/passkeys/"+p.ID, nil); r.status != 404 {
		t.Fatalf("other user deleted: %d", r.status)
	}
}

func TestSecurityRoutesRefuseBearer(t *testing.T) {
	h := newHarness(t)
	c := h.client()
	c.bearer = "bt_" + strings.Repeat("a", 40)
	for _, p := range []string{"/account/security", "/platform/sso"} {
		if r := c.do("GET", p, nil); r.status < 400 {
			t.Fatalf("%s via bearer: %d", p, r.status)
		}
	}
}

func TestChangeName(t *testing.T) {
	clk := &secClock{t: time.Now().UTC()}
	h := newHarness(t, func(d *Deps) { d.Clock = clk.now })
	c := setupAdmin(t, h, "admin@example.com", "password-1")
	clk.add(auth11) // a display name is not a credential: no step-up
	cases := []struct {
		name, in, want string
		status         int
	}{
		{"empty", "   ", "", 422},
		{"too long", strings.Repeat("名", 101), "", 422},
		{"control character", "Ada\nLovelace", "", 422},
		{"trimmed", "  Ada Lovelace  ", "Ada Lovelace", 200},
		{"unicode", "林小白", "林小白", 200},
		{"same name", "林小白", "林小白", 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out struct {
				User struct{ Name string } `json:"user"`
			}
			r := c.do("PATCH", "/account/profile", map[string]string{"name": tc.in})
			if r.status != tc.status {
				t.Fatalf("status %d %s", r.status, r.body)
			}
			if tc.status == 200 {
				r.json(t, &out)
				if out.User.Name != tc.want {
					t.Fatalf("name = %q", out.User.Name)
				}
			} else if r.errCode() != "invalid" {
				t.Fatalf("code %s", r.errCode())
			}
		})
	}
	var me struct {
		User struct{ Name string } `json:"user"`
	}
	c.must(200, "GET", "/me", nil, &me)
	if me.User.Name != "林小白" {
		t.Fatalf("me.name = %q", me.User.Name)
	}
	assertAudit(t, h, "user.name.change")
	if r := h.client().do("PATCH", "/account/profile", map[string]string{"name": "x"}); r.status != 401 {
		t.Fatalf("anonymous: %d", r.status)
	}
}

// An admin reset is account recovery: a passkey or SSO binding added by whoever held the
// account must not outlive it.
func TestAdminResetRemovesPasskeysAndSSO(t *testing.T) {
	h := localhostHarness(t)
	admin := setupAdmin(t, h, "admin@example.com", "password-1")
	u := h.createUser("victim@example.com", "password-2")
	c := h.login(u.Email, "password-2")
	a := newAuthenticator(t, h.srv.URL)
	registerPasskey(t, c, a, "Attacker key")
	ctx := context.Background()
	handle, err := h.db.System().WebAuthnHandle(ctx, u.ID, []byte("unused"))
	must(t, err)
	must(t, h.db.System().CreateSSOIdentity(ctx, &store.SSOIdentity{ID: "sid_1", UserID: u.ID, Provider: "oidc", Issuer: "https://idp.example.com", Subject: "attacker"}))

	var link accountLinkTest
	admin.must(201, "POST", "/platform/accounts/users/"+u.ID+"/reset-password", map[string]bool{}, &link)
	in := linkInput(t, link.URL)
	delete(in, "org")
	in["password"] = "recovered password"
	h.client().must(204, "POST", "/auth/reset-password", in, nil)

	if keys, _ := h.db.System().Passkeys(ctx, u.ID); len(keys) != 0 {
		t.Fatalf("passkeys survived the reset: %d", len(keys))
	}
	if ids, _ := h.db.System().SSOIdentities(ctx, u.ID); len(ids) != 0 {
		t.Fatalf("sso identities survived the reset: %d", len(ids))
	}
	if _, err := h.db.System().UserByWebAuthnHandle(ctx, handle); err == nil {
		t.Fatal("webauthn handle survived the reset")
	}
	// The old passkey no longer signs in.
	var begin flowResp
	anon := h.client()
	anon.must(200, "POST", "/auth/passkey/begin", nil, &begin)
	if r := anon.do("POST", "/auth/passkey/finish", map[string]any{"flow": begin.Flow, "credential": a.get(t, begin.Options)}); r.status == 200 {
		t.Fatal("passkey signed in after the reset")
	}
	h.login(u.Email, "recovered password")
}

// A self-service password change keeps passkeys and linked accounts (the user is present),
// but says how many remain, in the response and in the notice email.
func TestChangePasswordReportsRemainingMethods(t *testing.T) {
	h := localhostHarness(t)
	c := setupAdmin(t, h, "admin@example.com", "password-1")
	c.must(200, "PUT", "/platform/mail", map[string]any{"enabled": true, "provider": "resend", "from": "team@example.com", "api_key": "re_test_only_delivery_key"}, nil)
	mails := make(chan string, 4)
	h.s.d.Mail.Client = &http.Client{Transport: accountMailTransport(func(r *http.Request) (*http.Response, error) {
		var payload struct {
			Text string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mails <- payload.Text
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":"x"}`)), Header: make(http.Header)}, nil
	})}
	registerPasskey(t, c, newAuthenticator(t, h.srv.URL), "Laptop")
	ctx := context.Background()
	admin, err := h.db.System().UserByEmail(ctx, "admin@example.com")
	must(t, err)
	must(t, h.db.System().CreateSSOIdentity(ctx, &store.SSOIdentity{ID: "sid_1", UserID: admin.ID, Provider: "oidc", Issuer: "https://idp.example.com", Subject: "s"}))

	var out struct {
		SignedOutOthers bool `json:"signed_out_others"`
		Passkeys        *int `json:"passkeys_remaining"`
		Linked          *int `json:"linked_accounts_remaining"`
	}
	c.must(200, "POST", "/account/password", map[string]any{"current_password": "password-1", "new_password": "new-password-1", "sign_out_others": true}, &out)
	if !out.SignedOutOthers || out.Passkeys == nil || *out.Passkeys != 1 || out.Linked == nil || *out.Linked != 1 {
		t.Fatalf("response = %+v", out)
	}
	if keys, _ := h.db.System().Passkeys(ctx, admin.ID); len(keys) != 1 {
		t.Fatal("password change removed the passkey")
	}
	select {
	case body := <-mails:
		if !strings.Contains(body, "1 passkey(s) and 1 linked sign-in account(s)") {
			t.Fatalf("notice does not mention remaining methods: %q", body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no password notice sent")
	}
}

// Changing to an address somebody was invited as would lock the invitee out.
func TestChangeEmailRefusesPendingInvitation(t *testing.T) {
	h := newHarness(t)
	c := setupAdmin(t, h, "admin@example.com", "password-1")
	org, _ := h.db.System().FirstOrgID(context.Background())
	var link accountLinkTest
	c.must(201, "POST", "/orgs/"+org+"/invitations", map[string]string{"email": "invitee@example.com", "role": "member"}, &link)
	r := c.do("PUT", "/account/email", map[string]string{"email": "Invitee@example.com"})
	if r.status != 409 || r.errCode() != "conflict" || !strings.Contains(string(r.body), "already used by another account") {
		t.Fatalf("status %d %s, want 409 conflict", r.status, r.body)
	}
	// An expired invitation no longer reserves the address.
	_, hash := auth.NewToken()
	must(t, h.db.Org(org).RotateInvitation(context.Background(), link.Invitation.ID, hash, time.Now().Add(-time.Hour)))
	c.must(200, "PUT", "/account/email", map[string]string{"email": "invitee@example.com"}, nil)
}
