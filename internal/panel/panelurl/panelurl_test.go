package panelurl

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
)

func TestProvider(t *testing.T) {
	for _, tc := range []struct {
		name              string
		st                State
		url, public       string
		hosts, origins    []string
		secure, notSecure []string
	}{
		{name: "listener only", st: State{Local: "http://127.0.0.1:7000"},
			url: "http://127.0.0.1:7000", public: "", notSecure: []string{"127.0.0.1:7000", "berth.example.com"}},
		{name: "panel-url by IP", st: State{Bootstrap: "http://203.0.113.7:7000/", Local: "http://0.0.0.0:7000"},
			url: "http://203.0.113.7:7000", public: "http://203.0.113.7:7000", origins: []string{"http://203.0.113.7:7000"},
			notSecure: []string{"203.0.113.7:7000"}},
		{name: "panel-url https", st: State{Bootstrap: "https://Old.Example.com"},
			url: "https://Old.Example.com", public: "https://Old.Example.com", hosts: []string{"old.example.com"},
			origins: []string{"https://old.example.com"}, secure: []string{"old.example.com", "OLD.example.com:443"}, notSecure: []string{"old.example.com:7000"}},
		{name: "pending", st: State{Bootstrap: "http://203.0.113.7:7000", Pending: "Berth.Example.com."},
			url: "http://203.0.113.7:7000", public: "http://203.0.113.7:7000", hosts: []string{"berth.example.com"},
			origins: []string{"http://203.0.113.7:7000", "https://berth.example.com"}, secure: []string{"berth.example.com"}, notSecure: []string{"203.0.113.7:7000"}},
		{name: "switched, next pending", st: State{Bootstrap: "https://old.example.com", Active: "berth.example.com", Pending: "next.example.com"},
			url: "https://berth.example.com", public: "https://berth.example.com",
			hosts:   []string{"old.example.com", "berth.example.com", "next.example.com"},
			origins: []string{"https://old.example.com", "https://berth.example.com", "https://next.example.com"},
			secure:  []string{"berth.example.com", "next.example.com", "old.example.com"}, notSecure: []string{"berth.example.com:7000", "evil.example.com"}},
		{name: "pending equal to active", st: State{Active: "berth.example.com", Pending: "berth.example.com"},
			url: "https://berth.example.com", public: "https://berth.example.com", hosts: []string{"berth.example.com"},
			origins: []string{"https://berth.example.com"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := New(tc.st)
			if p.URL() != tc.url || p.Public() != tc.public {
				t.Fatalf("url %q public %q", p.URL(), p.Public())
			}
			if !reflect.DeepEqual(p.Hosts(), tc.hosts) {
				t.Fatalf("hosts %v, want %v", p.Hosts(), tc.hosts)
			}
			if !reflect.DeepEqual(p.Origins(), tc.origins) {
				t.Fatalf("origins %v, want %v", p.Origins(), tc.origins)
			}
			for _, h := range tc.secure {
				if !p.SecureHost(h) {
					t.Errorf("SecureHost(%q) = false", h)
				}
			}
			for _, h := range tc.notSecure {
				if p.SecureHost(h) {
					t.Errorf("SecureHost(%q) = true", h)
				}
			}
		})
	}
}

func TestSubscribe(t *testing.T) {
	p := New(State{Local: "http://127.0.0.1:7000"})
	var mu sync.Mutex
	n := 0
	p.Subscribe(func() { mu.Lock(); n++; mu.Unlock() })
	p.Set(State{Local: "http://127.0.0.1:7000"}) // unchanged: no call
	p.Set(State{Local: "http://127.0.0.1:7000", Pending: "berth.example.com"})
	p.Set(State{Local: "http://127.0.0.1:7000", Pending: "BERTH.example.com."}) // same after normalizing
	p.Set(State{Local: "http://127.0.0.1:7000", Active: "berth.example.com"})
	if n != 2 {
		t.Fatalf("subscriber called %d times, want 2", n)
	}
}

func TestMiddleware(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	exempt := func(r *http.Request) bool { return r.URL.Path == "/.well-known/acme-challenge/x" }
	on := New(State{Bootstrap: "https://old.example.com", Local: "http://0.0.0.0:7000", Active: "berth.example.com", HTTPSOnly: true})
	off := New(State{Local: "http://0.0.0.0:7000", Active: "berth.example.com"})
	for _, tc := range []struct {
		name       string
		p          *Provider
		host, path string
		proto      string
		status     int
		location   string
		hsts       bool
	}{
		{"off: IP passes", off, "203.0.113.7:7000", "/", "", 200, "", false},
		{"domain over https", on, "berth.example.com", "/o/x", "https", 200, "", true},
		{"domain without proto header", on, "berth.example.com", "/", "", 200, "", false},
		{"IP redirected", on, "203.0.113.7:7000", "/o/x?a=1", "", 308, "https://berth.example.com/o/x?a=1", false},
		{"IPv6 redirected", on, "[2001:db8::1]:7000", "/", "", 308, "https://berth.example.com/", false},
		{"domain on the listener port", on, "berth.example.com:7000", "/login", "", 308, "https://berth.example.com/login", false},
		{"old panel-url host", on, "old.example.com", "/", "https", 308, "https://berth.example.com/", false},
		{"loopback kept", on, "127.0.0.1:7000", "/", "", 200, "", false},
		{"localhost kept", on, "localhost:7000", "/", "", 200, "", false},
		{"ipv6 loopback kept", on, "[::1]:7000", "/", "", 200, "", false},
		{"tenant wake page passes", on, "shop.example.org", "/", "https", 200, "", false},
		{"exempt path", on, "203.0.113.7", "/.well-known/acme-challenge/x", "", 200, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", tc.path, nil)
			r.Host = tc.host
			if tc.proto != "" {
				r.Header.Set("X-Forwarded-Proto", tc.proto)
			}
			rec := httptest.NewRecorder()
			tc.p.Middleware(ok, exempt).ServeHTTP(rec, r)
			if rec.Code != tc.status || rec.Header().Get("Location") != tc.location {
				t.Fatalf("status %d location %q", rec.Code, rec.Header().Get("Location"))
			}
			if got := rec.Header().Get("Strict-Transport-Security") != ""; got != tc.hsts {
				t.Fatalf("hsts %v", got)
			}
		})
	}
}
