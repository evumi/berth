package errorpage

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWrite(t *testing.T) {
	tests := []struct {
		name       string
		kind       Kind
		accept     string
		wantStatus int
		wantCT     string
	}{
		{"html default", NotFound, "", http.StatusNotFound, "text/html; charset=utf-8"},
		{"html for browser", UpstreamError, "text/html,application/json", http.StatusBadGateway, "text/html; charset=utf-8"},
		{"json when preferred", PreviewSleeping, "application/json", http.StatusServiceUnavailable, "application/json"},
		{"paused 503", ServicePaused, "", http.StatusServiceUnavailable, "text/html; charset=utf-8"},
		{"protected 401", PreviewProtected, "", http.StatusUnauthorized, "text/html; charset=utf-8"},
		{"timeout 504", UpstreamTimeout, "", http.StatusGatewayTimeout, "text/html; charset=utf-8"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			if tc.accept != "" {
				r.Header.Set("Accept", tc.accept)
			}
			rec := httptest.NewRecorder()
			Write(rec, r, Page{Kind: tc.kind, RequestID: "req1"})

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			h := rec.Header()
			if got := h.Get("Server"); got != "Berth" {
				t.Errorf("Server = %q", got)
			}
			if got := h.Get("X-Berth-Error"); got != tc.kind.Code {
				t.Errorf("X-Berth-Error = %q, want %q", got, tc.kind.Code)
			}
			if got := h.Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q", got)
			}
			if got := h.Get("Content-Type"); got != tc.wantCT {
				t.Errorf("Content-Type = %q, want %q", got, tc.wantCT)
			}
			if got := h.Get("X-Robots-Tag"); got != "" {
				t.Errorf("X-Robots-Tag must be set by the route, got %q", got)
			}
		})
	}
}

func TestWriteJSONBody(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	Write(rec, r, Page{Kind: DeploymentNotReady, RequestID: "abc"})

	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			ID      string `json:"id"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Error.Code != "DEPLOYMENT_NOT_READY" || body.Error.ID != "abc" || body.Error.Message != DeploymentNotReady.Message {
		t.Errorf("body = %+v", body)
	}
}

func TestWriteHTMLEscapesAndNoExternalResources(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	Write(rec, r, Page{Kind: NotFound, RequestID: `<script>x</script>`})

	page := rec.Body.String()
	if strings.Contains(page, "<script>x</script>") {
		t.Error("request id was not escaped")
	}
	if !strings.Contains(page, "&lt;script&gt;") {
		t.Error("escaped request id missing")
	}
	for _, bad := range []string{"http://", "https://", "<link", "<img", "@import"} {
		if strings.Contains(page, bad) {
			t.Errorf("page contains external reference %q", bad)
		}
	}
	if !strings.Contains(page, `<p class="status">404</p>`) || !strings.Contains(page, "未找到") {
		t.Error("status line or Chinese text missing from page")
	}
}

func TestNodeTag(t *testing.T) {
	a, b := NodeTag("node-a"), NodeTag("node-b")
	if len(a) != 8 || a == b {
		t.Fatalf("NodeTag(node-a)=%q NodeTag(node-b)=%q", a, b)
	}
	if NodeTag("node-a") != a {
		t.Error("NodeTag is not deterministic")
	}
}

func TestID(t *testing.T) {
	tests := []struct {
		name                    string
		node, deployment, reqID string
		want                    string
	}{
		{"deployment only", "a1b2c3d4", "dep1", "", "a1b2c3d4::dep1"},
		{"with request", "a1b2c3d4", "dep1", "r9", "a1b2c3d4::dep1::r9"},
		{"unknown deployment", "a1b2c3d4", "", "", "a1b2c3d4::"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ID(tc.node, tc.deployment, tc.reqID); got != tc.want {
				t.Errorf("ID = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHandler(t *testing.T) {
	h := Handler()
	for _, k := range kinds {
		r := httptest.NewRequest(http.MethodGet, Path(k), nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != k.Status {
			t.Errorf("%s: status %d, want %d", k.Code, rec.Code, k.Status)
		}
		if got := rec.Header().Get("X-Berth-Error"); got != k.Code {
			t.Errorf("%s: X-Berth-Error %q", k.Code, got)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, Prefix+"nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown page status %d", rec.Code)
	}
}

// A recorder keeps headers set after WriteHeader; a real server drops them.
func TestWriteContentTypeOverTheWire(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		Write(w, r, Page{Kind: UpstreamError})
	}))
	defer srv.Close()
	for accept, want := range map[string]string{"application/json": "application/json", "text/html": "text/html; charset=utf-8"} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
		req.Header.Set("Accept", accept)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got := resp.Header.Get("Content-Type"); got != want || resp.StatusCode != http.StatusBadGateway {
			t.Errorf("Accept %s: %d %q, want 502 %q", accept, resp.StatusCode, got, want)
		}
	}
}
