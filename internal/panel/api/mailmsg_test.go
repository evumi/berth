package api

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/mailtmpl"
)

type capturedMail struct{ to, subject, text, html string }

// captureMail points the panel's Resend client at a fake that records every email.
func captureMail(t *testing.T, h *harness) chan capturedMail {
	t.Helper()
	ch := make(chan capturedMail, 16)
	h.s.d.Mail.Client = &http.Client{Transport: accountMailTransport(func(r *http.Request) (*http.Response, error) {
		var p struct {
			To      []string `json:"to"`
			Subject string   `json:"subject"`
			Text    string   `json:"text"`
			HTML    string   `json:"html"`
		}
		_ = json.NewDecoder(r.Body).Decode(&p)
		ch <- capturedMail{p.To[0], p.Subject, p.Text, p.HTML}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":"x"}`)), Header: make(http.Header)}, nil
	})}
	return ch
}

func waitMail(t *testing.T, ch chan capturedMail) capturedMail {
	t.Helper()
	select {
	case m := <-ch:
		if !strings.Contains(m.html, "<html") || !strings.Contains(m.html, "role=\"presentation\"") || m.text == "" {
			t.Fatalf("mail %q lacks html or text", m.subject)
		}
		return m
	case <-time.After(10 * time.Second):
		t.Fatal("no mail sent")
	}
	return capturedMail{}
}

func mustContain(t *testing.T, what, s string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(s, w) {
			t.Errorf("%s missing %q:\n%s", what, w, s)
		}
	}
}

func TestAccountMailsCarryHTMLAndText(t *testing.T) {
	h := newHarness(t, func(d *Deps) { d.PanelOrigin = "https://panel.example.com" })
	w := setupWorld(t, h)
	w.owner.must(200, "PUT", "/platform/mail", map[string]any{"enabled": true, "provider": "resend", "from": "team@example.com", "reply_to": "ops@example.com", "api_key": "re_test_only_delivery_key"}, nil)
	mails := captureMail(t, h)

	// Test email.
	w.owner.must(204, "POST", "/platform/mail/test", nil, nil)
	m := waitMail(t, mails)
	mustContain(t, "test text", m.text, "发件人: team@example.com", "回复地址: ops@example.com", "服务: Resend", "panel.example.com 上的 Berth 面板", "----")
	mustContain(t, "test html", m.html, "team@example.com", "#00b489", "panel.example.com</td>")
	if m.subject != "Berth · 测试邮件 / Test email" || m.to != "owner@example.com" {
		t.Errorf("subject/to %q %q", m.subject, m.to)
	}

	// Invitation, with the inviter and org named and the role in both languages.
	var link accountLinkTest
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/invitations", map[string]any{"email": "guest@example.com", "role": "viewer", "send_email": true}, &link)
	m = waitMail(t, mails)
	mustContain(t, "invite text", m.text, "Owner 邀请你加入 Acme Inc", "「只读」", "as a viewer", "接受邀请: "+link.URL, "Accept invitation: "+link.URL, "链接 7 天内有效")
	mustContain(t, "invite html", m.html, "接受邀请</a>", "Accept invitation</a>")
	if m.subject != "Owner 邀请你加入 Acme Inc / Owner invited you to Acme Inc on Berth" {
		t.Errorf("subject %q", m.subject)
	}

	// Password reset.
	var u struct {
		Items []struct{ ID, Email string } `json:"items"`
	}
	w.owner.must(200, "GET", "/platform/accounts/users", nil, &u)
	var reset accountLinkTest
	w.owner.must(201, "POST", "/platform/accounts/users/"+u.Items[0].ID+"/reset-password", map[string]any{"send_email": true}, &reset)
	m = waitMail(t, mails)
	mustContain(t, "reset text", m.text, "设置新密码: "+reset.URL, u.Items[0].Email, "1 小时内有效，只能用一次", "The link works once, for 1 hour.")
	mustContain(t, "reset html", m.html, "设置新的密码", "Set a new password")
}

func TestInvitationMailEscapesOrgName(t *testing.T) {
	h := newHarness(t, func(d *Deps) { d.PanelOrigin = "https://panel.example.com" })
	w := setupWorld(t, h)
	w.owner.must(200, "PUT", "/platform/mail", map[string]any{"enabled": true, "provider": "resend", "from": "team@example.com", "api_key": "re_test_only_delivery_key"}, nil)
	mails := captureMail(t, h)
	w.owner.must(200, "PATCH", "/orgs/"+w.orgA, map[string]any{"name": `<script>alert("x")</script>`}, nil)
	w.owner.must(201, "POST", "/orgs/"+w.orgA+"/invitations", map[string]any{"email": "guest@example.com", "role": "member", "send_email": true}, nil)
	m := waitMail(t, mails)
	if strings.Contains(m.html, "<script>") || !strings.Contains(m.html, "&lt;script&gt;") {
		t.Fatalf("org name not escaped: %s", m.html)
	}
}

func TestEmailChangeAndPasswordChangeMails(t *testing.T) {
	h := localhostHarness(t, func(d *Deps) { d.PanelOrigin = "http://localhost" })
	c := setupAdmin(t, h, "admin@example.com", "password-1")
	c.must(200, "PUT", "/platform/mail", map[string]any{"enabled": true, "provider": "resend", "from": "team@example.com", "api_key": "re_test_only_delivery_key"}, nil)
	mails := captureMail(t, h)

	c.must(200, "PUT", "/account/email", map[string]string{"email": "new-admin@example.com"}, nil)
	m := waitMail(t, mails)
	if m.to != "admin@example.com" {
		t.Errorf("notice must go to the old address, got %s", m.to)
	}
	mustContain(t, "email text", m.text, "新邮箱: new-admin@example.com", "时间: ", "UTC", "now signs in with new-admin@example.com")
	mustContain(t, "email html", m.html, "new-admin@example.com", "#fff6e5")

	c.must(200, "POST", "/account/password", map[string]any{"current_password": "password-1", "new_password": "new-password-1"}, nil)
	m = waitMail(t, mails)
	mustContain(t, "password text", m.text, "密码已修改", "时间: ", "查看账号安全: http://localhost/o/", "/account?tab=security", "其他设备上的登录已经退出")
	if strings.Contains(m.text, "仍可登录") {
		t.Error("no passkeys or links, so no still-signs-in row")
	}
	mustContain(t, "password html", m.html, "查看账号安全</a>", "#fff6e5")
}

func TestPasswordChangedMailOmitsButtonWithoutOrigin(t *testing.T) {
	m := passwordChangedMail("2026-11-20 21:47 UTC", false, 0, nil, "")
	text, html, err := mailtmpl.Render(m)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text, "查看账号安全") || strings.Contains(html, "<a ") || strings.Contains(text, "已经退出") {
		t.Errorf("unexpected content:\n%s", text)
	}
}

func TestBrowserSummary(t *testing.T) {
	for ua, want := range map[string]string{
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36":                   "Chrome · macOS",
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36 Edg/130.0.0.0":           "Edge · Windows",
		"Mozilla/5.0 (X11; Linux x86_64; rv:132.0) Gecko/20100101 Firefox/132.0":                                                                  "Firefox · Linux",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Mobile/15E148 Safari/604.1": "Safari · iOS",
		"Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Mobile Safari/537.36":                   "Chrome · Android",
		"curl/8.4.0": "",
		"":           "",
	} {
		if got := browserSummary(ua); got != want {
			t.Errorf("%q: got %q want %q", ua, got, want)
		}
	}
}

// With BERTH_EMAIL_SAMPLES set to a directory this writes the rendered HTML of the account
// emails there, for opening in a browser. It is skipped otherwise.
func TestWriteAccountEmailSamples(t *testing.T) {
	dir := os.Getenv("BERTH_EMAIL_SAMPLES")
	if dir == "" {
		t.Skip("BERTH_EMAIL_SAMPLES not set")
	}
	h := newHarness(t, func(d *Deps) { d.PanelOrigin = "https://berth.acme.dev" })
	s := h.s
	when := "2026-11-20 21:47 UTC"
	samples := map[string]mailtmpl.Message{
		"1-login-code":      loginCodeMail("482190", when, "203.0.113.7 · Chrome · macOS"),
		"2-invitation":      invitationMail("mira", "Acme", "member", "https://berth.acme.dev/invite#org=org_x&token=Hk2"),
		"3-password-reset":  passwordResetMail("mira@acme.dev", "https://berth.acme.dev/reset-password#token=p9Q"),
		"4-email-changed":   emailChangedMail("mira.chen@acme.dev", when),
		"5-password-change": passwordChangedMail(when, true, 2, []string{"Google"}, "https://berth.acme.dev/o/org_x/account?tab=security"),
		"7-test-email":      testMail("berth.acme.dev", "noreply@acme.dev", "ops@acme.dev"),
	}
	for name, m := range samples {
		_, html, err := mailtmpl.Render(s.accountMail(m))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".html"), []byte(html), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
