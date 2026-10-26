package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/panel/auth"
)

// loginAs posts a login with c's cookies and an X-Forwarded-For (the test server's peer is
// loopback, a trusted proxy).
func (c *client) loginAs(t *testing.T, email, password, xff string) *http.Response {
	t.Helper()
	b, _ := json.Marshal(map[string]string{"email": email, "password": password})
	req, _ := http.NewRequest("POST", c.h.srv.URL+"/api/v1/auth/login", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", xff)
	res, err := c.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res
}

// Review 2026-10-26 (round 2): an attacker rotating client addresses is capped per email; the
// owner's browser that logged in before (known-device cookie) still gets in at once, and a
// fresh browser of the owner waits a bounded time instead of being locked out.
func TestLoginKnownDeviceDuringRotationAttack(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	h := newHarness(t, func(d *Deps) { d.Clock = clock })
	setupWorld(t, h)
	known := h.client()
	if res := known.loginAs(t, "owner@example.com", "correct horse battery", "192.0.2.10"); res.StatusCode != 200 {
		t.Fatalf("first login: %d", res.StatusCode)
	}
	var dev *http.Cookie
	for _, ck := range known.hc.Jar.Cookies(mustURL(h.srv.URL + "/api/v1/auth/login")) {
		if ck.Name == auth.DeviceCookie {
			dev = ck
		}
	}
	if dev == nil {
		t.Fatal("no known-device cookie after login")
	}
	limited := 0
	for i := 0; i < 400; i++ {
		if res := postLogin(t, h.srv.URL, "owner@example.com", "wrong password", fmt.Sprintf("2001:db8:%x::1", i)); res.StatusCode == 429 {
			limited++
		}
	}
	if limited < 400-110 {
		t.Fatalf("rotation attack: only %d of 400 attempts limited", limited)
	}
	if res := known.loginAs(t, "owner@example.com", "correct horse battery", "198.51.100.20"); res.StatusCode != 200 {
		t.Fatalf("known device during the attack: %d", res.StatusCode)
	}
	fresh := h.client()
	res := fresh.loginAs(t, "owner@example.com", "correct horse battery", "203.0.113.30")
	ra, _ := strconv.Atoi(res.Header.Get("Retry-After"))
	if res.StatusCode != 429 || ra < 1 || ra > 30 {
		t.Fatalf("fresh browser: %d Retry-After %q", res.StatusCode, res.Header.Get("Retry-After"))
	}
	mu.Lock()
	now = now.Add(time.Duration(ra) * time.Second)
	mu.Unlock()
	if res := fresh.loginAs(t, "owner@example.com", "correct horse battery", "203.0.113.30"); res.StatusCode != 200 {
		t.Fatalf("fresh browser after waiting: %d", res.StatusCode)
	}
	// the owner's device cookie is bound to the owner's email: it does not exempt another
	// account from that account's cap
	other := h.client()
	other.hc.Jar.SetCookies(mustURL(h.srv.URL+"/api/v1/auth/login"), []*http.Cookie{{Name: auth.DeviceCookie, Value: dev.Value, Path: "/api/v1/auth"}})
	for i := 0; i < 100; i++ {
		postLogin(t, h.srv.URL, "member@example.com", "wrong", fmt.Sprintf("2001:db9:%x::1", i))
	}
	if res := other.loginAs(t, "member@example.com", "member password", "203.0.113.31"); res.StatusCode != 429 {
		t.Fatalf("a device cookie of another account exempted the login: %d", res.StatusCode)
	}
}

func postLogin(t *testing.T, url, email, password, xff string) *http.Response {
	t.Helper()
	b, _ := json.Marshal(map[string]string{"email": email, "password": password})
	req, _ := http.NewRequest("POST", url+"/api/v1/auth/login", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if xff != "" {
		req.Header.Set("X-Forwarded-For", xff)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res
}

// Huge login emails used to become limiter keys verbatim (900 KiB each, kept for a minute).
func TestLoginRefusesOversizedEmail(t *testing.T) {
	h := newHarness(t)
	big := strings.Repeat("a", 900<<10) + "@example.com"
	// refused before the limiter: never 429, never a key
	for i := 0; i < 12; i++ {
		if res := postLogin(t, h.srv.URL, big, "x", ""); res.StatusCode != 401 {
			t.Fatalf("attempt %d: status %d", i, res.StatusCode)
		}
	}
	// nothing was recorded: the same client is not limited for a real attempt
	for i := 0; i < 10; i++ {
		if res := postLogin(t, h.srv.URL, "nobody@example.com", "x", ""); res.StatusCode != 401 {
			t.Fatalf("attempt %d: %d", i, res.StatusCode)
		}
	}
}

// Behind Traefik every request arrives from loopback; keying by the connection made one
// attacker lock the account for everyone. The forwarded client address is the key now.
func TestLoginAttackerBehindProxyDoesNotLockOutOwner(t *testing.T) {
	h := newHarness(t)
	setupWorld(t, h)
	for i := 0; i < 11; i++ {
		postLogin(t, h.srv.URL, "owner@example.com", "wrong password", "203.0.113.66")
	}
	if res := postLogin(t, h.srv.URL, "owner@example.com", "wrong password", "203.0.113.66"); res.StatusCode != 429 || res.Header.Get("Retry-After") == "" {
		t.Fatalf("attacker not limited: %d", res.StatusCode)
	}
	if res := postLogin(t, h.srv.URL, "owner@example.com", "correct horse battery", "192.0.2.10"); res.StatusCode != 200 {
		t.Fatalf("owner locked out: %d", res.StatusCode)
	}
}
