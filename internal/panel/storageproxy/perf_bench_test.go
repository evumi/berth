package storageproxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

func BenchmarkStorageProxyPanelPassthrough(b *testing.B) {
	ctx := context.Background()
	db, err := sqlite.Open(filepath.Join(b.TempDir(), "berth.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = db.Close() })

	user := &core.User{Email: "bench@example.com", Name: "Bench", PasswordHash: "x"}
	if err := db.System().CreateUser(ctx, user); err != nil {
		b.Fatal(err)
	}
	org := &core.Org{Slug: "benchorg", Name: "Bench"}
	if err := db.System().CreateOrg(ctx, org, user.ID, &core.OrgKey{WrappedDEK: []byte("wrapped-key"), KEKVersion: 1}); err != nil {
		b.Fatal(err)
	}
	os := db.Org(org.ID)
	proj := &core.Project{Slug: "app", Name: "App"}
	env, err := os.CreateProject(ctx, proj)
	if err != nil {
		b.Fatal(err)
	}
	svc := &core.Service{
		ProjectID: proj.ID, Slug: "web", Name: "web", Port: 8080, Public: true,
		Source: core.Source{Type: core.SourceImage, Image: "nginx:alpine"},
	}
	svc.Defaults()
	if err := os.CreateService(ctx, svc); err != nil {
		b.Fatal(err)
	}
	for i := range 200 {
		d := &core.Domain{
			ServiceID:     svc.ID,
			EnvironmentID: env.ID,
			Hostname:      fmt.Sprintf("app-%03d.example.com", i),
		}
		if i < 10 {
			d.StorageBucket = fmt.Sprintf("bucket-%03d", i)
		}
		if err := os.CreateDomain(ctx, d); err != nil {
			b.Fatal(err)
		}
	}

	h := New(Config{
		Store: db,
		Next:  http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }),
	})
	b.Cleanup(h.transport.CloseIdleConnections)

	req := httptest.NewRequest(http.MethodGet, "http://panel.example.com/api/v1/projects", nil)
	req.Host = "panel.example.com"

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("status = %d", w.Code)
		}
	}
}

func BenchmarkStorageProxyPublicBucketCached(b *testing.B) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	defer upstream.Close()
	addr := strings.TrimPrefix(upstream.URL, "http://")
	h, _ := fixture(b, addr)
	defer h.transport.CloseIdleConnections()

	req := httptest.NewRequest(http.MethodGet, "http://files.example.com/asset.txt", nil)
	req.Host = "files.example.com"
	// Warm route + bucket caches.
	w0 := httptest.NewRecorder()
	h.ServeHTTP(w0, req)
	if w0.Code != http.StatusOK {
		b.Fatalf("warmup status = %d", w0.Code)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("status = %d", w.Code)
		}
	}
}
