package objectstorage

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/duckdb"
	"github.com/evumi/berth/internal/panel/secrets"
)

func TestBoundDuckDBRuntimeSecrets(t *testing.T) {
	for _, preview := range []bool{false, true} {
		t.Run(map[bool]string{false: "production", true: "preview"}[preview], func(t *testing.T) {
			f := setup(t)
			f.live(t)
			ctx := context.Background()
			scoped := f.st.Org("org1")
			environment := f.prod
			if preview {
				environment = f.preview
			}
			svc := &core.Service{ID: "analytics", ProjectID: "project", Name: "Analytics", Source: core.Source{Type: core.SourceImage, Image: "analytics:test"}, DuckDB: &core.DuckDB{MountPath: "/data/analytics", Storage: core.DuckDBStorageR2, Writer: duckdb.WriterLease, R2: &core.DuckDBR2{Bucket: "state", Endpoint: "s3-shop-production.acme.example.com", Region: "us-east-1", Prefix: "analytics"}}}
			must(t, scoped.CreateService(ctx, svc))
			bucket, err := f.m.CreateBucket(ctx, "org1", "project", environment.ID, BucketInput{Name: "state"}, "user")
			must(t, err)
			binding, err := f.m.Bind(ctx, "org1", "project", environment.ID, BindingInput{ServiceID: svc.ID, Bucket: bucket.ID, Permission: "write"}, "user")
			must(t, err)
			box, err := secrets.New(make([]byte, 32), f.st.System())
			must(t, err)
			resolver := RuntimeSecrets{Box: box, Storage: f.m}
			values, redact, err := resolver.Resolve(ctx, scoped, environment.ID, svc.ID)
			must(t, err)
			if values[duckdb.StorageKey] != "s3" || values[duckdb.BindingKey] != binding.ID || values[duckdb.AccessKeyIDKey] == "" || values[duckdb.SecretAccessKeyKey] == "" {
				t.Fatal("bound credentials did not reach deployment validation")
			}
			if !slices.Contains(redact, values[duckdb.AccessKeyIDKey]) || !slices.Contains(redact, values[duckdb.SecretAccessKeyKey]) {
				t.Fatal("storage credentials were not redacted")
			}
			if want := duckdb.EnvPrefix("analytics", environment); values[duckdb.PrefixKey] != want {
				t.Fatalf("deployment prefix %q, want %q", values[duckdb.PrefixKey], want)
			}
			build, buildRedact, err := resolver.ResolveBuild(ctx, scoped, environment.ID, svc.ID)
			must(t, err)
			if len(build) != 0 || len(buildRedact) != 0 {
				t.Fatal("runtime binding leaked into build resolution")
			}
			if preview {
				return
			}
			previewValues, _, err := resolver.Resolve(ctx, scoped, f.preview.ID, svc.ID)
			must(t, err)
			if previewValues["BERTH_S3_ACCESS_KEY_ID"] != "" {
				t.Fatal("production binding leaked into preview")
			}
			original := &agentpb.RunContainer{Labels: map[string]string{"berth.org": "org1", "berth.service": svc.ID, "berth.env": environment.ID}, Env: values, Redact: redact}
			// A key rotated between queueing and dispatch must replace the derived DuckDB keys too.
			document, err := load(ctx, scoped, "project")
			must(t, err)
			document.Bindings[0].Secret, err = f.m.seal(ctx, "org1", "project/binding/"+binding.ID, credential{AccessKey: "rotated-access", SecretKey: "rotated-secret"})
			must(t, err)
			must(t, f.m.save(ctx, scoped, "project", document))
			refreshed, err := f.m.PrepareRun(ctx, original)
			must(t, err)
			if refreshed.Env[duckdb.AccessKeyIDKey] != "rotated-access" || refreshed.Env[duckdb.SecretAccessKeyKey] != "rotated-secret" {
				t.Fatal("dispatch retained stale derived credentials")
			}
			if !slices.Contains(refreshed.Redact, "rotated-secret") {
				t.Fatal("rotated credential was not redacted")
			}
			if original.Env[duckdb.SecretAccessKeyKey] == "rotated-secret" {
				t.Fatal("dispatch mutated the queued input")
			}
			document.Bindings[0].Status = "revoked"
			must(t, f.m.save(ctx, scoped, "project", document))
			if _, err = f.m.PrepareRun(ctx, original); err == nil || !strings.Contains(err.Error(), "revoked") {
				t.Fatalf("revoked binding was accepted: %v", err)
			}
		})
	}
}

func TestRuntimeSecretsRemainOrgScoped(t *testing.T) {
	f := setup(t)
	f.live(t)
	ctx := context.Background()
	must(t, f.st.Org("org1").CreateService(ctx, &core.Service{ID: "app", ProjectID: "project", Name: "App"}))
	must(t, f.st.System().CreateOrg(ctx, &core.Org{ID: "org2", Slug: "other"}, "other", nil))
	box, err := secrets.New(make([]byte, 32), f.st.System())
	must(t, err)
	resolver := RuntimeSecrets{Box: box, Storage: f.m}
	if _, _, err = resolver.Resolve(ctx, f.st.Org("org2"), f.prod.ID, "app"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-tenant lookup: %v", err)
	}
}
