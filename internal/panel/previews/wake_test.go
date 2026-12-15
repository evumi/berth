package previews

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

func TestWakeHostCacheInvalidateAndMaxStale(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "berth.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	user := &core.User{Email: "wake@example.com", Name: "Wake", PasswordHash: "x"}
	if err := db.System().CreateUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	org := &core.Org{Slug: "wakeorg", Name: "Wake"}
	if err := db.System().CreateOrg(ctx, org, user.ID, &core.OrgKey{WrappedDEK: []byte("wrapped"), KEKVersion: 1}); err != nil {
		t.Fatal(err)
	}
	os := db.Org(org.ID)
	proj := &core.Project{Slug: "app", Name: "App"}
	if _, err := os.CreateProject(ctx, proj); err != nil {
		t.Fatal(err)
	}
	svc := &core.Service{
		ProjectID: proj.ID, Slug: "web", Name: "web", Port: 8080, Public: true,
		Source: core.Source{Type: core.SourceImage, Image: "nginx:alpine"},
	}
	svc.Defaults()
	if err := os.CreateService(ctx, svc); err != nil {
		t.Fatal(err)
	}
	pe := &core.Environment{
		ProjectID: proj.ID,
		Kind:      core.EnvPreview,
		Name:      "pr-1",
		PRNumber:  1,
		PRRepoID:  42,
		Status:    core.EnvSleeping,
	}
	if err := os.CreateEnvironment(ctx, pe); err != nil {
		t.Fatal(err)
	}
	host := "web-pr-1.wakeorg.example.com"
	if err := os.CreateDomain(ctx, &core.Domain{
		ServiceID: svc.ID, EnvironmentID: pe.ID, Hostname: host, Generated: true,
	}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	m := New(Config{
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
	}, Deps{Store: db})
	h := m.WakeHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(299)
	}))

	// 1. Prime cache: preview is sleeping.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = host
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "预览环境已暂停") {
		t.Fatalf("initial wake page = %d %s", rec.Code, rec.Body.String())
	}

	// 2. Transition preview to EnvActive and call invalidate(): the VERY NEXT request must reload synchronously.
	if err := os.UpdateEnvironmentStatus(ctx, pe.ID, core.EnvSleeping, core.EnvActive, "", now); err != nil {
		t.Fatal(err)
	}
	m.hosts.invalidate()

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = host
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "正在启动预览环境") || !strings.Contains(rec.Body.String(), `http-equiv="refresh"`) {
		t.Fatalf("after invalidate() wake page = %d %s", rec.Code, rec.Body.String())
	}

	// 3. Delete preview in DB WITHOUT invalidate() and advance clock past hard max-stale (>10s):
	// must reload synchronously and pass through to next.
	if err := os.UpdateEnvironmentStatus(ctx, pe.ID, core.EnvActive, core.EnvDeleted, "", now); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	now = now.Add(hostCacheMaxStale + time.Second)
	mu.Unlock()

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = host
	h.ServeHTTP(rec, req)
	if rec.Code != 299 {
		t.Fatalf("after max-stale elapsed status = %d, want 299 (Next)", rec.Code)
	}
}
