package secrets

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestDiscoverServiceReferences(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	os := e.db.Org(e.a.org)

	// Replicate the exact multi-service topology: sluice + magpie-us + sluice-postgres-lax + worker.
	sluice := &core.Service{
		ID:        "svc_sluice",
		ProjectID: e.a.project,
		Slug:      "sluice",
		Name:      "sluice",
		Port:      8080,
		Public:    true,
		Source:    core.Source{Type: core.SourceImage, Image: "ghcr.io/acme/gateway:latest"},
	}
	sluice.Defaults()
	magpie := &core.Service{
		ID:        "svc_magpie",
		ProjectID: e.a.project,
		Slug:      "magpie-us",
		Name:      "magpie-us",
		Port:      3430,
		Public:    true,
		Source:    core.Source{Type: core.SourceImage, Image: "ghcr.io/acme/upstream:latest"},
	}
	magpie.Defaults()
	pg := &core.Service{
		ID:        "svc_pg",
		ProjectID: e.a.project,
		Slug:      "sluice-postgres-lax",
		Name:      "sluice-postgres-lax",
		Port:      5432,
		Stateful:  true,
		Source:    core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", Image: "postgres:17"},
	}
	pg.Defaults()
	worker := &core.Service{
		ID:        "svc_jobs",
		ProjectID: e.a.project,
		Slug:      "jobs",
		Name:      "jobs",
		Port:      9000,
		Source:    core.Source{Type: core.SourceImage, Image: "alpine:3"},
	}
	worker.Defaults()

	for _, svc := range []*core.Service{sluice, magpie, pg, worker} {
		must(t, os.CreateService(ctx, svc))
	}

	env, err := os.Environment(ctx, e.a.prod)
	must(t, err)
	pgHost := pg.ServiceHostname(*env)
	magpieHost := magpie.ServiceHostname(*env)
	magpiePublic := "magpie-us-production.acme.preview.example.com"
	sluicePublic := "app.example.com"

	// Org variable referenced via ${{ org.SHARED_UPSTREAM }} (scoped only to worker so sluice isn't affected).
	e.setOrg(t, e.a, "SHARED_UPSTREAM", "http://"+magpieHost+":3430", func(v *core.OrgVariable) {
		v.ServiceIDs = []string{worker.ID}
	})

	// sluice references pg via custom env var SLUICE_DB (internal hostname), and magpie via SLUICE_UPSTREAM_BASE_URL (slug:port).
	e.set(t, e.a, sluice.ID, "SLUICE_DB", "postgres://postgres:s3cr3t@"+pgHost+":5432/sluice?sslmode=disable", false)
	e.set(t, e.a, sluice.ID, "SLUICE_UPSTREAM_BASE_URL", "http://magpie-us:3430", false)
	// Self-reference & shared API key must NOT produce edges.
	e.set(t, e.a, sluice.ID, "SLUICE_PUBLIC_URL", "https://"+sluicePublic, false)
	e.set(t, e.a, sluice.ID, "SLUICE_UPSTREAM_API_KEY", "shared-secret-value-cb62", false)
	e.set(t, e.a, magpie.ID, "MAGPIE_WEB_KEY", "shared-secret-value-cb62", false)
	e.set(t, e.a, magpie.ID, "MAGPIE_PUBLIC_URL", "https://"+magpiePublic, false)
	// CORS allowlist on magpie referencing sluice's public domain must NOT create a reverse edge.
	e.set(t, e.a, magpie.ID, "CORS_ALLOWED_ORIGINS", "https://"+sluicePublic, false)
	// Plain text containing a slug name in a non-host variable must NOT false-match.
	e.set(t, e.a, magpie.ID, "APP_LABEL", "sluice", false)
	// worker references pg via libpq DSN, and magpie via ${{ org.SHARED_UPSTREAM }} expansion.
	e.set(t, e.a, worker.ID, "DSN", "host=sluice-postgres-lax port=5432 user=app dbname=app", false)
	e.set(t, e.a, worker.ID, "UPSTREAM", "${{ org.SHARED_UPSTREAM }}", false)
	// Database's own vars must never create outgoing edges from a DB.
	e.set(t, e.a, pg.ID, "POSTGRES_USER", "sluice", false)

	sources := []core.Service{*sluice, *magpie, *pg, *worker}
	targets := []ServiceRefTarget{
		{ServiceID: sluice.ID, Slug: sluice.Slug, Port: sluice.Port, InternalHosts: sluice.ServiceHostnames(*env), PublicHosts: []string{sluicePublic}},
		{ServiceID: magpie.ID, Slug: magpie.Slug, Port: magpie.Port, InternalHosts: magpie.ServiceHostnames(*env), PublicHosts: []string{magpiePublic}},
		{ServiceID: pg.ID, Slug: pg.Slug, Port: pg.Port, IsDatabase: true, InternalHosts: pg.ServiceHostnames(*env)},
		{ServiceID: worker.ID, Slug: worker.Slug, Port: worker.Port, InternalHosts: worker.ServiceHostnames(*env)},
	}

	refs, err := e.box.DiscoverServiceReferences(ctx, os, e.a.prod, sources, targets)
	must(t, err)

	got := map[[2]string]ServiceReference{}
	for _, r := range refs {
		got[[2]string{r.SourceServiceID, r.TargetServiceID}] = r
	}

	if len(got) != 4 {
		t.Fatalf("got %d refs, want 4: %+v", len(got), refs)
	}
	check := func(src, dst, wantKind, wantKey string) {
		t.Helper()
		r, ok := got[[2]string{src, dst}]
		if !ok {
			t.Fatalf("missing edge %s -> %s in %+v", src, dst, refs)
		}
		if r.MatchKind != wantKind {
			t.Fatalf("%s -> %s kind = %q, want %q", src, dst, r.MatchKind, wantKind)
		}
		found := false
		for _, k := range r.ViaKeys {
			if k == wantKey {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s -> %s via_keys = %v, want %q", src, dst, r.ViaKeys, wantKey)
		}
	}

	check(sluice.ID, pg.ID, RefMatchInternalHost, "SLUICE_DB")
	check(sluice.ID, magpie.ID, RefMatchSlug, "SLUICE_UPSTREAM_BASE_URL")
	check(worker.ID, pg.ID, RefMatchSlug, "DSN")
	check(worker.ID, magpie.ID, RefMatchInternalHost, "UPSTREAM")

	// Cross-org isolation: org B cannot discover org A's environment.
	if _, err := e.box.DiscoverServiceReferences(ctx, e.db.Org(e.b.org), e.a.prod, sources, targets); err == nil {
		t.Fatal("expected error for cross-org env")
	}
}

func TestDiscoverServiceReferencesFormatsAndPrecedence(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	os := e.db.Org(e.a.org)

	web := &core.Service{ID: "svc_frontend", ProjectID: e.a.project, Slug: "frontend", Name: "frontend", Port: 3000, Source: core.Source{Type: core.SourceImage, Image: "node:22"}}
	api := &core.Service{ID: "svc_backend", ProjectID: e.a.project, Slug: "backend", Name: "backend", Port: 8080, Source: core.Source{Type: core.SourceImage, Image: "golang:1.24"}}
	redis := &core.Service{ID: "svc_redis", ProjectID: e.a.project, Slug: "cache", Name: "cache", Port: 6379, Stateful: true, Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "redis", Image: "redis:7"}}
	for _, s := range []*core.Service{web, api, redis} {
		s.Defaults()
		must(t, os.CreateService(ctx, s))
	}
	env, err := os.Environment(ctx, e.a.prod)
	must(t, err)

	// Env-wide REDIS_ADDR points to cache:6379, but web overrides REDIS_ADDR to an external host (shadowing must win).
	e.set(t, e.a, "", "REDIS_ADDR", "cache:6379", false)
	e.set(t, e.a, web.ID, "REDIS_ADDR", "external.example.com:6379", false)
	// web calls api via public domain in API_URL, and bare host:port on wrong port should not match slug.
	e.set(t, e.a, web.ID, "API_URL", "https://api.example.com/v1", false)
	e.set(t, e.a, web.ID, "BAD_PORT", "cache:1234", false)
	// api uses Redis read-route port 6381 and explicit *_HOST key.
	e.set(t, e.a, api.ID, "CACHE_READ_ADDR", "cache:6381", false)
	e.set(t, e.a, api.ID, "CACHE_HOST", "cache", false)

	targets := []ServiceRefTarget{
		{ServiceID: web.ID, Slug: web.Slug, Port: web.Port, InternalHosts: web.ServiceHostnames(*env)},
		{ServiceID: api.ID, Slug: api.Slug, Port: api.Port, InternalHosts: api.ServiceHostnames(*env), PublicHosts: []string{"api.example.com"}},
		{ServiceID: redis.ID, Slug: redis.Slug, Port: redis.Port, IsDatabase: true, InternalHosts: redis.ServiceHostnames(*env)},
	}

	refs, err := e.box.DiscoverServiceReferences(ctx, os, e.a.prod, []core.Service{*web, *api, *redis}, targets)
	must(t, err)
	if len(refs) != 2 {
		t.Fatalf("got %d refs, want 2: %+v", len(refs), refs)
	}
	// Sorted by (source, target): svc_api -> svc_redis, svc_web -> svc_api.
	if refs[0].SourceServiceID != api.ID || refs[0].TargetServiceID != redis.ID || len(refs[0].ViaKeys) != 3 {
		t.Fatalf("refs[0] = %+v, want api->redis via [CACHE_HOST CACHE_READ_ADDR REDIS_ADDR]", refs[0])
	}
	if refs[1].SourceServiceID != web.ID || refs[1].TargetServiceID != api.ID || refs[1].MatchKind != RefMatchPublicDomain {
		t.Fatalf("refs[1] = %+v, want web->api via public_domain", refs[1])
	}
}

func TestDiscoverServiceReferencesParserEdgeCases(t *testing.T) {
	idx := buildRefIndex([]ServiceRefTarget{
		{
			ServiceID:     "svc_pg1",
			Slug:          "pg1",
			Port:          5432,
			IsDatabase:    true,
			InternalHosts: []string{"pg1.agent.berth.internal"},
		},
		{
			ServiceID:     "svc_pg2",
			Slug:          "pg2",
			Port:          5432,
			IsDatabase:    true,
			InternalHosts: []string{"pg2.agent.berth.internal"},
		},
		{
			ServiceID:     "svc_api",
			Slug:          "api",
			Port:          8080,
			InternalHosts: []string{"api.agent.berth.internal"},
		},
		{
			ServiceID:     "svc_worker",
			Slug:          "worker",
			Port:          0,
			InternalHosts: []string{"worker.agent.berth.internal"},
		},
		{
			ServiceID:   "svc_v6",
			Slug:        "v6",
			Port:        8080,
			PublicHosts: []string{"fd00::1"},
		},
	})

	cases := []struct {
		name string
		key  string
		val  string
		want map[string]string
	}{
		{
			name: "password with slash question hash parens brackets",
			key:  "DATABASE_URL",
			val:  "postgres://user:p/ss?w#d;x(1)[2]@pg1:5432/app?sslmode=disable",
			want: map[string]string{"svc_pg1": RefMatchSlug},
		},
		{
			name: "password with at before and after slash plus query email",
			key:  "DATABASE_URL",
			val:  "postgres://user:p@a/b@pg1:5432/app?notify=ops@api",
			want: map[string]string{"svc_pg1": RefMatchSlug},
		},
		{
			name: "plus driver scheme",
			key:  "SQLALCHEMY_URL",
			val:  "postgresql+asyncpg://user:pass@pg1.agent.berth.internal:5432/app",
			want: map[string]string{"svc_pg1": RefMatchInternalHost},
		},
		{
			name: "unquoted multi-host libpq dsn",
			key:  "PG_DSN",
			val:  "host=pg1,pg2 port=5432 dbname=app",
			want: map[string]string{"svc_pg1": RefMatchSlug, "svc_pg2": RefMatchSlug},
		},
		{
			name: "subdomain must not match berth internal host",
			key:  "NOTE",
			val:  "sub.api.agent.berth.internal",
			want: nil,
		},
		{
			name: "portless target must not match arbitrary bare slug:num",
			key:  "CONCURRENCY",
			val:  "worker:4",
			want: nil,
		},
		{
			name: "hosts plural key suffix",
			key:  "DB_HOSTS",
			val:  "pg1,pg2",
			want: map[string]string{"svc_pg1": RefMatchSlug, "svc_pg2": RefMatchSlug},
		},
		{
			name: "ipv6 literal host in url",
			key:  "V6_URL",
			val:  "http://[fd00::1]:8080/health",
			want: map[string]string{"svc_v6": RefMatchPublicDomain},
		},
		{
			name: "http path email must not match slug",
			key:  "PROFILE_URL",
			val:  "http://example.com:8080/users/alice@api",
			want: nil,
		},
		{
			name: "json array of urls",
			key:  "UPSTREAMS",
			val:  `["http://api:8080/v1","postgresql+psycopg://u:p@pg1:5432/db"]`,
			want: map[string]string{"svc_api": RefMatchSlug, "svc_pg1": RefMatchSlug},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := idx.matchValue(tc.key, tc.val)
			if len(got) != len(tc.want) {
				t.Fatalf("matchValue(%q, %q) = %v, want %v", tc.key, tc.val, got, tc.want)
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Fatalf("matchValue(%q, %q)[%q] = %q, want %q", tc.key, tc.val, k, got[k], v)
				}
			}
		})
	}
}
