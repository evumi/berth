package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/ids"
	quotapkg "github.com/evumi/berth/internal/panel/quota"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/staticstore"
	"github.com/evumi/berth/internal/panel/store/sqlite"
	"github.com/evumi/berth/internal/staticbundle"
)

func BenchmarkBuildReplicaSeries7d(b *testing.B) {
	now := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	since := now.Add(-7 * 24 * time.Hour)
	const n = 10080

	baseSet := make(map[int64]time.Time, n)
	for i := range n {
		t := since.Add(time.Duration(i) * time.Minute)
		baseSet[t.UnixNano()] = t
	}
	events := make([]core.ScaleEvent, 20)
	for i := range events {
		at := now.Add(-time.Duration(i+1) * 6 * time.Hour)
		events[i] = core.ScaleEvent{At: at, From: (i % 3) + 1, To: ((i + 1) % 3) + 1}
		baseSet[at.UnixNano()] = at
	}
	baseSet[since.UnixNano()] = since
	baseSet[now.UnixNano()] = now

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		series := buildReplicaSeries(since, now, 2, events, baseSet)
		if len(series) != len(baseSet) {
			b.Fatalf("len = %d, want %d", len(series), len(baseSet))
		}
	}
}

type benchAPIEnv struct {
	db      *sqlite.DB
	s       *server
	routes  http.Handler
	box     *secrets.Box
	org     *core.Org
	project *core.Project
	prod    *core.Environment
	svc     *core.Service
	cookie  *http.Cookie
	csrf    string
}

func newBenchAPIEnv(b *testing.B) *benchAPIEnv {
	b.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(filepath.Join(b.TempDir(), "berth.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = db.Close() })

	kek := make([]byte, 32)
	_, _ = rand.Read(kek)
	box, err := secrets.New(kek, db.System())
	if err != nil {
		b.Fatal(err)
	}

	user := &core.User{Email: "owner@example.com", Name: "Owner", PasswordHash: "x"}
	if err := db.System().CreateUser(ctx, user); err != nil {
		b.Fatal(err)
	}
	orgID := ids.New(ids.Org)
	orgKey, err := box.NewOrgKey(orgID)
	if err != nil {
		b.Fatal(err)
	}
	org := &core.Org{ID: orgID, Slug: "benchorg", Name: "Bench"}
	if err := db.System().CreateOrg(ctx, org, user.ID, orgKey); err != nil {
		b.Fatal(err)
	}
	osStore := db.Org(org.ID)
	proj := &core.Project{Slug: "app", Name: "App"}
	prod, err := osStore.CreateProject(ctx, proj)
	if err != nil {
		b.Fatal(err)
	}
	svc := &core.Service{
		ProjectID: proj.ID, Slug: "web", Name: "web", Port: 8080, Public: true,
		Source: core.Source{Type: core.SourceImage, Image: "nginx:alpine"},
	}
	svc.Defaults()
	if err := osStore.CreateService(ctx, svc); err != nil {
		b.Fatal(err)
	}

	ss := staticstore.New(staticstore.Config{DataDir: b.TempDir()}, db, box, nil)
	d := Deps{
		Store:         db,
		Secrets:       box,
		Deploys:       &fakeDeploys{},
		Routes:        &fakeRoutes{},
		Certs:         &fakeRoutes{},
		StaticStore:   ss,
		DefaultQuotas: quotapkg.Builtin,
		BaseDomain:    "berth.test",
	}
	s := newServer(d)
	s.staticReads.limit = 1_000_000

	rawTok, tokHash := auth.NewToken()
	if err := db.System().CreateSession(ctx, tokHash, user.ID, time.Now().UTC().Add(24*time.Hour)); err != nil {
		b.Fatal(err)
	}

	return &benchAPIEnv{
		db:      db,
		s:       s,
		routes:  s.routes(),
		box:     box,
		org:     org,
		project: proj,
		prod:    prod,
		svc:     svc,
		cookie:  &http.Cookie{Name: auth.SessionCookie, Value: rawTok},
		csrf:    "bench-csrf-token",
	}
}

func BenchmarkStaticFileReadAPI(b *testing.B) {
	ctx := context.Background()
	env := newBenchAPIEnv(b)
	osStore := env.db.Org(env.org.ID)

	site := &core.Service{
		ProjectID: env.project.ID, Slug: "docs", Name: "Docs", Public: true,
		Kind:   core.ServiceKindStatic,
		Source: core.Source{Type: core.SourceStatic},
		Static: core.DefaultStaticConfig(),
	}
	site.Defaults()
	if err := osStore.CreateService(ctx, site); err != nil {
		b.Fatal(err)
	}

	// Pack a 20 MiB local .site bundle containing a 20 MiB .bin blob + a 2 KiB hello.txt file.
	srcDir := b.TempDir()
	bigBlob := make([]byte, 20<<20)
	for i := 0; i < len(bigBlob); i += 4096 {
		bigBlob[i] = byte(i >> 12)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "payload.bin"), bigBlob, 0o600); err != nil {
		b.Fatal(err)
	}
	helloData := bytes.Repeat([]byte("hello static world!\n"), 100) // 2 KiB
	if err := os.WriteFile(filepath.Join(srcDir, "hello.txt"), helloData, 0o600); err != nil {
		b.Fatal(err)
	}
	packPath := filepath.Join(b.TempDir(), "bundle.site")
	packRes, err := staticbundle.PackDir(srcDir, packPath, staticbundle.PackOptions{})
	if err != nil {
		b.Fatal(err)
	}

	dep := &core.Deployment{
		ServiceID:     site.ID,
		EnvironmentID: env.prod.ID,
		Trigger:       "upload",
		Status:        core.DeployLive,
	}
	if err := osStore.CreateDeployment(ctx, dep); err != nil {
		b.Fatal(err)
	}
	loc, err := env.s.d.StaticStore.PutFileForService(ctx, env.org.ID, env.project.ID, dep.ID, packPath, packRes.SHA256, site.Static, "bench")
	if err != nil {
		b.Fatal(err)
	}
	bundle := &core.StaticBundle{
		DeploymentID:  dep.ID,
		OrgID:         env.org.ID,
		ServiceID:     site.ID,
		EnvironmentID: env.prod.ID,
		SHA256:        loc.SHA256,
		SizeBytes:     loc.SizeBytes,
		FileCount:     packRes.FileCount,
		Backend:       loc.Backend,
		StorageKey:    loc.StorageKey,
		CreatedAt:     time.Now().UTC(),
	}
	if err := osStore.PutStaticBundle(ctx, bundle); err != nil {
		b.Fatal(err)
	}
	if err := osStore.SetDeploymentStaticBundle(ctx, dep.ID, dep.ID, loc.SHA256, loc.SizeBytes, packRes.FileCount, loc.Backend, loc.StorageKey, string(packRes.RulesJSON)); err != nil {
		b.Fatal(err)
	}

	urlPath := fmt.Sprintf("/api/v1/orgs/%s/deployments/%s/static-files/hello.txt", env.org.ID, dep.ID)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, urlPath, nil)
		req.AddCookie(env.cookie)
		w := httptest.NewRecorder()
		env.routes.ServeHTTP(w, req)
		if w.Code != http.StatusOK || w.Body.Len() != len(helloData) {
			b.Fatalf("status=%d len=%d want=%d", w.Code, w.Body.Len(), len(helloData))
		}
	}
}

func BenchmarkPutVariablesBulk(b *testing.B) {
	env := newBenchAPIEnv(b)

	type item struct {
		Key       string `json:"key"`
		Value     string `json:"value"`
		ServiceID string `json:"service_id"`
	}
	items := make([]item, 100)
	for i := range items {
		items[i] = item{
			Key:   fmt.Sprintf("APP_CONFIG_VAR_%03d", i),
			Value: fmt.Sprintf("secret-value-for-benchmark-%03d-abcdef123456", i),
		}
	}
	payload, err := json.Marshal(map[string]any{"items": items})
	if err != nil {
		b.Fatal(err)
	}
	urlPath := fmt.Sprintf("/api/v1/orgs/%s/environments/%s/variables", env.org.ID, env.prod.ID)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodPut, urlPath, bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(auth.CSRFHeader, env.csrf)
		req.AddCookie(env.cookie)
		req.AddCookie(&http.Cookie{Name: auth.CSRFCookie, Value: env.csrf})
		w := httptest.NewRecorder()
		env.routes.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
	}
}
