package objectstorage

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestPrepareStaticBucketAndDisableGuards(t *testing.T) {
	ctx := context.Background()
	f := setup(t)

	// 1. Storage not enabled: fails when autoEnable=false.
	if _, err := f.m.PrepareStaticBucket(ctx, "org1", "project", "static-sites", false, "user"); err == nil {
		t.Fatal("expected error when storage disabled and autoEnable=false")
	}

	// 2. Auto-enable from none -> provisioning (VaultS3 has no running healthy instance yet).
	prep, err := f.m.PrepareStaticBucket(ctx, "org1", "project", "static-sites", true, "user")
	if err != nil {
		t.Fatalf("PrepareStaticBucket autoEnable: %v", err)
	}
	if !prep.AutoEnabled || !prep.Enabled || prep.Status != "provisioning" || prep.BucketBound {
		t.Fatalf("unexpected provisioning prepare result: %+v", prep)
	}

	// 3. While provisioning, re-preparing accepts a different desired bucket cleanly.
	prep2, err := f.m.PrepareStaticBucket(ctx, "org1", "project", "docs-assets", true, "user")
	if err != nil {
		t.Fatalf("PrepareStaticBucket while provisioning: %v", err)
	}
	if prep2.AutoEnabled || prep2.Status != "provisioning" {
		t.Fatalf("unexpected second prepare result: %+v", prep2)
	}

	// 4. Bring the VaultS3 instance healthy so storage becomes ready.
	v, err := f.m.Get(ctx, "org1", "project", "")
	must(t, err)
	must(t, f.st.Org("org1").CreateInstance(ctx, &core.Instance{
		ID: "inst_s3", ServiceID: v.ServiceID, EnvironmentID: f.prod.ID, NodeID: "node1",
		State: core.InstanceHealthy, Weight: 100, BackendAddr: "100.64.0.1:9000",
	}))

	// EnsureStaticBucket creates the bound bucket automatically once VaultS3 is reachable.
	if err := f.m.EnsureStaticBucket(ctx, "org1", "project", "docs-assets", "user"); err != nil {
		t.Fatalf("EnsureStaticBucket: %v", err)
	}

	// Put / Open / Delete static bundle object through VaultS3.
	payload := []byte("hello-static-bundle")
	must(t, f.m.PutStaticObject(ctx, "org1", "project", "docs-assets", "org1/dep1.site", bytes.NewReader(payload), int64(len(payload))))
	rc, err := f.m.OpenStaticObject(ctx, "org1", "project", "docs-assets", "org1/dep1.site")
	must(t, err)
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != string(payload) {
		t.Fatalf("OpenStaticObject got %q", got)
	}
	must(t, f.m.DeleteStaticObject(ctx, "org1", "project", "docs-assets", "org1/dep1.site"))

	// 5. Disable guard: a static site service bound to internal_s3 blocks Disable,
	// AND toggling the bound bucket public is refused (P1-19).
	staticSvc := &core.Service{
		ID: "svc_static", ProjectID: "project", Name: "web", Kind: core.ServiceKindStatic,
		Static: &core.StaticConfig{
			OutputDir:      "dist",
			StorageBackend: core.StaticStorageInternalS3,
			StorageBucket:  "docs-assets",
		},
	}
	must(t, f.st.Org("org1").CreateService(ctx, staticSvc))
	if _, err := f.m.Disable(ctx, "org1", "project", ""); errStatus(err) != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when static service bound, got %v", err)
	}
	vNow, err := f.m.Get(ctx, "org1", "project", "")
	must(t, err)
	pubTrue := true
	if _, err := f.m.PatchBucketSettings(ctx, "org1", "project", "", vNow.Buckets[0].ID, &pubTrue, nil, "user"); errStatus(err) != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when toggling static-bound bucket public, got %v", err)
	}

	// Unbind service -> now test org static storage override guard.
	staticSvc.Static.StorageBackend = core.StaticStorageLocal
	must(t, f.st.Org("org1").UpdateService(ctx, staticSvc))
	must(t, f.st.Org("org1").PutOrgStaticStorage(ctx, &core.StaticStorageConfig{
		Backend:   core.StaticStorageInternalS3,
		ProjectID: "project",
		Bucket:    "docs-assets",
	}))
	if _, err := f.m.Disable(ctx, "org1", "project", ""); errStatus(err) != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when org static storage bound, got %v", err)
	}

	// Clear org override -> test platform static storage guard.
	must(t, f.st.Org("org1").DeleteOrgStaticStorage(ctx))
	raw, _ := json.Marshal(map[string]any{
		"backend":    "internal_s3",
		"org_id":     "org1",
		"project_id": "project",
		"bucket":     "docs-assets",
	})
	must(t, f.st.System().PutSystemSetting(ctx, "static_storage", raw))
	if _, err := f.m.Disable(ctx, "org1", "project", ""); errStatus(err) != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when platform static storage bound, got %v", err)
	}

	// Clear platform binding -> stored static_bundles referencing this project still block Disable (P1-19).
	must(t, f.st.System().PutSystemSetting(ctx, "static_storage", []byte(`{"backend":"local"}`)))
	must(t, f.st.Org("org1").CreateDeployment(ctx, &core.Deployment{
		ID: "dep_bound", ProjectID: "project", ServiceID: staticSvc.ID, EnvironmentID: f.prod.ID, Status: core.DeployLive, Trigger: "manual",
	}))
	must(t, f.st.Org("org1").PutStaticBundle(ctx, &core.StaticBundle{
		DeploymentID: "dep_bound", ServiceID: staticSvc.ID, EnvironmentID: f.prod.ID,
		SHA256: "abc", SizeBytes: 10, FileCount: 1,
		Backend: core.StaticStorageInternalS3, StorageKey: "org1/project/docs-assets/org1/dep_bound.site",
	}))
	if _, err := f.m.Disable(ctx, "org1", "project", ""); errStatus(err) != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when stored static_bundles reference project, got %v", err)
	}
	must(t, f.st.Org("org1").DeleteStaticBundle(ctx, "dep_bound"))

	// Now Disable succeeds!
	if _, err := f.m.Disable(ctx, "org1", "project", ""); err != nil {
		t.Fatalf("expected Disable to succeed after unbinding static sites, got %v", err)
	}

	// P1-6: Failed VaultS3 status fails immediately in PrepareStaticBucket and EnsureStaticBucket.
	d, err := load(ctx, f.st.Org("org1"), "project")
	must(t, err)
	d.Enabled = true
	d.Status = "failed"
	d.Error = "disk full"
	must(t, f.m.save(ctx, f.st.Org("org1"), "project", d))
	if _, err := f.m.PrepareStaticBucket(ctx, "org1", "project", "docs-assets", true, "user"); errStatus(err) != http.StatusConflict {
		t.Fatalf("expected immediate 409 on failed status in PrepareStaticBucket, got %v", err)
	}
	if err := f.m.EnsureStaticBucket(ctx, "org1", "project", "docs-assets", "user"); errStatus(err) != http.StatusConflict {
		t.Fatalf("expected immediate 409 on failed status in EnsureStaticBucket, got %v", err)
	}

	// P1-7: Re-enabling previously disabled "attached" VaultS3 via PrepareStaticBucket preserves "attached" mode.
	d.Enabled = false
	d.Mode = "attached"
	d.Status = "disabled"
	d.Error = ""
	must(t, f.m.save(ctx, f.st.Org("org1"), "project", d))
	prepRe, err := f.m.PrepareStaticBucket(ctx, "org1", "project", "docs-assets", true, "user")
	if err != nil {
		t.Fatalf("re-enable attached VaultS3 via PrepareStaticBucket: %v", err)
	}
	if !prepRe.AutoEnabled {
		t.Fatalf("expected AutoEnabled=true on re-enable: %+v", prepRe)
	}
	vAfter, err := f.m.Get(ctx, "org1", "project", "")
	must(t, err)
	if vAfter.Mode != "attached" {
		t.Fatalf("expected attached mode preserved on re-enable, got %q", vAfter.Mode)
	}
}
