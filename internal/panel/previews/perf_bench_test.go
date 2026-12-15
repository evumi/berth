package previews

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

func BenchmarkPreviewWakePassthrough(b *testing.B) {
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
	prod, err := os.CreateProject(ctx, proj)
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
	// 50 production domains + 50 preview environments with domains = 100 domains across environments.
	for i := range 50 {
		if err := os.CreateDomain(ctx, &core.Domain{
			ServiceID: svc.ID, EnvironmentID: prod.ID,
			Hostname: fmt.Sprintf("prod-%03d.example.com", i),
		}); err != nil {
			b.Fatal(err)
		}
		pe := &core.Environment{
			ProjectID: proj.ID,
			Kind:      core.EnvPreview,
			Name:      fmt.Sprintf("pr-%d", i+1),
			PRNumber:  i + 1,
			PRRepoID:  42,
			Status:    core.EnvSleeping,
		}
		if err := os.CreateEnvironment(ctx, pe); err != nil {
			b.Fatal(err)
		}
		if err := os.CreateDomain(ctx, &core.Domain{
			ServiceID: svc.ID, EnvironmentID: pe.ID,
			Hostname: fmt.Sprintf("web-pr-%d.benchorg.preview.example.com", i+1),
		}); err != nil {
			b.Fatal(err)
		}
	}

	m := New(Config{}, Deps{Store: db})
	h := m.WakeHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Prime cache once.
	primeReq := httptest.NewRequest(http.MethodGet, "http://panel.example.com/api/v1/projects", nil)
	primeReq.Host = "panel.example.com"
	h.ServeHTTP(httptest.NewRecorder(), primeReq)

	var counter atomic.Int64

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		req := httptest.NewRequest(http.MethodGet, "http://panel.example.com/api/v1/projects", nil)
		req.Host = "panel.example.com"
		for pb.Next() {
			// Simulate periodic cache TTL expirations under concurrent request load.
			if counter.Add(1)%256 == 0 {
				m.hosts.invalidate()
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				b.Errorf("status = %d", w.Code)
				return
			}
		}
	})
}
