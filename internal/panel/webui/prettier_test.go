package webui

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

type formatterTransport func(*http.Request) (*http.Response, error)

func (f formatterTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func formatterFixture(t *testing.T, body string) (*handler, *atomic.Int32) {
	t.Helper()
	h := New(fstest.MapFS{}).(*handler)
	sum := sha256.Sum256([]byte(body))
	h.formatter.files = map[string]*formatterEntry{"standalone.mjs": {file: formatterFile{Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}}}
	calls := new(atomic.Int32)
	h.formatter.client.Transport = formatterTransport(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		if r.URL.String() != "https://cdn.jsdelivr.net/npm/prettier@3.9.10/standalone.mjs" || r.Method != "GET" || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected upstream request: %s %s", r.Method, r.URL)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})
	return h, calls
}

func TestFormatterAssets(t *testing.T) {
	const body = "export const format = () => 'formatted'"
	h, calls := formatterFixture(t, body)
	url := h.formatter.prefix + "standalone.mjs"
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			r := httptest.NewRecorder()
			h.ServeHTTP(r, httptest.NewRequest("GET", url, nil))
			if r.Code != 200 || r.Body.String() != body {
				t.Errorf("GET: %d %q", r.Code, r.Body.String())
			}
			if r.Header().Get("Content-Type") != "text/javascript; charset=utf-8" || !strings.Contains(r.Header().Get("Cache-Control"), "immutable") || r.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Errorf("headers: %v", r.Header())
			}
			if strings.Contains(r.Header().Get("Content-Security-Policy"), "jsdelivr") {
				t.Error("CSP relaxed")
			}
		})
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("downloads = %d", calls.Load())
	}
	for _, method := range []string{"HEAD", "GET"} {
		req := httptest.NewRequest(method, url, nil)
		if method == "GET" {
			req.Header.Set("If-None-Match", `"`+h.formatter.files["standalone.mjs"].file.SHA256+`"`)
		}
		r := httptest.NewRecorder()
		h.ServeHTTP(r, req)
		want := 200
		if method == "GET" {
			want = 304
		}
		if r.Code != want || r.Body.Len() != 0 {
			t.Fatalf("%s: %d %q", method, r.Code, r.Body.String())
		}
	}
	if calls.Load() != 1 {
		t.Fatal("cache missed")
	}
}

func TestFormatterRejectsUnknownAndMutatingRequests(t *testing.T) {
	h, calls := formatterFixture(t, "test")
	for _, url := range []string{
		"/assets/vendor/prettier-latest/standalone.mjs",
		h.formatter.prefix + "unknown.mjs",
		h.formatter.prefix + "../standalone.mjs",
		h.formatter.prefix + "standalone.mjs?url=https://example.com",
	} {
		r := httptest.NewRecorder()
		h.ServeHTTP(r, httptest.NewRequest("GET", url, nil))
		if r.Code != 404 {
			t.Errorf("%s: %d", url, r.Code)
		}
	}
	r := httptest.NewRecorder()
	h.ServeHTTP(r, httptest.NewRequest("POST", h.formatter.prefix+"standalone.mjs", nil))
	if r.Code != 405 || calls.Load() != 0 {
		t.Fatalf("POST/downloads: %d/%d", r.Code, calls.Load())
	}
}

func TestFormatterIntegrityAndFailureCooldown(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"digest", "wrong", 200}, {"oversized", "valid plus", 200}, {"truncated", "va", 200}, {"upstream", "valid", 500}, {"redirect", "valid", 302},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := formatterFixture(t, "valid")
			var calls atomic.Int32
			h.formatter.client.Transport = formatterTransport(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Location": []string{"https://example.com/"}}, Body: io.NopCloser(strings.NewReader(tc.body)), Request: r}, nil
			})
			for range 2 {
				r := httptest.NewRecorder()
				h.ServeHTTP(r, httptest.NewRequest("GET", h.formatter.prefix+"standalone.mjs", nil))
				if r.Code != 503 || r.Header().Get("Cache-Control") != "no-store" || r.Body.String() != "formatter resource unavailable\n" {
					t.Fatalf("response: %d %q", r.Code, r.Body.String())
				}
			}
			if calls.Load() != 1 {
				t.Fatalf("cooldown downloads = %d", calls.Load())
			}
		})
	}
}

func TestFormatterCancellationAndConcurrency(t *testing.T) {
	h, _ := formatterFixture(t, "valid")
	a := h.formatter
	entry := a.files["standalone.mjs"]
	for _, name := range []string{"a", "b", "c", "d"} {
		a.files[name] = &formatterEntry{file: entry.file}
	}
	var current, peak atomic.Int32
	release := make(chan struct{})
	a.client.Transport = formatterTransport(func(r *http.Request) (*http.Response, error) {
		n := current.Add(1)
		for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
		}
		defer current.Add(-1)
		select {
		case <-release:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("valid")), Header: make(http.Header), Request: r}, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.load(ctx, "standalone.mjs", entry); err == nil {
		t.Fatal("cancelled waiter succeeded")
	}
	var wg sync.WaitGroup
	for name, item := range a.files {
		wg.Go(func() {
			if _, err := a.load(context.Background(), name, item); err != nil {
				t.Error(err)
			}
		})
	}
	deadline := time.After(time.Second)
	for peak.Load() < 2 {
		select {
		case <-deadline:
			t.Fatal("downloads did not start")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	close(release)
	wg.Wait()
	if peak.Load() != 2 {
		t.Fatalf("peak concurrent downloads = %d", peak.Load())
	}
}
