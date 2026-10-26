package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

func init() { DefaultParams = Params{Memory: 1024, Time: 1, Threads: 1, SaltLen: 16, KeyLen: 32} }

func TestPassword(t *testing.T) {
	h, err := HashPassword("correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$argon2id$v=19$m=1024,t=1,p=1$") {
		t.Fatalf("format %q", h)
	}
	h2, _ := HashPassword("correct horse")
	if h == h2 {
		t.Fatal("salt not random")
	}
	tests := []struct {
		hash, pw string
		ok       bool
		bad      bool
	}{
		{h, "correct horse", true, false},
		{h, "wrong", false, false},
		{h, "", false, false},
		{"", "x", false, true},
		{"$argon2i$v=19$m=1024,t=1,p=1$c2FsdA$aGFzaA", "x", false, true},
		{"$argon2id$v=19$m=999999999,t=1,p=1$c2FsdA$aGFzaA", "x", false, true},
		{"$argon2id$v=19$m=1024,t=1,p=1$!!$aGFzaA", "x", false, true},
	}
	for _, tc := range tests {
		ok, err := VerifyPassword(tc.hash, tc.pw)
		if ok != tc.ok || (err != nil) != tc.bad {
			t.Errorf("Verify(%q,%q) = %v,%v", tc.hash, tc.pw, ok, err)
		}
	}
	DummyVerify("x")
}

func TestTokens(t *testing.T) {
	a, ha := NewToken()
	b, _ := NewToken()
	if a == b || len(a) != 43 || len(ha) != 32 || string(HashToken(a)) != string(ha) {
		t.Fatalf("tokens %q %q", a, b)
	}
}

func TestCSRF(t *testing.T) {
	tests := []struct {
		method, cookie, header string
		ok                     bool
	}{
		{"GET", "", "", true},
		{"HEAD", "", "", true},
		{"POST", "", "", false},
		{"POST", "abc", "", false},
		{"POST", "", "abc", false},
		{"POST", "abc", "abd", false},
		{"DELETE", "abc", "abc", true},
		{"PATCH", "abc", "abc", true},
	}
	for _, tc := range tests {
		r := httptest.NewRequest(tc.method, "/", nil)
		if tc.cookie != "" {
			r.AddCookie(&http.Cookie{Name: CSRFCookie, Value: tc.cookie})
		}
		if tc.header != "" {
			r.Header.Set(CSRFHeader, tc.header)
		}
		if CheckCSRF(r) != tc.ok {
			t.Errorf("%+v: got %v", tc, !tc.ok)
		}
	}
}

func TestCookies(t *testing.T) {
	w := httptest.NewRecorder()
	SetSessionCookies(w, "sess", "csrf", time.Now().Add(time.Hour), true)
	cs := w.Result().Cookies()
	if len(cs) != 2 {
		t.Fatal("cookies")
	}
	for _, c := range cs {
		if !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" {
			t.Errorf("cookie attrs %+v", c)
		}
		if (c.Name == SessionCookie) != c.HttpOnly {
			t.Errorf("HttpOnly wrong on %s", c.Name)
		}
	}
	w = httptest.NewRecorder()
	ClearSessionCookies(w, false)
	for _, c := range w.Result().Cookies() {
		if c.MaxAge >= 0 {
			t.Errorf("not cleared: %+v", c)
		}
	}
}

func TestLimiter(t *testing.T) {
	now := time.Unix(1000, 0)
	l := NewLoginLimiter(func() time.Time { return now })
	for i := 0; i < 10; i++ {
		if !l.Allow("k") {
			t.Fatalf("denied at %d", i)
		}
	}
	if l.Allow("k") {
		t.Fatal("11th allowed")
	}
	if !l.Allow("other") {
		t.Fatal("keys not independent")
	}
	now = now.Add(61 * time.Second)
	if !l.Allow("k") {
		t.Fatal("window did not slide")
	}
	r := httptest.NewRequest("POST", "/", nil)
	r.RemoteAddr = "10.0.0.1:5555"
	r.Header.Set("X-Forwarded-For", "1.2.3.4")
	if got := LoginKey(r, " Ada@X.io "); got != "10.0.0.1|ada@x.io" {
		t.Fatalf("key %q", got)
	}
}

func TestMiddleware(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sys := db.System()
	u := &core.User{Email: "a@x.io"}
	sys.CreateUser(ctx, u)
	viewer := &core.User{Email: "v@x.io"}
	sys.CreateUser(ctx, viewer)
	o := &core.Org{Slug: "o", Name: "o"}
	if err := sys.CreateOrg(ctx, o, u.ID, &core.OrgKey{WrappedDEK: []byte("k")}); err != nil {
		t.Fatal(err)
	}
	db.Org(o.ID).AddMember(ctx, viewer.ID, core.RoleViewer)
	tok, h := NewToken()
	sys.CreateSession(ctx, h, u.ID, time.Now().Add(time.Hour))
	vtok, vh := NewToken()
	sys.CreateSession(ctx, vh, viewer.ID, time.Now().Add(time.Hour))
	outsider := &core.User{Email: "o@x.io"}
	sys.CreateUser(ctx, outsider)
	otok, oh := NewToken()
	sys.CreateSession(ctx, oh, outsider.ID, time.Now().Add(time.Hour))

	var gotErr error
	m := &Middleware{Store: db, OnError: func(w http.ResponseWriter, r *http.Request, err error) {
		gotErr = err
		w.WriteHeader(599)
	}}
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	h1 := m.LoadUser(m.RequireUser(m.RequireMember(func(r *http.Request) string { return r.URL.Query().Get("org") })(m.RequireRole(core.RoleMember)(ok))))

	tests := []struct {
		name, token, org string
		want             error
	}{
		{"no cookie", "", o.ID, core.ErrUnauthorized},
		{"bad cookie", "nope", o.ID, core.ErrUnauthorized},
		{"member", tok, o.ID, nil},
		{"viewer write", vtok, o.ID, core.ErrForbidden},
		{"outsider", otok, o.ID, core.ErrNotFound},
		{"unknown org", tok, "org_x", core.ErrNotFound},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotErr = nil
			r := httptest.NewRequest("GET", "/?org="+tc.org, nil)
			if tc.token != "" {
				r.AddCookie(&http.Cookie{Name: SessionCookie, Value: tc.token})
			}
			w := httptest.NewRecorder()
			h1.ServeHTTP(w, r)
			if tc.want == nil {
				if w.Code != 200 {
					t.Fatalf("code %d err %v", w.Code, gotErr)
				}
				return
			}
			if !errors.Is(gotErr, tc.want) {
				t.Fatalf("want %v got %v", tc.want, gotErr)
			}
		})
	}
}
