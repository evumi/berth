package secrets

import (
	"context"
	"encoding/base64"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agent/redact"
	"github.com/evumi/berth/internal/core"
)

func (e *env) setOrg(t *testing.T, g graphIDs, key, value string, mod func(*core.OrgVariable)) *core.OrgVariable {
	t.Helper()
	ctx := context.Background()
	v := &core.OrgVariable{OrgID: g.org, Key: key, Production: true}
	if mod != nil {
		mod(v)
	}
	must(t, e.box.EncryptOrgVariable(ctx, v, []byte(value)))
	must(t, e.db.Org(g.org).SetOrgVariable(ctx, v))
	return v
}

func (e *env) preview(t *testing.T, g graphIDs) string {
	t.Helper()
	p := &core.Environment{ProjectID: g.project, Kind: core.EnvPreview, Name: "pr-7", PRNumber: 7}
	must(t, e.db.Org(g.org).CreateEnvironment(context.Background(), p))
	return p.ID
}

// Precedence, lowest first: org < environment-wide < service.
func TestResolveOrgPrecedence(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	a := e.a
	os := e.db.Org(a.org)
	e.setOrg(t, a, "DATABASE_URL", "postgres://org-shared-secret", nil)
	e.setOrg(t, a, "API_KEY", "org-api-key-secret", nil)
	e.setOrg(t, a, "SENTRY_DSN", "org-sentry-dsn-secret", func(v *core.OrgVariable) { v.BuildTime = true })
	e.set(t, a, "", "API_KEY", "env-api-key-secret", false)
	e.set(t, a, a.svc, "DATABASE_URL", "postgres://web-own-secret", false)

	tests := []struct {
		svc   string
		build bool
		want  map[string]string
	}{
		{a.svc, false, map[string]string{"DATABASE_URL": "postgres://web-own-secret", "API_KEY": "env-api-key-secret", "SENTRY_DSN": "org-sentry-dsn-secret"}},
		{a.svc2, false, map[string]string{"DATABASE_URL": "postgres://org-shared-secret", "API_KEY": "env-api-key-secret", "SENTRY_DSN": "org-sentry-dsn-secret"}},
		{a.svc2, true, map[string]string{"SENTRY_DSN": "org-sentry-dsn-secret"}},
		// No service: org variables are per service and never resolve env-wide.
		{"", false, map[string]string{"API_KEY": "env-api-key-secret"}},
	}
	for _, tc := range tests {
		resolve := e.box.Resolve
		if tc.build {
			resolve = e.box.ResolveBuild
		}
		got, red, err := resolve(ctx, os, a.prod, tc.svc)
		must(t, err)
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("svc=%q build=%v env = %v, want %v", tc.svc, tc.build, got, tc.want)
		}
		for _, v := range got {
			if !slices.Contains(red, v) {
				t.Fatalf("value of a resolved variable is not redacted: %v", red)
			}
		}
	}
}

// Rule 7: previews see an org variable only when it allows previews, and production-only
// values never reach a preview, by inheritance or by reference.
func TestResolveOrgPreviewIsolation(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	a := e.a
	os := e.db.Org(a.org)
	prev := e.preview(t, a)
	e.setOrg(t, a, "PROD_ONLY", "production-only-secret", nil)
	e.setOrg(t, a, "SHARED", "previews-allowed-secret", func(v *core.OrgVariable) { v.Previews = true })
	e.setOrg(t, a, "PREVIEW_ONLY", "preview-only-secret", func(v *core.OrgVariable) { v.Production, v.Previews = false, true })
	e.set(t, graphIDs{a.org, a.project, prev, a.svc, a.svc2}, "", "REF", "${{ org.PROD_ONLY }}", false)

	got, red, err := e.box.Resolve(ctx, os, prev, a.svc)
	must(t, err)
	want := map[string]string{"SHARED": "previews-allowed-secret", "PREVIEW_ONLY": "preview-only-secret", "REF": "${{ org.PROD_ONLY }}"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("preview env = %v, want %v", got, want)
	}
	if slices.Contains(red, "production-only-secret") {
		t.Fatal("production-only value decrypted for a preview")
	}
	got, _, err = e.box.Resolve(ctx, os, a.prod, a.svc)
	must(t, err)
	if want := map[string]string{"PROD_ONLY": "production-only-secret", "SHARED": "previews-allowed-secret"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("production env = %v, want %v", got, want)
	}
}

func TestResolveOrgScopeAndReferences(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	a := e.a
	os := e.db.Org(a.org)
	e.setOrg(t, a, "WEB_TOKEN", "web-scoped-token-secret", func(v *core.OrgVariable) { v.ServiceIDs = []string{a.svc} })
	e.setOrg(t, a, "PROJECT_TOKEN", "project-scoped-secret", func(v *core.OrgVariable) { v.ProjectIDs = []string{a.project} })
	e.setOrg(t, a, "DB_PASSWORD", "org-db-password", nil)
	e.set(t, a, "", "DATABASE_URL", "postgres://app:${{ org.DB_PASSWORD }}@db/app", false)
	e.set(t, a, a.svc2, "BORROWED", "${{org.WEB_TOKEN}}", false)

	got, red, err := e.box.Resolve(ctx, os, a.prod, a.svc)
	must(t, err)
	if got["WEB_TOKEN"] != "web-scoped-token-secret" || got["PROJECT_TOKEN"] != "project-scoped-secret" || got["DATABASE_URL"] != "postgres://app:org-db-password@db/app" {
		t.Fatalf("web env = %v", got)
	}
	// The referenced value is redacted on its own, not only inside the longer value.
	if !slices.Contains(red, "org-db-password") || !slices.Contains(red, "postgres://app:org-db-password@db/app") {
		t.Fatalf("redact = %v", red)
	}
	got, _, err = e.box.Resolve(ctx, os, a.prod, a.svc2)
	must(t, err)
	if _, ok := got["WEB_TOKEN"]; ok || got["BORROWED"] != "${{org.WEB_TOKEN}}" {
		t.Fatalf("a service-scoped value reached another service: %v", got)
	}
	// Another org's services never see A's org variables.
	b := e.b
	got, _, err = e.box.Resolve(ctx, e.db.Org(b.org), b.prod, b.svc)
	must(t, err)
	if len(got) != 0 {
		t.Fatalf("org B resolved %v", got)
	}
	settings, err := e.box.ResolveSettings(ctx, os, a.prod, a.svc)
	must(t, err)
	if len(settings) != 0 {
		t.Fatalf("settings %v", settings)
	}
}

func TestResolveOrgSkipsDatabaseServices(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	a := e.a
	os := e.db.Org(a.org)
	db := &core.Service{ProjectID: a.project, Slug: "pg", Name: "pg", Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "postgres", Image: "postgres:17"}}
	db.Defaults()
	must(t, os.CreateService(ctx, db))
	e.setOrg(t, a, "POSTGRES_PASSWORD", "org-wide-value", nil)
	got, _, err := e.box.Resolve(ctx, os, a.prod, db.ID)
	must(t, err)
	if _, ok := got["POSTGRES_PASSWORD"]; ok {
		t.Fatal("a database service inherited an org variable")
	}
}

func TestRevealOrgVariable(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	v := e.setOrg(t, e.a, "API_KEY", "org-api-key-secret", nil)
	got, err := e.box.RevealOrgVariable(ctx, e.db.Org(e.a.org), v.ID)
	must(t, err)
	if got != "org-api-key-secret" {
		t.Fatal("reveal returned the wrong value")
	}
	if _, err := e.box.RevealOrgVariable(ctx, e.db.Org(e.b.org), v.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org reveal: %v", err)
	}
	// The ciphertext is bound to its key: copied under another key it does not open.
	moved := *v
	moved.Key = "OTHER"
	if _, err := e.box.decryptOrgVariable(ctx, &moved); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("ciphertext opened under another key: %v", err)
	}
	if v.Last4 != "et" { // 18 characters: last 2
		t.Fatalf("last4 %q", v.Last4)
	}
}

// The redact list of a service that inherits or references org values masks them, and their
// encodings, in the agent's log redactor.
func TestResolveOrgRedaction(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	a := e.a
	e.setOrg(t, a, "INHERITED", "inherited-org-secret", nil)
	e.setOrg(t, a, "REFERENCED", "referenced-org-secret", nil)
	e.set(t, a, a.svc2, "URL", "https://u:${{ org.REFERENCED }}@example.com", false)
	_, red, err := e.box.Resolve(ctx, e.db.Org(a.org), a.prod, a.svc2)
	must(t, err)
	r := redact.New(red)
	line := "boot inherited-org-secret referenced-org-secret " + base64.StdEncoding.EncodeToString([]byte("referenced-org-secret"))
	if got := r.String(line); strings.Contains(got, "secret") {
		t.Fatalf("log line not redacted: %q", got)
	}
}

// A build-time variable that references a runtime-only org secret does not pull it into the
// build: the reference stays literal and the value is never decrypted for the build.
func TestResolveBuildOrgReferencesBuildTimeOnly(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	a := e.a
	e.setOrg(t, a, "RUNTIME_ONLY", "runtime-only-org-secret", nil)
	e.setOrg(t, a, "BUILD_TOKEN", "build-time-org-secret", func(v *core.OrgVariable) { v.BuildTime = true })
	e.set(t, a, a.svc, "BUILD_REF", "${{ org.RUNTIME_ONLY }}", true)
	e.set(t, a, a.svc, "BUILD_OK", "${{ org.BUILD_TOKEN }}", true)
	got, red, err := e.box.ResolveBuild(ctx, e.db.Org(a.org), a.prod, a.svc)
	must(t, err)
	if got["BUILD_REF"] != "${{ org.RUNTIME_ONLY }}" || got["BUILD_OK"] != "build-time-org-secret" {
		t.Fatalf("build env = %v", got)
	}
	if slices.Contains(red, "runtime-only-org-secret") {
		t.Fatal("runtime-only org value reached the build")
	}
	run, _, err := e.box.Resolve(ctx, e.db.Org(a.org), a.prod, a.svc)
	must(t, err)
	if run["BUILD_REF"] != "runtime-only-org-secret" {
		t.Fatalf("runtime reference = %q", run["BUILD_REF"])
	}
}
