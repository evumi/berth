package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func fastRetries(t *testing.T) {
	old := httpRetryBase
	httpRetryBase = time.Millisecond
	t.Cleanup(func() { httpRetryBase = old })
}

func TestUploadRetryResendsTheFile(t *testing.T) {
	fastRetries(t)
	body := strings.Repeat("berth", 50_000)
	for _, tc := range []struct {
		name     string
		failures int32
		wantErr  string
	}{
		{"recovers", 2, ""},
		{"keeps the real error", 100, "HTTP 503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := linkFixture(t)
			var attempts, whole atomic.Int32
			panel := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
				if b, _ := io.ReadAll(r.Body); string(b) == body && r.ContentLength == int64(len(body)) {
					whole.Add(1)
				}
				if attempts.Add(1) <= tc.failures {
					w.WriteHeader(http.StatusServiceUnavailable)
				}
			})
			seed(t, s, panel.URL, false)
			if err := os.WriteFile("object.bin", []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			err := upload(t.Context(), s, panel.URL, transport(), "/upload", "object.bin", "text/plain", io.Discard)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if n := attempts.Load(); n != min(tc.failures, httpMaxRetries)+1 || whole.Load() != n {
				t.Fatalf("%d attempts, %d with the whole file", n, whole.Load())
			}
		})
	}
}

func TestDeleteRetryThatFindsNothingSucceeded(t *testing.T) {
	fastRetries(t)
	for _, tc := range []struct {
		name  string
		first int
		ok    bool
	}{
		{"answer lost behind a proxy", http.StatusBadGateway, true},
		{"never existed", http.StatusNotFound, false},
		{"first attempt was refused", http.StatusTooManyRequests, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := linkFixture(t)
			var attempts atomic.Int32
			panel := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
				if attempts.Add(1) == 1 {
					w.WriteHeader(tc.first)
					return
				}
				w.WriteHeader(http.StatusNotFound)
			})
			seed(t, s, panel.URL, false)
			err := Run(t.Context(), []string{"service", "delete", "--org", "org_1", "--service", "svc_1"}, io.Discard, io.Discard, "test")
			if (err == nil) != tc.ok {
				t.Fatalf("err = %v after %d attempts", err, attempts.Load())
			}
		})
	}
}

// publishedSite publishes three files to a fake panel whose incremental route answers with
// patch, and returns a function that changes one file and publishes again.
func publishedSite(t *testing.T, patch http.HandlerFunc) (again func() error, uploads *[]string) {
	s, _ := linkFixture(t)
	uploads = &[]string{}
	panel := testPanel(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			patch(w, r)
			return
		}
		*uploads = append(*uploads, r.URL.Query().Get("base_deployment_id"))
		io.WriteString(w, `{"id":"dep_1","status":"live","url":"https://site.example.test"}`)
	})
	seed(t, s, panel.URL, false)
	if err := os.Mkdir("dist", 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		if err := os.WriteFile("dist/"+name, []byte("v1"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := Run(t.Context(), []string{"publish", "dist", "--org", "org_1", "--service", "svc_1"}, io.Discard, io.Discard, "test"); err != nil {
		t.Fatal(err)
	}
	version := 1
	return func() error {
		version++
		if err := os.WriteFile("dist/a.txt", fmt.Appendf(nil, "v%d", version), 0o600); err != nil {
			t.Fatal(err)
		}
		return Run(t.Context(), []string{"publish"}, io.Discard, io.Discard, "test")
	}, uploads
}

func TestPublishFallsBackWithoutIncrementalRoute(t *testing.T) {
	for _, tc := range []struct {
		name, contentType, body string
		status                  int
		falls                   bool
	}{
		{"panel 404", "application/json", `{"error":{"code":"not_found","message":"not found"}}`, 404, true},
		{"proxy 404", "text/html", "<h1>404</h1>", 404, true},
		{"empty 405", "text/plain", "", 405, true},
		{"proxy 501", "text/html", "<h1>501</h1>", 501, true},
		{"server error", "text/html", "<h1>500</h1>", 500, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			again, uploads := publishedSite(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			})
			err := again()
			if (err == nil) != tc.falls {
				t.Fatalf("err = %v", err)
			}
			if tc.falls && !slices.Equal(*uploads, []string{"", "dep_1"}) {
				t.Fatalf("bases of the uploads = %q, want the second guarded by dep_1", *uploads)
			}
		})
	}
}

func TestFileHashesStayOutOfTheBinding(t *testing.T) {
	patched := 0
	again, uploads := publishedSite(t, func(w http.ResponseWriter, r *http.Request) {
		patched++
		io.WriteString(w, `{"id":"dep_2","status":"live","url":"https://site.example.test"}`)
	})
	b, err := os.ReadFile(stateName)
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]any
	if err := json.Unmarshal(b, &state); err != nil {
		t.Fatal(err)
	}
	for k, v := range state {
		if _, ok := v.(string); !ok {
			t.Errorf("site.json %s = %v; released CLIs read at most 64 KiB of plain fields", k, v)
		}
	}
	if err := again(); err != nil || patched != 1 {
		t.Fatalf("err = %v, %d patches", err, patched)
	}
	// Hashes of another deployment, or none, mean a full upload.
	saved, err := os.ReadFile(hashesName)
	if err != nil {
		t.Fatal(err)
	}
	other := strings.Replace(string(saved), "dep_2", "dep_other", 1)
	for _, damage := range []string{other, "not json"} {
		if err := os.WriteFile(hashesName, []byte(damage), 0o600); err != nil {
			t.Fatal(err)
		}
		before := len(*uploads)
		if err := again(); err != nil || patched != 1 || len(*uploads) != before+1 {
			t.Fatalf("err = %v, %d patches, %d uploads", err, patched, len(*uploads)-before)
		}
	}
}

// editingContext rewrites a file whenever the plan checks for cancellation, which it does
// before every file it hashes.
type editingContext struct {
	context.Context
	edit func()
}

func (c editingContext) Err() error { c.edit(); return nil }

func TestDeltaRemembersTheBytesItSends(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	for _, name := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(name, []byte("same"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	plain, _, err := buildStaticDeltaPlan(t.Context(), dir, map[string]string{"a.txt": "old", "b.txt": "old"})
	if err != nil || plain != nil {
		t.Fatalf("plan without unchanged files: %v %v", plain, err)
	}
	same := "0967115f2813a3541eaef77de9d9d5773f1c0c04314b0bbfe4ff3b3b1c55b5d5" // sha256("same")
	n := 0
	ctx := editingContext{t.Context(), func() {
		n++
		_ = os.WriteFile("a.txt", []byte(strings.Repeat("x", n)), 0o600)
	}}
	plan, ok, err := buildStaticDeltaPlan(ctx, dir, map[string]string{"a.txt": "old", "b.txt": same})
	if err != nil || !ok || len(plan.upsert) != 1 {
		t.Fatalf("plan = %+v, %v, %v", plan, ok, err)
	}
	// Publishing the same content again must then find nothing to send.
	if err := os.WriteFile("a.txt", []byte(*plan.upsert[0].Content), 0o600); err != nil {
		t.Fatal(err)
	}
	next, _, err := buildStaticDeltaPlan(t.Context(), dir, plan.nextHashes)
	if err != nil || next != nil {
		t.Fatalf("recorded hashes %v are not those of the sent files: %+v", slices.Collect(maps.Values(plan.nextHashes)), next)
	}
}
