package storageproxy

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

type fakeStore struct {
	store.Store
	sys *fakeSystem
	org *fakeOrg
}

func (s *fakeStore) System() store.SystemStore { return s.sys }
func (s *fakeStore) Org(id string) store.OrgStore {
	if id != "org" {
		panic("unexpected tenant lookup: " + id)
	}
	return s.org
}

type fakeSystem struct {
	store.SystemStore
	domains []core.Domain
	node    core.Node
	err     error
}

func (s *fakeSystem) AllDomains(context.Context) ([]core.Domain, error) { return s.domains, s.err }
func (s *fakeSystem) Node(_ context.Context, id string) (*core.Node, error) {
	if id != s.node.ID {
		return nil, core.ErrNotFound
	}
	return &s.node, nil
}

type fakeOrg struct {
	store.OrgStore
	service   core.Service
	project   core.Project
	env       core.Environment
	instances []core.Instance
	err       error
}

func (s *fakeOrg) Service(context.Context, string) (*core.Service, error) { return &s.service, s.err }
func (s *fakeOrg) Project(context.Context, string) (*core.Project, error) { return &s.project, s.err }
func (s *fakeOrg) Environment(context.Context, string) (*core.Environment, error) {
	return &s.env, s.err
}
func (s *fakeOrg) ServiceInstances(_ context.Context, service, env string) ([]core.Instance, error) {
	if service != "service" || env != "env" {
		panic("unexpected instance lookup")
	}
	return s.instances, nil
}

func fixture(t testing.TB, address string) (*Handler, *fakeStore) {
	t.Helper()
	ip, _, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeStore{
		sys: &fakeSystem{
			domains: []core.Domain{{ID: "domain", OrgID: "org", ServiceID: "service", EnvironmentID: "env", Hostname: "files.example.com", StorageBucket: "public-bucket"}},
			node:    core.Node{ID: "node", Status: core.NodeOnline, BackendIP: ip},
		},
		org: &fakeOrg{
			service: core.Service{ID: "service", OrgID: "org", ProjectID: "project"},
			project: core.Project{ID: "project", OrgID: "org"},
			env:     core.Environment{ID: "env", OrgID: "org", ProjectID: "project"},
			instances: []core.Instance{{ID: "instance", OrgID: "org", ServiceID: "service", EnvironmentID: "env", NodeID: "node",
				State: core.InstanceHealthy, Weight: 100, BackendAddr: address}},
		},
	}
	h := New(Config{Store: s, Next: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(299) }),
		BucketPublic: func(_ context.Context, org, project, bucket string) (bool, error) {
			if org != "org" || project != "project" || bucket != "public-bucket" {
				t.Errorf("wrong bucket lookup: %s/%s/%s", org, project, bucket)
			}
			return true, nil
		},
	})
	t.Cleanup(h.transport.CloseIdleConnections)
	return h, s
}

func TestAnonymousObjectProxyPreservesEscapingAndHeaders(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	type received struct {
		uri, host string
		header    http.Header
		body      string
	}
	requests := make(chan received, 10)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests <- received{r.RequestURI, r.Host, r.Header.Clone(), string(body)}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("ETag", `"etag"`)
		w.Header().Set("Content-Range", "bytes 0-3/100")
		w.Header().Set("Access-Control-Allow-Origin", "https://app.example.com")
		w.Header().Set("Set-Cookie", "backend-secret=secret")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, "data")
	}))
	defer upstream.Close()
	h, _ := fixture(t, strings.TrimPrefix(upstream.URL, "http://"))
	for _, key := range []string{
		"/dir/a%3Fb%23c%20%2B%25%E4%B8%AD.txt",
		"/dir%2fsub//a+b%252F.txt",
	} {
		t.Run(key, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://files.example.com"+key, strings.NewReader("discard"))
			r.Host = "FILES.example.com.:443"
			r.Header.Set("Authorization", "AWS admin-secret")
			r.Header.Set("Cookie", "session=panel-secret")
			r.Header.Set("X-Amz-Security-Token", "token")
			r.Header.Set("X-VaultS3-Proxy", "1")
			r.Header.Set("X-Forwarded-Host", "admin.example.com")
			r.Header.Set("Forwarded", "host=admin.example.com")
			r.Header.Set("Origin", "https://app.example.com")
			r.Header.Set("Range", "bytes=0-3")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusPartialContent || w.Body.String() != "data" {
				t.Fatalf("response %d %q", w.Code, w.Body.String())
			}
			got := <-requests
			if want := "/public-bucket" + key; got.uri != want {
				t.Fatalf("request URI = %q, want %q", got.uri, want)
			}
			if got.host != strings.TrimPrefix(upstream.URL, "http://") || got.body != "" {
				t.Fatalf("host/body = %q/%q", got.host, got.body)
			}
			for _, header := range []string{"Authorization", "Cookie", "X-Amz-Security-Token", "X-VaultS3-Proxy", "X-Forwarded-Host", "Forwarded", "X-Forwarded-For"} {
				if got.header.Get(header) != "" {
					t.Errorf("leaked %s", header)
				}
			}
			if got.header.Get("Range") != "bytes=0-3" || got.header.Get("Origin") != "https://app.example.com" {
				t.Errorf("lost read/CORS headers: %v", got.header)
			}
			if w.Header().Get("Set-Cookie") != "" || w.Header().Get("ETag") != `"etag"` || w.Header().Get("Content-Range") != "bytes 0-3/100" {
				t.Errorf("unexpected response headers: %v", w.Header())
			}
		})
	}
}

// VaultS3 5.0.11+ answers an anonymous request with response-* parameters 400. The proxy answers
// that itself, with a message, instead of forwarding it (or dropping the parameters, which would
// serve another Content-Type or Content-Disposition than the link asked for).
func TestResponseOverridesAreRefusedWithoutReachingTheBackend(t *testing.T) {
	var hit atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit.Add(1) }))
	defer upstream.Close()
	h, _ := fixture(t, strings.TrimPrefix(upstream.URL, "http://"))
	for _, query := range []string{
		"response-content-type=image%2Fpng", "response-content-disposition=attachment", "response-content-language=en",
		"response-expires=0", "response-cache-control=no-store", "response-content-encoding=gzip",
		"response-content-type=text%2Fplain&response-content-disposition=inline",
	} {
		r := httptest.NewRequest(http.MethodGet, "http://files.example.com/dir/file.png?"+query, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "response-*") {
			t.Errorf("%s: %d %q", query, w.Code, w.Body.String())
		}
	}
	// An override next to a parameter that was never allowed is still just not found.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://files.example.com/file?response-content-type=x&policy", nil))
	if w.Code != http.StatusNotFound {
		t.Errorf("override with policy: %d", w.Code)
	}
	if n := hit.Load(); n != 0 {
		t.Fatalf("%d requests reached the backend", n)
	}
}

func TestStorageDomainRejectsOperationsAndAmbiguousKeys(t *testing.T) {
	for _, target := range []string{
		"/", "//", "/?list-type=2", "/file?policy", "/file?acl", "/file?tagging", "/file?uploads", "/file?versionId=old",
		"/file?X-Amz-Signature=secret", "/file?%70olicy", "/file?response-content-type=x;policy", "/file?response-content-type=%zz",
		"/../other-bucket/key", "/%2e%2e/other-bucket/key", "/dir/%2e/key", "/dir/%5ckey", "/%00key",
	} {
		t.Run(target, func(t *testing.T) {
			h, _ := fixture(t, "127.0.0.1:1")
			r := httptest.NewRequest(http.MethodGet, "http://files.example.com"+target, nil)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusNotFound {
				t.Fatalf("got %d, expected rejection", w.Code)
			}
		})
	}
	for _, method := range []string{http.MethodPut, http.MethodPost, http.MethodDelete, http.MethodPatch} {
		t.Run(method, func(t *testing.T) {
			h, _ := fixture(t, "127.0.0.1:1")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(method, "http://files.example.com/file", nil))
			if w.Code != http.StatusNotFound {
				t.Fatalf("got %d", w.Code)
			}
		})
	}
}

func TestStorageDomainFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Handler, *fakeStore)
		want int
	}{
		{"nil callback", func(h *Handler, _ *fakeStore) { h.cfg.BucketPublic = nil }, 404},
		{"private bucket", func(h *Handler, _ *fakeStore) {
			h.cfg.BucketPublic = func(context.Context, string, string, string) (bool, error) { return false, nil }
		}, 404},
		{"bucket lookup failure", func(h *Handler, _ *fakeStore) {
			h.cfg.BucketPublic = func(context.Context, string, string, string) (bool, error) {
				return false, errors.New("secret database error")
			}
		}, 500},
		{"domain lookup failure", func(_ *Handler, s *fakeStore) { s.sys.err = errors.New("secret database error") }, 500},
		{"duplicate domain", func(_ *Handler, s *fakeStore) { s.sys.domains = append(s.sys.domains, s.sys.domains[0]) }, 500},
		{"missing tenant data", func(_ *Handler, s *fakeStore) { s.org.err = core.ErrNotFound }, 404},
		{"deleted service", func(_ *Handler, s *fakeStore) { s.org.service.Deleting = true }, 404},
		{"deleted project", func(_ *Handler, s *fakeStore) { s.org.project.Deleting = true }, 404},
		{"deleted environment", func(_ *Handler, s *fakeStore) { s.org.env.Status = core.EnvDeleted }, 404},
		{"archiving environment", func(_ *Handler, s *fakeStore) { s.org.env.Status = core.EnvArchiving }, 404},
		{"archived environment", func(_ *Handler, s *fakeStore) { s.org.env.Status = core.EnvArchived }, 404},
		{"wrong project", func(_ *Handler, s *fakeStore) { s.org.env.ProjectID = "other" }, 404},
		{"wrong tenant", func(_ *Handler, s *fakeStore) { s.org.service.OrgID = "other" }, 404},
		{"offline node", func(_ *Handler, s *fakeStore) { s.sys.node.Status = core.NodeOffline }, 503},
		{"unhealthy instance", func(_ *Handler, s *fakeStore) { s.org.instances[0].State = core.InstanceState("starting") }, 503},
		{"unrouted instance", func(_ *Handler, s *fakeStore) { s.org.instances[0].Weight = 0 }, 503},
		{"cross tenant instance", func(_ *Handler, s *fakeStore) { s.org.instances[0].OrgID = "other" }, 503},
		{"different environment instance", func(_ *Handler, s *fakeStore) { s.org.instances[0].EnvironmentID = "other" }, 503},
		{"mismatched backend", func(_ *Handler, s *fakeStore) { s.org.instances[0].BackendAddr = "127.0.0.2:1" }, 503},
		{"DNS backend", func(_ *Handler, s *fakeStore) { s.org.instances[0].BackendAddr = "localhost:1" }, 503},
		{"metadata backend", func(_ *Handler, s *fakeStore) {
			s.sys.node.BackendIP = "169.254.169.254"
			s.org.instances[0].BackendAddr = "169.254.169.254:80"
		}, 503},
		{"invalid bucket", func(_ *Handler, s *fakeStore) { s.sys.domains[0].StorageBucket = "../private" }, 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, s := fixture(t, "127.0.0.1:1")
			tc.edit(h, s)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://files.example.com/file", nil))
			if w.Code != tc.want || strings.Contains(w.Body.String(), "secret") {
				t.Fatalf("response %d %q, want %d without internal errors", w.Code, w.Body.String(), tc.want)
			}
		})
	}
}

func TestReadPreflightAndHead(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.RequestURI != "/public-bucket/file" {
			t.Errorf("path = %q", r.RequestURI)
		}
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "GET" {
			t.Errorf("preflight headers lost")
		}
		w.Header().Set("Access-Control-Allow-Origin", "https://app.example.com")
		w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	h, _ := fixture(t, strings.TrimPrefix(upstream.URL, "http://"))
	for _, method := range []string{http.MethodHead, http.MethodOptions} {
		r := httptest.NewRequest(method, "http://files.example.com/file", nil)
		r.Header.Set("Origin", "https://app.example.com")
		r.Header.Set("Access-Control-Request-Method", "GET")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusNoContent || w.Header().Get("Access-Control-Allow-Origin") != "https://app.example.com" {
			t.Fatalf("%s response = %d %v", method, w.Code, w.Header())
		}
	}
	r := httptest.NewRequest(http.MethodOptions, "http://files.example.com/file", nil)
	r.Header.Set("Access-Control-Request-Method", "PUT")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("write preflight = %d", w.Code)
	}
}

func TestProxyStreamsBeforeObjectCompletes(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(release) }) }
	defer finish()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "first")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "last")
	}))
	defer upstream.Close()
	h, _ := fixture(t, strings.TrimPrefix(upstream.URL, "http://"))
	proxy := httptest.NewServer(h)
	defer proxy.Close()
	r, err := http.NewRequest(http.MethodGet, proxy.URL+"/large-object", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Host = "files.example.com"
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(r)
	if err != nil {
		finish()
		t.Fatal(err)
	}
	defer resp.Body.Close()
	first := make([]byte, 5)
	if _, err := io.ReadFull(resp.Body, first); err != nil || string(first) != "first" {
		finish()
		t.Fatalf("first chunk before object completion: %q, %v", first, err)
	}
	finish()
	last, err := io.ReadAll(resp.Body)
	if err != nil || string(last) != "last" {
		t.Fatalf("last chunk = %q, %v", last, err)
	}
}

func TestOnlyUnknownHostsAndACMEReachNext(t *testing.T) {
	for _, target := range []string{
		"http://panel.example.com/", "http://files.example.com.evil.example/file", "http://files.example.com/.well-known/acme-challenge/token",
	} {
		h, _ := fixture(t, "127.0.0.1:1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
		if w.Code != 299 {
			t.Fatalf("%s: status %d", target, w.Code)
		}
	}
	h, _ := fixture(t, "127.0.0.1:1")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://files.example.com/.well-known/acme-challenge", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("non-challenge path must not reach panel: %d", w.Code)
	}
}

func TestBucketCacheInvalidateMaxStaleAndFailClosed(t *testing.T) {
	h, st := fixture(t, "127.0.0.1:9000")
	// Serve upstream responses in-memory via net.Pipe so the test needs no loopback sockets.
	h.transport.DialContext = func(_ context.Context, _, _ string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			buf := make([]byte, 4096)
			_, _ = server.Read(buf)
			_, _ = io.WriteString(server, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
		}()
		return client, nil
	}
	var mu sync.Mutex
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	h.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	// 1. Prime cache: bucket domain is served from upstream.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://files.example.com/a.txt", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("primed status = %d, want 200", w.Code)
	}

	// 2. Delete domain and call Invalidate(): the VERY NEXT request must observe removal synchronously.
	st.sys.domains = nil
	h.Invalidate()
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://files.example.com/a.txt", nil))
	if w.Code != 299 {
		t.Fatalf("after Invalidate() deleted domain still routed: status = %d, want 299 (Next)", w.Code)
	}

	// 3. Re-add domain, prime cache, then advance past hard max-stale (>10s) with domain deleted again:
	// must reload synchronously without relying on Invalidate().
	st.sys.domains = []core.Domain{{ID: "domain", OrgID: "org", ServiceID: "service", EnvironmentID: "env", Hostname: "files.example.com", StorageBucket: "public-bucket"}}
	h.Invalidate()
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://files.example.com/a.txt", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("re-added status = %d, want 200", w.Code)
	}
	st.sys.domains = nil
	advance(bucketCacheMaxStale + time.Second)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://files.example.com/a.txt", nil))
	if w.Code != 299 {
		t.Fatalf("after max-stale elapsed status = %d, want 299 (Next)", w.Code)
	}

	// 4. DB outage on synchronous reload (after max-stale or after Invalidate) must fail closed with 500.
	st.sys.domains = []core.Domain{{ID: "domain", OrgID: "org", ServiceID: "service", EnvironmentID: "env", Hostname: "files.example.com", StorageBucket: "public-bucket"}}
	h.Invalidate()
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://files.example.com/a.txt", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("before outage status = %d, want 200", w.Code)
	}

	st.sys.err = errors.New("db offline")
	// 4a. After explicit Invalidate()
	h.Invalidate()
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://files.example.com/a.txt", nil))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("outage after Invalidate() status = %d, want 500", w.Code)
	}
	// 4b. After hard max-stale bound
	st.sys.err = nil
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://files.example.com/a.txt", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("recovered status = %d, want 200", w.Code)
	}
	st.sys.err = errors.New("db offline again")
	advance(bucketCacheMaxStale + time.Second)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://files.example.com/a.txt", nil))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("outage after max-stale status = %d, want 500", w.Code)
	}
}

func TestRouteCacheTTLAndInvalidate(t *testing.T) {
	h, _ := fixture(t, "127.0.0.1:9000")
	h.transport.DialContext = func(_ context.Context, _, _ string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			buf := make([]byte, 4096)
			_, _ = server.Read(buf)
			_, _ = io.WriteString(server, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
		}()
		return client, nil
	}
	var bucketPublicCalls atomic.Int32
	h.cfg.BucketPublic = func(context.Context, string, string, string) (bool, error) {
		bucketPublicCalls.Add(1)
		return true, nil
	}
	var mu sync.Mutex
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	h.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	// Multiple requests within the 3s route TTL hit the atomic route cache (only 1 BucketPublic check).
	for range 5 {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://files.example.com/file.txt", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
	}
	if got := bucketPublicCalls.Load(); got != 1 {
		t.Fatalf("BucketPublic called %d times within 3s TTL, want 1", got)
	}

	// Advancing past 3s expires the route cache and triggers a fresh check.
	advance(routeCacheTTL + time.Millisecond)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://files.example.com/file.txt", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("post-TTL status = %d, want 200", w.Code)
	}
	if got := bucketPublicCalls.Load(); got != 2 {
		t.Fatalf("BucketPublic called %d times after 3s TTL, want 2", got)
	}

	// Invalidate clears the route cache immediately.
	h.Invalidate()
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://files.example.com/file.txt", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("post-Invalidate status = %d, want 200", w.Code)
	}
	if got := bucketPublicCalls.Load(); got != 3 {
		t.Fatalf("BucketPublic called %d times after Invalidate, want 3", got)
	}
}
