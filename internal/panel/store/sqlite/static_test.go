package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

func TestStaticSiteStoreAndCrossTenant(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 1)
	b := buildGraph(t, db, "bravo", 2)

	oa := db.Org(a.org.ID)
	ob := db.Org(b.org.ID)

	// Org max_static_mb update & read.
	maxMB := 2048
	must(t, oa.UpdateOrg(ctx, store.OrgUpdate{MaxStaticMB: &maxMB}))
	gotOrg, err := oa.Get(ctx)
	must(t, err)
	if gotOrg.MaxStaticMB != 2048 {
		t.Fatalf("MaxStaticMB = %d, want 2048", gotOrg.MaxStaticMB)
	}

	// Create static service with StaticConfig.
	svc := &core.Service{
		ProjectID: a.project.ID,
		Slug:      "docs-site",
		Name:      "Docs Site",
		Source:    core.Source{Type: core.SourceGit, RepoURL: "https://example.com/docs.git", Branch: "main"},
		Kind:      core.ServiceKindStatic,
		Public:    true,
		Replicas:  1,
		Strategy:  core.StrategyBlueGreen,
		Static: &core.StaticConfig{
			OutputDir:    "public",
			BuildCommand: []string{"npm", "run", "build"},
			SPAFallback:  false,
			CleanURLs:    true,
			NotFoundPage: "/custom-404.html",
		},
	}
	svc.Defaults()
	must(t, oa.CreateService(ctx, svc))

	loaded, err := oa.Service(ctx, svc.ID)
	must(t, err)
	if loaded.Kind != core.ServiceKindStatic || loaded.Static == nil || loaded.Static.OutputDir != "public" || loaded.Static.SPAFallback != false || loaded.Static.NotFoundPage != "/custom-404.html" {
		t.Fatalf("loaded static service mismatch: %+v %+v", loaded, loaded.Static)
	}

	// Create deployment & persist static bundle.
	dep := &core.Deployment{
		ServiceID:     svc.ID,
		EnvironmentID: a.prod.ID,
		Status:        core.DeployStaging,
		Trigger:       "manual",
	}
	must(t, oa.CreateDeployment(ctx, dep))
	must(t, oa.SetDeploymentStaticBundle(ctx, dep.ID, dep.ID, "abc123", 4096, 12, core.StaticStorageLocal, a.org.ID+"/"+dep.ID+".site", `{"redirects":[]}`))

	// ActiveDeployments includes DeployStaging.
	active, err := db.System().ActiveDeployments(ctx)
	must(t, err)
	foundActive := false
	for _, pair := range active {
		if pair[0] == a.org.ID && pair[1] == dep.ID {
			foundActive = true
		}
	}
	if !foundActive {
		t.Fatalf("DeployStaging not returned in ActiveDeployments: %v", active)
	}

	must(t, oa.UpdateDeploymentStatus(ctx, dep.ID, core.DeployStaging, core.DeployLive, "", time.Now().UTC()))
	gotDep, err := oa.Deployment(ctx, dep.ID)
	must(t, err)
	if gotDep.StaticBundleSHA256 != "abc123" || gotDep.StaticBundleSize != 4096 || gotDep.StaticFileCount != 12 || gotDep.StaticStorageBackend != core.StaticStorageLocal {
		t.Fatalf("gotDep static fields mismatch: %+v", gotDep)
	}

	// PutStaticBundle & quota sum (including sealed external storage binding bytes).
	sb := &core.StaticBundle{
		DeploymentID:      dep.ID,
		ServiceID:         svc.ID,
		EnvironmentID:     a.prod.ID,
		SHA256:            "abc123",
		SizeBytes:         4096,
		FileCount:         12,
		Backend:           core.StaticStorageLocal,
		StorageKey:        a.org.ID + "/" + dep.ID + ".site",
		StorageMetaCipher: []byte("sealed-binding-ct"),
		StorageMetaNonce:  []byte("sealed-nonce"),
	}
	must(t, oa.PutStaticBundle(ctx, sb))

	gotSB, err := oa.StaticBundle(ctx, dep.ID)
	must(t, err)
	if string(gotSB.StorageMetaCipher) != "sealed-binding-ct" || string(gotSB.StorageMetaNonce) != "sealed-nonce" {
		t.Fatalf("StaticBundle storage meta mismatch: ct=%q nonce=%q", gotSB.StorageMetaCipher, gotSB.StorageMetaNonce)
	}
	sysSB, err := db.System().StaticBundleByID(ctx, dep.ID)
	must(t, err)
	if string(sysSB.StorageMetaCipher) != "sealed-binding-ct" || string(sysSB.StorageMetaNonce) != "sealed-nonce" {
		t.Fatalf("StaticBundleByID storage meta mismatch: ct=%q nonce=%q", sysSB.StorageMetaCipher, sysSB.StorageMetaNonce)
	}

	used, err := oa.OrgStaticBytes(ctx)
	must(t, err)
	if used != 4096 {
		t.Fatalf("OrgStaticBytes = %d, want 4096", used)
	}

	// System AllLiveStaticDeployments finds it.
	liveStatic, err := db.System().AllLiveStaticDeployments(ctx)
	must(t, err)
	if len(liveStatic) != 1 || liveStatic[0].DeploymentID != dep.ID || liveStatic[0].SHA256 != "abc123" || liveStatic[0].Static.OutputDir != "public" {
		t.Fatalf("AllLiveStaticDeployments = %+v", liveStatic)
	}

	// Per-org static storage override.
	must(t, oa.PutOrgStaticStorage(ctx, &core.StaticStorageConfig{
		Backend:      core.StaticStorageExternalS3,
		Endpoint:     "https://s3.example.com",
		Bucket:       "static-bundles",
		Region:       "auto",
		AccessKey:    "AKIA1",
		SecretCipher: []byte("cipher"),
		SecretNonce:  []byte("nonce"),
		SecretLast4:  "9999",
		RetainCount:  7,
	}))
	scfg, err := oa.OrgStaticStorage(ctx)
	must(t, err)
	if scfg.Backend != core.StaticStorageExternalS3 || scfg.Bucket != "static-bundles" || scfg.RetainCount != 7 {
		t.Fatalf("OrgStaticStorage = %+v", scfg)
	}

	// Cross-tenant isolation: org B sees none of org A's static bundles or storage config and cannot mutate them.
	if _, err := ob.StaticBundle(ctx, dep.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-tenant StaticBundle: got %v, want ErrNotFound", err)
	}
	if err := ob.SetDeploymentStaticBundle(ctx, dep.ID, dep.ID, "evil", 1, 1, core.StaticStorageLocal, "evil", ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-tenant SetDeploymentStaticBundle: got %v, want ErrNotFound", err)
	}
	if err := ob.PutStaticBundle(ctx, &core.StaticBundle{DeploymentID: dep.ID, ServiceID: svc.ID, EnvironmentID: a.prod.ID, SHA256: "evil"}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-tenant PutStaticBundle: got %v, want ErrNotFound", err)
	}
	// P1-19: PutStaticBundle rejects mismatched service_id or environment_id for the deployment.
	if err := oa.PutStaticBundle(ctx, &core.StaticBundle{DeploymentID: dep.ID, ServiceID: "svc_other", EnvironmentID: a.prod.ID, SHA256: "bad"}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("mismatched service_id PutStaticBundle: got %v, want ErrInvalid", err)
	}
	if err := oa.PutStaticBundle(ctx, &core.StaticBundle{DeploymentID: dep.ID, ServiceID: svc.ID, EnvironmentID: "env_other", SHA256: "bad"}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("mismatched environment_id PutStaticBundle: got %v, want ErrInvalid", err)
	}
	listB, err := ob.StaticBundles(ctx, svc.ID, a.prod.ID)
	must(t, err)
	if len(listB) != 0 {
		t.Fatalf("cross-tenant StaticBundles returned %d rows", len(listB))
	}
	must(t, ob.DeleteStaticBundle(ctx, dep.ID))
	if _, err := oa.StaticBundle(ctx, dep.ID); err != nil {
		t.Fatalf("org B deleted org A's static bundle: %v", err)
	}
	if _, err := ob.OrgStaticStorage(ctx); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-tenant OrgStaticStorage: got %v, want ErrNotFound", err)
	}
	must(t, ob.DeleteOrgStaticStorage(ctx))
	if _, err := oa.OrgStaticStorage(ctx); err != nil {
		t.Fatalf("org B deleted org A's static storage config: %v", err)
	}
	if usedB, err := ob.OrgStaticBytes(ctx); err != nil || usedB != 0 {
		t.Fatalf("org B static bytes = %d %v, want 0", usedB, err)
	}
}

func TestStaticExpiryRollback(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	a := buildGraph(t, db, "alpha", 1)
	org := db.Org(a.org.ID)
	deadline := time.Now().UTC()
	site := &core.Service{
		ProjectID: a.project.ID, Name: "Docs", Slug: "docs", Kind: core.ServiceKindStatic,
		Source: core.Source{Type: core.SourceStatic}, Static: &core.StaticConfig{ExpiresAt: &deadline},
	}
	site.Defaults()
	must(t, org.CreateService(ctx, site))
	must(t, org.PutAnalyticsBinding(ctx, &core.AnalyticsBinding{ID: "anb_site", ServiceID: site.ID, EnvironmentID: a.prod.ID}))
	must(t, org.SetServicePaused(ctx, site.ID, deadline.Add(-time.Hour)))
	failed := errors.New("audit failed")
	err := db.Tx(ctx, func(tx store.Store) error {
		scoped := tx.Org(a.org.ID)
		marked, err := scoped.MarkStaticExpired(ctx, site.ID, deadline)
		if err != nil || !marked {
			t.Errorf("first mark: marked=%v err=%v", marked, err)
			return err
		}
		if err := scoped.DeleteAnalyticsBinding(ctx, site.ID, a.prod.ID); err != nil {
			return err
		}
		return failed
	})
	if !errors.Is(err, failed) {
		t.Fatalf("expiry transaction: %v", err)
	}
	if ids, err := org.ExpiredStaticServices(ctx, deadline); err != nil || len(ids) != 1 || ids[0] != site.ID {
		t.Fatalf("failed expiry not retryable: ids=%v err=%v", ids, err)
	}
	_, err = org.AnalyticsBinding(ctx, site.ID, a.prod.ID)
	must(t, err)
}

func addStaticSiteCrossTenantCases(t *testing.T, db *DB, a, b *graph, cases map[string]func(*testing.T)) {
	t.Helper()
	ctx := context.Background()
	sa := db.Org(a.org.ID)
	sb := db.Org(b.org.ID)

	cases["ExpiredStaticServices"] = func(t *testing.T) {
		due := time.Now().UTC().Add(-time.Minute)
		site := &core.Service{ProjectID: a.project.ID, Name: "Expired", Slug: "expired", Kind: core.ServiceKindStatic, Source: core.Source{Type: core.SourceStatic}, Static: &core.StaticConfig{ExpiresAt: &due}}
		site.Defaults()
		must(t, sa.CreateService(ctx, site))
		own, err := sa.ExpiredStaticServices(ctx, time.Now())
		must(t, err)
		other, err := sb.ExpiredStaticServices(ctx, time.Now())
		must(t, err)
		if len(own) != 1 || own[0] != site.ID || len(other) != 0 {
			t.Fatalf("expiry candidates: A=%v B=%v", own, other)
		}
	}
	cases["MarkStaticExpired"] = func(t *testing.T) {
		due := time.Now().UTC()
		site := &core.Service{ProjectID: a.project.ID, Name: "Paused", Slug: "paused", Kind: core.ServiceKindStatic, Source: core.Source{Type: core.SourceStatic}, Static: &core.StaticConfig{ExpiresAt: &due}}
		site.Defaults()
		must(t, sa.CreateService(ctx, site))
		must(t, sa.SetServicePaused(ctx, site.ID, due.Add(-time.Hour)))
		if marked, err := sb.MarkStaticExpired(ctx, site.ID, due); marked || !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("cross-tenant expiry: marked=%v err=%v", marked, err)
		}
		if marked, err := sa.MarkStaticExpired(ctx, site.ID, due); !marked || err != nil {
			t.Fatalf("owner expiry: marked=%v err=%v", marked, err)
		}
	}
	must(t, sa.SetDeploymentStaticBundle(ctx, a.deployment.ID, a.deployment.ID, "sha-alpha", 2048, 4, core.StaticStorageLocal, a.org.ID+"/"+a.deployment.ID+".site", `{}`))
	must(t, sa.PutStaticBundle(ctx, &core.StaticBundle{
		DeploymentID:  a.deployment.ID,
		ServiceID:     a.service.ID,
		EnvironmentID: a.prod.ID,
		SHA256:        "sha-alpha",
		SizeBytes:     2048,
		FileCount:     4,
		Backend:       core.StaticStorageLocal,
		StorageKey:    a.org.ID + "/" + a.deployment.ID + ".site",
	}))
	must(t, sa.PutOrgStaticStorage(ctx, &core.StaticStorageConfig{
		Backend:      core.StaticStorageExternalS3,
		Endpoint:     "https://s3.alpha.example",
		Bucket:       "alpha-static",
		AccessKey:    "AKIA-ALPHA",
		SecretCipher: []byte("ct"),
		SecretNonce:  []byte("nc"),
		SecretLast4:  "1234",
	}))

	assertNotFound := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("got %v, want ErrNotFound", err)
		}
	}
	cases["SetDeploymentStaticBundle"] = func(t *testing.T) {
		assertNotFound(t, sb.SetDeploymentStaticBundle(ctx, a.deployment.ID, a.deployment.ID, "evil", 1, 1, core.StaticStorageLocal, "evil", ""))
	}
	cases["PutStaticBundle"] = func(t *testing.T) {
		assertNotFound(t, sb.PutStaticBundle(ctx, &core.StaticBundle{
			DeploymentID: a.deployment.ID, ServiceID: a.service.ID, EnvironmentID: a.prod.ID, SHA256: "evil",
		}))
	}
	cases["StaticBundle"] = func(t *testing.T) {
		_, err := sb.StaticBundle(ctx, a.deployment.ID)
		assertNotFound(t, err)
	}
	cases["StaticBundles"] = func(t *testing.T) {
		l, err := sb.StaticBundles(ctx, a.service.ID, a.prod.ID)
		must(t, err)
		if len(l) != 0 {
			t.Fatalf("org B saw %d bundles of org A", len(l))
		}
		all, err := sb.StaticBundles(ctx, "", "")
		must(t, err)
		for _, item := range all {
			if item.OrgID == a.org.ID {
				t.Fatalf("org B listed org A bundle %+v", item)
			}
		}
	}
	cases["DeleteStaticBundle"] = func(t *testing.T) {
		must(t, sb.DeleteStaticBundle(ctx, a.deployment.ID))
		if _, err := sa.StaticBundle(ctx, a.deployment.ID); err != nil {
			t.Fatalf("org B deleted org A static bundle: %v", err)
		}
	}
	cases["OrgStaticBytes"] = func(t *testing.T) {
		n, err := sb.OrgStaticBytes(ctx)
		must(t, err)
		if n != 0 {
			t.Fatalf("org B static bytes = %d, want 0", n)
		}
	}
	cases["OrgStaticStorage"] = func(t *testing.T) {
		_, err := sb.OrgStaticStorage(ctx)
		assertNotFound(t, err)
	}
	cases["PutOrgStaticStorage"] = func(t *testing.T) {
		must(t, sb.PutOrgStaticStorage(ctx, &core.StaticStorageConfig{Backend: core.StaticStorageLocal}))
		gotA, err := sa.OrgStaticStorage(ctx)
		must(t, err)
		if gotA.Backend != core.StaticStorageExternalS3 {
			t.Fatalf("org B overwrote org A static storage: %+v", gotA)
		}
	}
	cases["DeleteOrgStaticStorage"] = func(t *testing.T) {
		must(t, sb.DeleteOrgStaticStorage(ctx))
		if _, err := sa.OrgStaticStorage(ctx); err != nil {
			t.Fatalf("org B deleted org A static storage: %v", err)
		}
	}
}
