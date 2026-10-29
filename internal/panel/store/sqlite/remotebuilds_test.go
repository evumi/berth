package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

func actionsBuild() core.Build {
	return core.Build{Executor: core.BuildExecutorActions, Actions: &core.ActionsBuild{Trigger: core.ActionsTriggerDispatch,
		Workflow: ".github/workflows/berth-build.yml", RunsOn: core.RunsOn{Labels: []string{"ubuntu-latest"}},
		ImageRepository: "ghcr.io/o/r/web", TimeoutMinutes: 60}}
}

func TestServiceBuildSettingsRoundTrip(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)

	got, err := os.Service(ctx, g.service.ID)
	must(t, err)
	if got.Build.Remote() || got.ManualProductionDeploy() || got.ProductionDeploy != core.ProductionDeployAuto {
		t.Fatalf("defaults %+v %q", got.Build, got.ProductionDeploy)
	}
	got.Build, got.ProductionDeploy = actionsBuild(), core.ProductionDeployManual
	must(t, os.UpdateService(ctx, got))
	got, err = os.Service(ctx, g.service.ID)
	must(t, err)
	if !got.Build.Remote() || got.Build.Actions.ImageRepository != "ghcr.io/o/r/web" || !got.ManualProductionDeploy() {
		t.Fatalf("stored %+v %q", got.Build, got.ProductionDeploy)
	}

	// The executor is fixed when the deployment is created; image deployments build nothing.
	d := &core.Deployment{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, Trigger: "push", CommitSHA: "abc"}
	must(t, os.CreateDeployment(ctx, d))
	img := &core.Deployment{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, Trigger: "manual", Image: "ghcr.io/o/r/web@sha256:1"}
	must(t, os.CreateDeployment(ctx, img))
	rb := &core.Deployment{ServiceID: g.service.ID, EnvironmentID: g.prod.ID, Trigger: "rollback", RollbackOf: g.deployment.ID}
	must(t, os.CreateDeployment(ctx, rb))
	got.Build = core.Build{}
	must(t, os.UpdateService(ctx, got))
	for id, want := range map[string]string{d.ID: core.BuildExecutorActions, img.ID: "", rb.ID: ""} {
		x, err := os.Deployment(ctx, id)
		must(t, err)
		if x.BuildExecutor != want {
			t.Fatalf("deployment %s executor %q, want %q", id, x.BuildExecutor, want)
		}
	}
}

func newRemoteBuild(g *graph, depID string) *core.RemoteBuild {
	return &core.RemoteBuild{DeploymentID: depID, ServiceID: "svc_forged", EnvironmentID: "env_forged",
		Trigger: core.ActionsTriggerDispatch, RepoID: g.repoID, OwnerID: 42, InstallationID: g.install.InstallationID,
		WorkflowPath: ".github/workflows/berth-build.yml", SourceSHA: "0123456789abcdef0123456789abcdef01234567",
		ImageRepo: "ghcr.io/o/r/web", Status: core.RemoteDispatching, DeadlineAt: time.Now().Add(time.Hour)}
}

func TestRemoteBuilds(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)

	b := newRemoteBuild(g, g.deployment.ID)
	must(t, os.CreateRemoteBuild(ctx, b))
	if b.ServiceID != g.service.ID || b.EnvironmentID != g.prod.ID || b.OrgID != g.org.ID {
		t.Fatalf("binding not taken from the deployment: %+v", b)
	}
	if err := os.CreateRemoteBuild(ctx, newRemoteBuild(g, g.deployment.ID)); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("second build of a deployment: %v", err)
	}
	if err := os.CreateRemoteBuild(ctx, newRemoteBuild(g, "dep_missing")); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unknown deployment: %v", err)
	}

	b.RunID, b.RunAttempt, b.Status, b.Repo = 777, 1, core.RemoteQueued, "o/r"
	must(t, os.UpdateRemoteBuild(ctx, b, core.RemoteDispatching))
	if err := os.UpdateRemoteBuild(ctx, b, core.RemoteDispatching); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("stale CAS: %v", err)
	}
	got, err := os.RemoteBuildByRun(ctx, g.repoID, 777)
	must(t, err)
	if got.ID != b.ID || got.RunAttempt != 1 || got.Status != core.RemoteQueued || got.Repo != "o/r" {
		t.Fatalf("by run %+v", got)
	}
	if got, err := os.RemoteBuildForDeployment(ctx, g.deployment.ID); err != nil || got.ID != b.ID {
		t.Fatalf("for deployment %+v %v", got, err)
	}
	if org, err := db.System().RemoteBuildOrg(ctx, b.ID); err != nil || org != g.org.ID {
		t.Fatalf("org %q %v", org, err)
	}
	if open, err := db.System().OpenRemoteBuilds(ctx); err != nil || len(open) != 1 || open[0] != [2]string{g.org.ID, b.ID} {
		t.Fatalf("open %v %v", open, err)
	}
	b.Status = core.RemoteCancelled
	must(t, os.UpdateRemoteBuild(ctx, b, core.RemoteQueued))
	if open, _ := db.System().OpenRemoteBuilds(ctx); len(open) != 0 {
		t.Fatalf("terminal build still open: %v", open)
	}
}

func TestUseBuildToken(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	sys := db.System()
	at := time.Now()
	must(t, sys.UseBuildToken(ctx, "jti-1", at.Add(5*time.Minute), at))
	if err := sys.UseBuildToken(ctx, "jti-1", at.Add(5*time.Minute), at); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("replay: %v", err)
	}
	// Once expired the id is pruned; the token itself is refused by its exp claim by then.
	must(t, sys.UseBuildToken(ctx, "jti-1", at.Add(20*time.Minute), at.Add(10*time.Minute)))
}

func TestRegistryCredentials(t *testing.T) {
	ctx := context.Background()
	db := openTest(t)
	g := buildGraph(t, db, "alpha", 1)
	os := db.Org(g.org.ID)

	c := &core.RegistryCredential{ID: ids.New("rcr"), Name: "ghcr", Server: "ghcr.io", Username: "bot", Last4: "abcd", CreatedBy: g.user.ID}
	must(t, os.CreateRegistryCredential(ctx, c, store.SealedSecret{Cipher: []byte("sealed"), Nonce: []byte("nonce")}))
	dup := &core.RegistryCredential{ID: ids.New("rcr"), Name: "ghcr", Server: "ghcr.io", Username: "x"}
	if err := os.CreateRegistryCredential(ctx, dup, store.SealedSecret{Cipher: []byte("s"), Nonce: []byte("n")}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("duplicate name: %v", err)
	}
	if err := os.CreateRegistryCredential(ctx, &core.RegistryCredential{ID: ids.New("rcr"), Name: "n", Server: "s", Username: "u"},
		store.SealedSecret{}); !errors.Is(err, core.ErrInvalid) {
		t.Fatalf("no password: %v", err)
	}

	c.Username = "bot2"
	must(t, os.UpdateRegistryCredential(ctx, c, nil))
	sec, err := os.RegistryCredentialSecret(ctx, c.ID)
	must(t, err)
	if string(sec.Cipher) != "sealed" || string(sec.Nonce) != "nonce" {
		t.Fatalf("password changed without a new one: %+v", sec)
	}
	c.Last4 = "wxyz"
	must(t, os.UpdateRegistryCredential(ctx, c, &store.SealedSecret{Cipher: []byte("sealed2"), Nonce: []byte("nonce2")}))
	l, err := os.RegistryCredentials(ctx)
	must(t, err)
	if len(l) != 1 || l[0].Username != "bot2" || l[0].Last4 != "wxyz" {
		t.Fatalf("list %+v", l)
	}

	// In use by a service: not deleted.
	svc, err := os.Service(ctx, g.service.ID)
	must(t, err)
	svc.Build = actionsBuild()
	svc.Build.Actions.RegistryCredentialID = c.ID
	must(t, os.UpdateService(ctx, svc))
	if err := os.DeleteRegistryCredential(ctx, c.ID); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("delete while used: %v", err)
	}
	svc.Build.Actions.RegistryCredentialID = ""
	must(t, os.UpdateService(ctx, svc))
	must(t, os.DeleteRegistryCredential(ctx, c.ID))
	if _, err := os.RegistryCredential(ctx, c.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
}

// remoteBuildCrossTenant: every org-scoped remote build and registry credential method is
// blind to another org's rows (registered in TestCrossTenant).
func remoteBuildCrossTenant(t *testing.T, db *DB, a, b *graph) map[string]func(*testing.T) {
	ctx := context.Background()
	oa, ob := db.Org(a.org.ID), db.Org(b.org.ID)
	rb := newRemoteBuild(a, a.deployment.ID)
	must(t, oa.CreateRemoteBuild(ctx, rb))
	rb.RunID, rb.Status = 9, core.RemoteQueued
	must(t, oa.UpdateRemoteBuild(ctx, rb, core.RemoteDispatching))
	cred := &core.RegistryCredential{ID: ids.New("rcr"), Name: "ghcr", Server: "ghcr.io", Username: "bot"}
	must(t, oa.CreateRegistryCredential(ctx, cred, store.SealedSecret{Cipher: []byte("c"), Nonce: []byte("n")}))

	nf := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	}
	buildIntact := func(t *testing.T) {
		t.Helper()
		got, err := oa.RemoteBuild(ctx, rb.ID)
		must(t, err)
		if got.Status != core.RemoteQueued {
			t.Fatalf("A's build changed: %+v", got)
		}
	}
	credIntact := func(t *testing.T) {
		t.Helper()
		got, err := oa.RegistryCredential(ctx, cred.ID)
		must(t, err)
		sec, err := oa.RegistryCredentialSecret(ctx, cred.ID)
		must(t, err)
		if got.Name != "ghcr" || string(sec.Cipher) != "c" {
			t.Fatalf("A's credential changed: %+v %q", got, sec.Cipher)
		}
	}
	return map[string]func(*testing.T){
		// B cannot attach a build to A's deployment.
		"CreateRemoteBuild": func(t *testing.T) { nf(t, ob.CreateRemoteBuild(ctx, newRemoteBuild(b, a.deployment.ID))) },
		"RemoteBuild":       func(t *testing.T) { _, err := ob.RemoteBuild(ctx, rb.ID); nf(t, err) },
		"RemoteBuildForDeployment": func(t *testing.T) {
			_, err := ob.RemoteBuildForDeployment(ctx, a.deployment.ID)
			nf(t, err)
		},
		"RemoteBuildByRun": func(t *testing.T) { _, err := ob.RemoteBuildByRun(ctx, a.repoID, 9); nf(t, err) },
		"UpdateRemoteBuild": func(t *testing.T) {
			stolen := *rb
			stolen.Status = core.RemoteReady
			nf(t, ob.UpdateRemoteBuild(ctx, &stolen, core.RemoteQueued))
			buildIntact(t)
		},
		"CreateRegistryCredential": func(t *testing.T) {
			// Reusing A's id is refused without revealing or touching A's row.
			err := ob.CreateRegistryCredential(ctx, &core.RegistryCredential{ID: cred.ID, Name: "x", Server: "s", Username: "u"},
				store.SealedSecret{Cipher: []byte("evil"), Nonce: []byte("n")})
			if err == nil {
				t.Fatal("created a credential with A's id")
			}
			credIntact(t)
		},
		"RegistryCredential":       func(t *testing.T) { _, err := ob.RegistryCredential(ctx, cred.ID); nf(t, err) },
		"RegistryCredentialSecret": func(t *testing.T) { _, err := ob.RegistryCredentialSecret(ctx, cred.ID); nf(t, err) },
		"RegistryCredentials": func(t *testing.T) {
			if l, err := ob.RegistryCredentials(ctx); err != nil || len(l) != 0 {
				t.Fatalf("B lists A's credentials: %v %v", l, err)
			}
		},
		"UpdateRegistryCredential": func(t *testing.T) {
			nf(t, ob.UpdateRegistryCredential(ctx, &core.RegistryCredential{ID: cred.ID, Name: "x", Server: "s", Username: "u"},
				&store.SealedSecret{Cipher: []byte("evil"), Nonce: []byte("n")}))
			credIntact(t)
		},
		"DeleteRegistryCredential": func(t *testing.T) { nf(t, ob.DeleteRegistryCredential(ctx, cred.ID)); credIntact(t) },
	}
}
