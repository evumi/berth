package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/evumi/berth/internal/panel/apitokens"
	projconfig "github.com/evumi/berth/internal/panel/config"
	"github.com/evumi/berth/internal/panel/panelurl"
)

func TestInternalURLOnlyExemptsConfiguredMachineAPI(t *testing.T) {
	p := panelurl.New(panelurl.State{Active: "panel.example", HTTPSOnly: true})
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	for _, tc := range []struct {
		host, path string
		want       int
	}{
		{"10.0.0.10:8443", "/client/v4/accounts/project/queues/q/messages", 204},
		{"10.0.0.10:8443", "/v1/config", 204},
		{"10.0.0.10:8443", "/v1/config/key", 204},
		{"10.0.0.10:8443", "/api/v1/settings", 308},
		{"10.0.0.10:8443", "/login", 308},
		{"10.0.0.10:8443", "/client/v4evil", 308},
		{"10.0.0.10:8443", "/v1/configevil", 308},
		{"10.0.0.11:8443", "/client/v4/accounts/project/queues/q/messages", 308},
		{"10.0.0.10:7000", "/client/v4/accounts/project/queues/q/messages", 308},
	} {
		r := httptest.NewRequest("GET", tc.path, nil)
		r.Host, r.RemoteAddr = tc.host, "100.64.0.2:1234"
		r.Header.Set("X-Forwarded-Host", "10.0.0.10:8443")
		r.Header.Set("X-Forwarded-For", "10.0.0.1")
		w := httptest.NewRecorder()
		internalURLHandler("https://10.0.0.10:8443", p, next).ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatalf("%s%s: status=%d want=%d", tc.host, tc.path, w.Code, tc.want)
		}
	}
	// A configured private DNS name must not become an exception for browser/admin paths.
	r := httptest.NewRequest("GET", "https://panel.internal/login", nil)
	w := httptest.NewRecorder()
	internalURLHandler("https://panel.internal", p, next).ServeHTTP(w, r)
	if w.Code != 308 || w.Header().Get("Location") != "https://panel.example/login" {
		t.Fatalf("private hostname bypassed domain-only login: %d", w.Code)
	}
}

func TestInternalURLKeepsBearerAuthentication(t *testing.T) {
	p := panelurl.New(panelurl.State{Active: "panel.example", HTTPSOnly: true})
	mux := http.NewServeMux()
	mux.Handle("/v1/config", (&projconfig.Service{}).PublicHandler())
	mux.Handle("/client/v4/", apitokens.Handler(&apitokens.Resolver{}))
	h := internalURLHandler("https://10.0.0.10:8443", p, mux)
	for _, path := range []string{"/v1/config", "/client/v4/accounts/project/queues/q/messages"} {
		r := httptest.NewRequest("GET", "https://10.0.0.10:8443"+path, nil)
		if path != "/v1/config" {
			r.Method = "POST"
		}
		r.RemoteAddr = "10.0.0.2:1000"
		r.Header.Set("X-Forwarded-For", "127.0.0.1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 401 {
			t.Fatalf("private API bypassed Bearer auth: %s status=%d", path, w.Code)
		}
	}
}
