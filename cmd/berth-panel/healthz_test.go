package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHealthz(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
	h := &healthz{next: next}
	tests := []struct {
		name, method, path string
		draining           bool
		want               int
	}{
		{"serving", http.MethodGet, healthzPath, false, http.StatusOK},
		{"head", http.MethodHead, healthzPath, false, http.StatusOK},
		{"draining", http.MethodGet, healthzPath, true, http.StatusServiceUnavailable},
		{"other path", http.MethodGet, "/api/v1/me", true, http.StatusTeapot},
		{"post is not a probe", http.MethodPost, healthzPath, false, http.StatusTeapot},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h.draining.Store(tt.draining)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(tt.method, tt.path, nil))
			if rec.Code != tt.want {
				t.Fatalf("status %d, want %d", rec.Code, tt.want)
			}
		})
	}
}

// A --standby panel is never ready and never serves: relays and Traefik health checks skip
// it, and a request that reaches it directly is refused, so it cannot become a second writer.
func TestHealthzStandby(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
	h := &healthz{standby: true, next: next}
	for _, tt := range []struct {
		name, method, path, body string
	}{
		{"probe", http.MethodGet, healthzPath, "standby\n"},
		{"head probe", http.MethodHead, healthzPath, "standby\n"}, // the recorder keeps a HEAD body
		{"read", http.MethodGet, "/api/v1/me", standbyBody},
		{"write", http.MethodPost, "/api/v1/orgs", standbyBody},
		{"ui", http.MethodGet, "/", standbyBody},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(tt.method, tt.path, nil))
			if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != tt.body {
				t.Fatalf("status %d body %q", rec.Code, rec.Body.String())
			}
			if rec.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("headers %v", rec.Header())
			}
		})
	}
}

// A retired data directory refuses like a standby, for good: no probe ever reports it ready,
// so no relay or ingress sends it a request after the panel moved away.
func TestHealthzRetired(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
	h := &healthz{retired: true, next: next}
	for _, tt := range []struct {
		name, method, path, body string
	}{
		{"probe", http.MethodGet, healthzPath, "retired\n"},
		{"read", http.MethodGet, "/api/v1/me", retiredBody},
		{"write", http.MethodPost, "/api/v1/orgs", retiredBody},
		{"ui", http.MethodGet, "/", retiredBody},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(tt.method, tt.path, nil))
			if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != tt.body {
				t.Fatalf("status %d body %q", rec.Code, rec.Body.String())
			}
			if rec.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("headers %v", rec.Header())
			}
		})
	}
}
