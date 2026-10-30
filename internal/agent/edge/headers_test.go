package edge

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/errorpage"
)

func TestResponseHeaders(t *testing.T) {
	tag := errorpage.NodeTag("")
	spoofing := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "nginx")
		w.Header().Set("X-Berth-Error", "UPSTREAM_ERROR")
		w.Header().Set("X-Berth-Id", "spoofed")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(pageHTML))
	})
	cases := []struct {
		name       string
		app        http.Handler
		mod        func(*agentpb.EdgeHost)
		hdr        map[string]string
		path       string
		status     int
		errCode    string
		deployment string
	}{
		{
			name:       "proxied: app headers replaced, deployment in id",
			app:        spoofing,
			mod:        func(h *agentpb.EdgeHost) { h.Protected = false; h.Deployment.DeploymentId = "dep_1" },
			path:       "/",
			status:     http.StatusOK,
			deployment: "dep_1",
		},
		{
			name:    "protected without sign-in",
			app:     htmlApp(),
			hdr:     map[string]string{"Accept": "application/json"},
			path:    "/",
			status:  http.StatusUnauthorized,
			errCode: "PREVIEW_PROTECTED",
		},
		{
			name:    "no backend",
			app:     htmlApp(),
			mod:     func(h *agentpb.EdgeHost) { h.Protected = false; h.Backends = nil },
			path:    "/",
			status:  http.StatusServiceUnavailable,
			errCode: "DEPLOYMENT_NOT_READY",
		},
		{
			name: "backend refused",
			app:  htmlApp(),
			mod: func(h *agentpb.EdgeHost) {
				h.Protected = false
				h.Backends = []*agentpb.EdgeBackend{{Url: "http://127.0.0.1:1"}}
			},
			path:    "/",
			status:  http.StatusBadGateway,
			errCode: "UPSTREAM_ERROR",
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, tt.app, tt.mod)
			resp := f.do("GET", tt.path, tt.hdr, nil)
			if resp.StatusCode != tt.status {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tt.status)
			}
			if got := resp.Header.Get("Server"); got != "Berth" {
				t.Fatalf("Server = %q", got)
			}
			if got := resp.Header.Get("X-Berth-Error"); got != tt.errCode {
				t.Fatalf("X-Berth-Error = %q, want %q", got, tt.errCode)
			}
			id := strings.Split(resp.Header.Get("X-Berth-Id"), "::")
			if len(id) != 3 || id[0] != tag || id[2] == "" {
				t.Fatalf("X-Berth-Id = %q", resp.Header.Get("X-Berth-Id"))
			}
			if tt.deployment != "" {
				if id[1] != tt.deployment {
					t.Fatalf("X-Berth-Id deployment = %q", id[1])
				}
				if got := f.last().Header.Get(RequestIDHeader); got != id[2] {
					t.Fatalf("app saw request id %q, response carries %q", got, id[2])
				}
			}
		})
	}
}

func TestUnknownHostNotFound(t *testing.T) {
	f := newFixture(t, htmlApp(), nil)
	req := httptest.NewRequest("GET", "/", nil)
	req.Host = "unknown.example.com"
	rec := httptest.NewRecorder()
	f.edge.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || rec.Header().Get("X-Berth-Error") != "NOT_FOUND" || rec.Header().Get("Server") != "Berth" {
		t.Fatalf("status %d, headers %v", rec.Code, rec.Header())
	}
}

func TestProtectedJSONErrorBody(t *testing.T) {
	f := newFixture(t, htmlApp(), nil)
	resp := f.do("GET", "/", map[string]string{"Accept": "application/json"}, nil)
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body.Error.Code != "PREVIEW_PROTECTED" {
		t.Fatalf("code = %q", body.Error.Code)
	}
}
