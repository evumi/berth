package dbimport

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

func TestValidateURL(t *testing.T) {
	tests := []struct {
		raw, safe, err string
	}{
		{raw: "https://dl.example.com/dumps/app.sql.gz?X-Amz-Signature=abc#frag", safe: "https://dl.example.com/dumps/app.sql.gz"},
		{raw: "http://example.com:8080/x.dump", safe: "http://example.com:8080/x.dump"},
		{raw: "ftp://example.com/x", err: "https:// or http://"},
		{raw: "file:///etc/passwd", err: "http(s) URL"},
		{raw: "https://user:pass@example.com/x", err: "auth header"},
		{raw: "https:///x", err: "http(s) URL"},
		{raw: "example.com/x", err: "http(s) URL"},
		{raw: "https://example.com:99999/x", err: "invalid port"},
	}
	for _, tc := range tests {
		t.Run(tc.raw, func(t *testing.T) {
			_, safe, err := validateURL(tc.raw)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("err = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil || safe != tc.safe {
				t.Fatalf("safe = %q, err %v; want %q", safe, err, tc.safe)
			}
		})
	}
}

func TestValidateHeader(t *testing.T) {
	tests := []struct {
		name, value string
		ok          bool
	}{
		{"", "", true},
		{"", "Bearer t0ken", true}, // Authorization by default
		{"X-Api-Key", "k", true},
		{"Host", "internal", false},
		{"Content-Length", "1", false},
		{"Bad Name", "v", false},
		{"Authorization", "a\r\nX-Injected: 1", false},
		{"Authorization", "", false},
		{"Authorization", strings.Repeat("a", 9000), false},
	}
	for _, tc := range tests {
		if err := validateHeader(tc.name, tc.value); (err == nil) != tc.ok {
			t.Errorf("validateHeader(%q, %.20q) = %v, want ok=%v", tc.name, tc.value, err, tc.ok)
		}
	}
}

func lookupOf(m map[string][]string) func(context.Context, string) ([]netip.Addr, error) {
	return func(_ context.Context, host string) ([]netip.Addr, error) {
		var out []netip.Addr
		for _, s := range m[host] {
			out = append(out, netip.MustParseAddr(s))
		}
		if out == nil {
			return nil, errors.New("no such host")
		}
		return out, nil
	}
}

func TestCheckHost(t *testing.T) {
	lookup := lookupOf(map[string][]string{
		"public.example":   {"93.184.216.34"},
		"metadata.example": {"169.254.169.254"},
		"mixed.example":    {"93.184.216.34", "10.0.0.5"},
		"mesh.example":     {"100.64.0.7"},
		"v6.example":       {"2606:4700::1111"},
		"mapped.example":   {"::ffff:127.0.0.1"},
		"panel.example":    {"203.0.114.9"},
	})
	g := guard{local: func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("203.0.114.9")} }}
	tests := []struct {
		url     string
		allowed bool
	}{
		{"https://public.example/x", true},
		{"https://v6.example/x", true},
		{"https://metadata.example/latest/meta-data", false},
		{"http://169.254.169.254/latest/meta-data", false},
		{"http://[fd00::1]/x", false},
		{"http://127.0.0.1:8080/x", false},
		{"https://mixed.example/x", false}, // any internal answer refuses the name
		{"https://mesh.example/x", false},
		{"https://mapped.example/x", false},
		{"https://panel.example/x", false}, // the panel host's own address
		{"https://unknown.example/x", false},
		{"http://0.0.0.0/x", false},
	}
	for _, tc := range tests {
		t.Run(tc.url, func(t *testing.T) {
			u, _ := url.Parse(tc.url)
			err := g.checkHost(context.Background(), lookup, u)
			if (err == nil) != tc.allowed {
				t.Fatalf("checkHost = %v, want allowed=%v", err, tc.allowed)
			}
		})
	}
	if err := (guard{allowPrivate: true}).checkHost(context.Background(), lookup, &url.URL{Scheme: "http", Host: "127.0.0.1"}); err != nil {
		t.Fatalf("allowPrivate: %v", err)
	}
}

// portGuard allows loopback connections to the listed ports only.
func portGuard(ports ...int) guard {
	return guard{allowIP: func(ip netip.Addr, port int) bool {
		for _, p := range ports {
			if ip.IsLoopback() && p == port {
				return true
			}
		}
		return false
	}}
}

func portOf(t *testing.T, s *httptest.Server) int {
	u, _ := url.Parse(s.URL)
	p, _ := strconv.Atoi(u.Port())
	return p
}

func TestRedirects(t *testing.T) {
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("secret")) }))
	defer internal.Close()
	var gotKey, gotAuth string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey, gotAuth = r.Header.Get("X-Api-Key"), r.Header.Get("Authorization")
		_, _ = w.Write([]byte("-- PostgreSQL database dump\n"))
	}))
	defer other.Close()
	public := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/to-internal":
			http.Redirect(w, r, internal.URL+"/", http.StatusFound)
		case "/to-metadata":
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
		case "/to-other-host":
			// "localhost" is another host name than 127.0.0.1: the custom header must not follow.
			http.Redirect(w, r, strings.Replace(other.URL, "127.0.0.1", "localhost", 1)+"/d.sql", http.StatusFound)
		case "/to-file":
			http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		}
	}))
	defer public.Close()
	g := portGuard(portOf(t, public), portOf(t, other))
	lookup := lookupOf(map[string][]string{"localhost": {"127.0.0.1"}})
	get := func(path, header string) (*http.Response, error) {
		req, _ := http.NewRequest(http.MethodGet, public.URL+path, nil)
		if header != "" {
			req.Header.Set(header, "s3cr3t-token")
		}
		return g.newClient(lookup, header).Do(req)
	}
	for _, path := range []string{"/to-internal", "/to-metadata"} {
		t.Run(path, func(t *testing.T) {
			res, err := get(path, "")
			if err == nil {
				res.Body.Close()
				t.Fatal("redirect to an internal address was followed")
			}
			if fe := fetchError(err); !errors.Is(fe, ErrPrivateURL) {
				t.Fatalf("fetchError = %v", fe)
			}
		})
	}
	for _, path := range []string{"/to-file", "/loop"} {
		t.Run(path, func(t *testing.T) {
			if res, err := get(path, ""); err == nil {
				res.Body.Close()
				t.Fatal("redirect followed")
			}
		})
	}
	t.Run("custom auth header dropped on another host", func(t *testing.T) {
		res, err := get("/to-other-host", "X-Api-Key")
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if gotKey != "" {
			t.Fatal("X-Api-Key followed the redirect to another host")
		}
	})
	t.Run("Authorization dropped on another host", func(t *testing.T) {
		res, err := get("/to-other-host", "Authorization")
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if gotAuth != "" {
			t.Fatal("Authorization followed the redirect to another host")
		}
	})
	t.Run("direct connection to a refused port", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, internal.URL, nil)
		if res, err := g.newClient(lookup, "").Do(req); err == nil {
			res.Body.Close()
			t.Fatal("dial guard let a refused address through")
		}
	})
}

func TestFetchErrorHidesURL(t *testing.T) {
	err := &url.Error{Op: "Get", URL: "https://x.example/d?X-Amz-Signature=supersecret", Err: errors.New("remote error: tls: bad certificate")}
	if msg := fetchError(err).Error(); strings.Contains(msg, "supersecret") || !strings.Contains(msg, "TLS") {
		t.Fatalf("fetchError = %q", msg)
	}
	err = &url.Error{Op: "Get", URL: "https://x.example/d?sig=supersecret", Err: errors.New("unexpected EOF")}
	if msg := fetchError(err).Error(); strings.Contains(msg, "supersecret") {
		t.Fatalf("fetchError = %q", msg)
	}
}
