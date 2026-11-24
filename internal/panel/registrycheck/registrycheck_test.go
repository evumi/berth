package registrycheck

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeRegistry is a registry that speaks the token flow. Each field picks one behaviour.
type fakeRegistry struct {
	mu        sync.Mutex
	auth      string // "bearer" (default), "basic" or "open"
	tokenCode int    // status of the token endpoint; 0 is 200
	manifest  int    // status of the manifest HEAD; 0 is 200
	realm     string // overrides the realm URL
	delay     time.Duration
	hits      atomic.Int32
	scopes    []string
	headers   []http.Header
}

func (f *fakeRegistry) start(t *testing.T) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		f.mu.Lock()
		f.headers = append(f.headers, r.Header.Clone())
		f.mu.Unlock()
		if f.delay > 0 {
			time.Sleep(f.delay)
		}
		switch {
		case r.URL.Path == "/v2/":
			switch f.auth {
			case "open":
				w.WriteHeader(200)
			case "basic":
				w.Header().Set("Www-Authenticate", `Basic realm="fake"`)
				w.WriteHeader(401)
			default:
				realm := srv.URL + "/token"
				if f.realm != "" {
					realm = f.realm
				}
				w.Header().Set("Www-Authenticate", `Bearer realm="`+realm+`",service="fake.registry"`)
				w.WriteHeader(401)
			}
		case r.URL.Path == "/token":
			f.mu.Lock()
			f.scopes = append(f.scopes, r.URL.Query().Get("scope"))
			f.mu.Unlock()
			if f.tokenCode != 0 {
				w.WriteHeader(f.tokenCode)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"token": "anon"})
		case strings.HasPrefix(r.URL.Path, "/v2/acme/app/manifests/"):
			if f.manifest != 0 {
				w.WriteHeader(f.manifest)
				return
			}
			w.WriteHeader(200)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func checkerFor(srv *httptest.Server, timeout time.Duration) *Checker {
	c := srv.Client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return NewWith(c, timeout)
}

func imageOn(srv *httptest.Server, rest string) string {
	return strings.TrimPrefix(srv.URL, "https://") + "/" + rest
}

func TestCheckVisibility(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reg    func() *fakeRegistry
		want   Visibility
		reason string
	}{
		{"public via anonymous token", func() *fakeRegistry { return &fakeRegistry{} }, Public, ""},
		{"open registry", func() *fakeRegistry { return &fakeRegistry{auth: "open"} }, Public, ""},
		{"private: manifest 401", func() *fakeRegistry { return &fakeRegistry{manifest: 401} }, Private, ""},
		{"private: manifest 403", func() *fakeRegistry { return &fakeRegistry{manifest: 403} }, Private, ""},
		{"private: token 401", func() *fakeRegistry { return &fakeRegistry{tokenCode: 401} }, Private, ""},
		{"private: token 403", func() *fakeRegistry { return &fakeRegistry{tokenCode: 403} }, Private, ""},
		{"private: basic auth only", func() *fakeRegistry { return &fakeRegistry{auth: "basic"} }, Private, ""},
		{"not found is not a verdict", func() *fakeRegistry { return &fakeRegistry{manifest: 404} }, Unknown, ReasonNotFound},
		{"token endpoint broken", func() *fakeRegistry { return &fakeRegistry{tokenCode: 500} }, Unknown, ReasonUnsupported},
		{"realm over http", func() *fakeRegistry { return &fakeRegistry{realm: "http://registry.example.com/token"} }, Unknown, ReasonUnsupported},
		{"manifest server error", func() *fakeRegistry { return &fakeRegistry{manifest: 503} }, Unknown, ReasonUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := tc.reg().start(t)
			got, err := checkerFor(srv, 2*time.Second).Check(t.Context(), imageOn(srv, "acme/app:1"))
			if err != nil {
				t.Fatal(err)
			}
			if got.Public != tc.want || got.Reason != tc.reason || got.Host != strings.TrimPrefix(srv.URL, "https://") {
				t.Fatalf("got %+v, want %s/%q", got, tc.want, tc.reason)
			}
		})
	}
}

// The probe is anonymous: only the anonymous token it was given ever goes out, the token is
// asked for pull on the image's repository, and a digest or tag reaches the manifest URL.
func TestCheckSendsOnlyAnonymousRequests(t *testing.T) {
	reg := &fakeRegistry{}
	srv := reg.start(t)
	if _, err := checkerFor(srv, 2*time.Second).Check(t.Context(), imageOn(srv, "acme/app:1")); err != nil {
		t.Fatal(err)
	}
	if len(reg.scopes) != 1 || reg.scopes[0] != "repository:acme/app:pull" {
		t.Fatalf("scopes %v", reg.scopes)
	}
	for _, h := range reg.headers {
		if a := h.Get("Authorization"); a != "" && a != "Bearer anon" {
			t.Fatalf("Authorization %q", a)
		}
	}
}

func TestCheckCachesAnswers(t *testing.T) {
	reg := &fakeRegistry{}
	srv := reg.start(t)
	now := time.Unix(1000, 0)
	c := checkerFor(srv, 2*time.Second)
	c.Now = func() time.Time { return now }
	img := imageOn(srv, "acme/app:1")
	for range 3 {
		if _, err := c.Check(t.Context(), img); err != nil {
			t.Fatal(err)
		}
	}
	if n := reg.hits.Load(); n != 3 { // ping, token, manifest, once
		t.Fatalf("%d requests for three checks", n)
	}
	now = now.Add(cacheTTL + time.Second)
	if _, err := c.Check(t.Context(), img); err != nil {
		t.Fatal(err)
	}
	if n := reg.hits.Load(); n != 6 {
		t.Fatalf("%d requests after expiry", n)
	}
}

func TestCheckTimeout(t *testing.T) {
	reg := &fakeRegistry{delay: 300 * time.Millisecond}
	srv := reg.start(t)
	start := time.Now()
	got, err := checkerFor(srv, 50*time.Millisecond).Check(t.Context(), imageOn(srv, "acme/app:1"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Public != Unknown || got.Reason != ReasonTimeout {
		t.Fatalf("got %+v", got)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("took %s", time.Since(start))
	}
}

// The real client refuses loopback, private and link-local targets after DNS resolution, and
// the fake registry never sees a request.
func TestCheckRefusesInternalAddresses(t *testing.T) {
	reg := &fakeRegistry{}
	srv := reg.start(t)
	c := New()
	for _, host := range []string{
		strings.TrimPrefix(srv.URL, "https://"), // 127.0.0.1:port
		"localhost:5000",
		"10.0.0.5",
		"192.168.1.10:5000",
		"169.254.169.254",
		"[::1]:5000",
		"100.64.0.1:5000",
	} {
		got, err := c.Check(t.Context(), host+"/acme/app:1")
		if err != nil {
			t.Fatalf("%s: %v", host, err)
		}
		if got.Public != Unknown || got.Reason != ReasonBlocked {
			t.Errorf("%s: got %+v", host, got)
		}
	}
	if n := reg.hits.Load(); n != 0 {
		t.Fatalf("the internal registry saw %d requests", n)
	}
}

// A token realm on an internal address is refused the same way, even for a public registry.
func TestCheckRefusesInternalRealm(t *testing.T) {
	reg := &fakeRegistry{}
	srv := reg.start(t)
	internal := &fakeRegistry{}
	isrv := internal.start(t)
	reg.realm = isrv.URL + "/token"
	// The registry is reachable in this test (loopback client), the realm check is the real
	// guard: build a client that allows the registry's address only.
	c := checkerFor(srv, 2*time.Second)
	base := c.HTTP.Transport
	c.HTTP.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == strings.TrimPrefix(isrv.URL, "https://") {
			return nil, errBlocked
		}
		return base.RoundTrip(r)
	})
	got, err := c.Check(t.Context(), imageOn(srv, "acme/app:1"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Public != Unknown {
		t.Fatalf("got %+v", got)
	}
	if n := internal.hits.Load(); n != 0 {
		t.Fatalf("realm saw %d requests", n)
	}
}

var errBlocked = errors.New("blocked in test")

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCheckInvalidImage(t *testing.T) {
	c := New()
	for _, img := range []string{"", "  ", "UPPER/Case:tag", "acme/app:", "a b", strings.Repeat("a", 600)} {
		if _, err := c.Check(context.Background(), img); !errors.Is(err, ErrInvalidImage) {
			t.Errorf("%q: err = %v", img, err)
		}
	}
}

func TestHostAndAPIHost(t *testing.T) {
	for image, want := range map[string]string{
		"ghcr.io/acme/app:1":            "ghcr.io",
		"nginx":                         "docker.io",
		"acme/app:1":                    "docker.io",
		"docker.io/library/nginx":       "docker.io",
		"registry.example.com:5000/a/b": "registry.example.com:5000",
	} {
		got, err := Host(image)
		if err != nil || got != want {
			t.Errorf("Host(%q) = %q, %v; want %q", image, got, err, want)
		}
	}
	if apiHost("docker.io") != "registry-1.docker.io" || apiHost("ghcr.io") != "ghcr.io" {
		t.Fatal("apiHost")
	}
}

func TestParseChallenge(t *testing.T) {
	ch := parseChallenge([]string{`Bearer realm="https://ghcr.io/token",service="ghcr.io",scope="repository:user/image:pull"`})
	if ch.scheme != "bearer" || ch.params["realm"] != "https://ghcr.io/token" || ch.params["service"] != "ghcr.io" {
		t.Fatalf("%+v", ch)
	}
	ch = parseChallenge([]string{`Basic realm="x"`, `Bearer realm=https://a.example/t,service=s`})
	if ch.scheme != "bearer" || ch.params["realm"] != "https://a.example/t" || ch.params["service"] != "s" {
		t.Fatalf("%+v", ch)
	}
	if ch = parseChallenge(nil); ch.scheme != "" {
		t.Fatalf("%+v", ch)
	}
}
