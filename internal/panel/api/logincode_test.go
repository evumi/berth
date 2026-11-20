package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/auth"
)

var codeInSubject = regexp.MustCompile(`^Berth sign-in code: (\d{6}) / `)

type codeMail struct{ subject, body, html, to string }

type codeEnv struct {
	h     *harness
	mails chan codeMail
	now   *time.Time
	mu    *sync.Mutex
}

func (e *codeEnv) advance(d time.Duration) { e.mu.Lock(); *e.now = e.now.Add(d); e.mu.Unlock() }

// newCodeEnv starts a panel with an owner (owner@example.com) and, when withMail, mail whose
// deliveries land on env.mails.
func newCodeEnv(t *testing.T, withMail bool) *codeEnv {
	t.Helper()
	now := time.Unix(1_800_000_000, 0)
	var mu sync.Mutex
	h := newHarness(t, func(d *Deps) { d.Clock = func() time.Time { mu.Lock(); defer mu.Unlock(); return now } })
	w := setupWorld(t, h)
	e := &codeEnv{h: h, mails: make(chan codeMail, 16), now: &now, mu: &mu}
	if withMail {
		w.owner.must(200, "PUT", "/platform/mail", map[string]any{"enabled": true, "provider": "resend", "from": "team@example.com", "api_key": "re_test_only_delivery_key"}, nil)
		h.s.d.Mail.Client = &http.Client{Transport: accountMailTransport(func(r *http.Request) (*http.Response, error) {
			var p struct {
				To      []string `json:"to"`
				Subject string   `json:"subject"`
				Text    string   `json:"text"`
				HTML    string   `json:"html"`
			}
			_ = json.NewDecoder(r.Body).Decode(&p)
			e.mails <- codeMail{subject: p.Subject, body: p.Text, html: p.HTML, to: p.To[0]}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":"x"}`)), Header: make(http.Header)}, nil
		})}
	}
	return e
}

func (e *codeEnv) code(t *testing.T) string {
	t.Helper()
	select {
	case m := <-e.mails:
		sm := codeInSubject.FindStringSubmatch(m.subject)
		if sm == nil || !strings.Contains(m.body, sm[1]) || !strings.Contains(m.body, "10 minutes") || !strings.Contains(m.body, "10 分钟") ||
			!strings.Contains(m.html, sm[1]) || !strings.Contains(m.html, "<html") || !strings.Contains(m.body, "时间: ") || !strings.Contains(m.body, "来自: ") {
			t.Fatalf("mail %q / %q", m.subject, m.body)
		}
		return sm[1]
	case <-time.After(5 * time.Second):
		t.Fatal("no mail sent")
	}
	return ""
}

func (e *codeEnv) noMail(t *testing.T) {
	t.Helper()
	select {
	case m := <-e.mails:
		t.Fatalf("unexpected mail to %s", m.to)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestSignInMethodsEmailCode(t *testing.T) {
	for _, withMail := range []bool{false, true} {
		e := newCodeEnv(t, withMail)
		var out map[string]any
		e.h.client().must(200, "GET", "/auth/methods", nil, &out)
		if out["email_code"] != withMail {
			t.Fatalf("mail %v: %v", withMail, out)
		}
		if _, ok := out["passkeys"]; !ok {
			t.Fatalf("passkeys missing: %v", out)
		}
	}
}

func TestLoginCodeSend(t *testing.T) {
	t.Run("no mail configured", func(t *testing.T) {
		e := newCodeEnv(t, false)
		if r := e.h.client().do("POST", "/auth/code/send", map[string]string{"email": "owner@example.com"}); r.status != 409 || r.errCode() != "email_code_unavailable" {
			t.Fatalf("%d %s", r.status, r.body)
		}
	})
	t.Run("malformed", func(t *testing.T) {
		e := newCodeEnv(t, true)
		for _, in := range []any{map[string]string{}, map[string]string{"email": "nope"}, map[string]string{"email": "A <a@b.co>"},
			map[string]string{"email": strings.Repeat("a", auth.MaxEmailLen) + "@example.com"}} {
			if r := e.h.client().do("POST", "/auth/code/send", in); r.status != 400 {
				t.Fatalf("%v: %d", in, r.status)
			}
		}
	})
	t.Run("unknown email", func(t *testing.T) {
		e := newCodeEnv(t, true)
		r := e.h.client().do("POST", "/auth/code/send", map[string]string{"email": "nobody@example.com"})
		if r.status != 204 || len(r.body) != 0 {
			t.Fatalf("%d %s", r.status, r.body)
		}
		e.noMail(t)
	})
	t.Run("known email, then resend limit", func(t *testing.T) {
		e := newCodeEnv(t, true)
		c := e.h.client()
		if r := c.do("POST", "/auth/code/send", map[string]string{"email": " Owner@Example.com "}); r.status != 204 {
			t.Fatalf("%d %s", r.status, r.body)
		}
		e.code(t)
		r := c.do("POST", "/auth/code/send", map[string]string{"email": "owner@example.com"})
		if r.status != 429 || r.errCode() != "rate_limited" || r.header.Get("Retry-After") == "" {
			t.Fatalf("%d %s", r.status, r.body)
		}
		// the same limit answers for an address without an account
		c.must(204, "POST", "/auth/code/send", map[string]string{"email": "nobody@example.com"}, nil)
		if r := c.do("POST", "/auth/code/send", map[string]string{"email": "nobody@example.com"}); r.status != 429 {
			t.Fatalf("unknown resend: %d", r.status)
		}
		e.advance(61 * time.Second)
		c.must(204, "POST", "/auth/code/send", map[string]string{"email": "owner@example.com"}, nil)
		e.code(t)
	})
}

func TestLoginCodeVerify(t *testing.T) {
	send := func(t *testing.T, e *codeEnv) string {
		t.Helper()
		e.h.client().must(204, "POST", "/auth/code/send", map[string]string{"email": "owner@example.com"}, nil)
		return e.code(t)
	}
	bad := func(t *testing.T, e *codeEnv, email, code string) {
		t.Helper()
		if r := e.h.client().do("POST", "/auth/code/verify", map[string]string{"email": email, "code": code}); r.status != 401 || r.errCode() != "bad_code" {
			t.Fatalf("%s %s: %d %s", email, code, r.status, r.body)
		}
	}
	other := func(code string) string {
		if code == "000000" {
			return "000001"
		}
		return "000000"
	}
	t.Run("right code signs in once", func(t *testing.T) {
		e := newCodeEnv(t, true)
		code := send(t, e)
		c := e.h.client()
		var out struct {
			User struct{ Email string } `json:"user"`
		}
		c.must(200, "POST", "/auth/code/verify", map[string]string{"email": "Owner@example.com", "code": code}, &out)
		if out.User.Email != "owner@example.com" || c.csrf() == "" {
			t.Fatalf("user %+v csrf %q", out, c.csrf())
		}
		c.must(200, "GET", "/me", nil, nil)
		bad(t, e, "owner@example.com", code)
	})
	t.Run("wrong code", func(t *testing.T) {
		e := newCodeEnv(t, true)
		code := send(t, e)
		bad(t, e, "owner@example.com", other(code))
		e.h.client().must(200, "POST", "/auth/code/verify", map[string]string{"email": "owner@example.com", "code": code}, nil)
	})
	t.Run("five wrong attempts burn the code", func(t *testing.T) {
		e := newCodeEnv(t, true)
		code := send(t, e)
		for range loginCodeMaxMiss {
			bad(t, e, "owner@example.com", other(code))
		}
		bad(t, e, "owner@example.com", code)
	})
	t.Run("expired", func(t *testing.T) {
		e := newCodeEnv(t, true)
		code := send(t, e)
		e.advance(loginCodeTTL + time.Second)
		bad(t, e, "owner@example.com", code)
	})
	t.Run("unknown email", func(t *testing.T) {
		e := newCodeEnv(t, true)
		bad(t, e, "nobody@example.com", "123456")
	})
	t.Run("new send replaces the old code", func(t *testing.T) {
		e := newCodeEnv(t, true)
		first := send(t, e)
		e.advance(61 * time.Second)
		second := send(t, e)
		if first != second {
			bad(t, e, "owner@example.com", first)
			// that miss counted against the new code only; it is still good
		}
		e.h.client().must(200, "POST", "/auth/code/verify", map[string]string{"email": "owner@example.com", "code": second}, nil)
	})
}

func TestLoginCodeNeverStored(t *testing.T) {
	e := newCodeEnv(t, true)
	e.h.client().must(204, "POST", "/auth/code/send", map[string]string{"email": "owner@example.com"}, nil)
	code := e.code(t)
	f, err := e.h.db.System().ConsumeAuthFlow(context.Background(), flowLoginCode, loginCodeID("owner@example.com"), time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	data := f.Data
	if strings.Contains(string(data), code) || !strings.Contains(string(data), `"hash"`) {
		t.Fatalf("flow data %s", data)
	}
}
