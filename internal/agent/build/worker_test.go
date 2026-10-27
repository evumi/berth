package build

import (
	"context"
	"os"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

func workerRequest() *agentpb.Build {
	return &agentpb.Build{OrgId: "org", ProjectId: "prj", ServiceId: "svc", Image: "berth/svc:worker", WorkerRevision: "wrev_test", WorkerDatabase: "sqlite", WorkerFiles: map[string]string{"functions/index.ts": "export const GET=() => ({ok:true})"}}
}

func TestWorkerBuildSourceRejectsMixedConfiguration(t *testing.T) {
	for _, change := range []func(*agentpb.Build){func(r *agentpb.Build) { r.RepoUrl = "https://example.com/repo.git" }, func(r *agentpb.Build) { r.Ref = "main" }, func(r *agentpb.Build) { r.GitToken = "secret" }, func(r *agentpb.Build) { r.DockerfilePath = "Dockerfile" }, func(r *agentpb.Build) { r.Subdir = "app" }, func(r *agentpb.Build) { r.WorkerFiles = nil }} {
		r := workerRequest()
		change(r)
		if _, err := validateBuildSource(r, false); err == nil {
			t.Fatal("accepted mixed/missing source")
		}
	}
}

func TestWorkerBuildPreparationIsPrivateAndRemoved(t *testing.T) {
	b := &Builder{cfg: Config{TempDir: t.TempDir()}}
	co, cleanup, err := b.prepareSource(context.Background(), workerRequest(), true, newLineWriter(NewRedactor(nil), nil))
	if err != nil {
		t.Fatal(err)
	}
	if co.CommitSHA != "wrev_test" {
		t.Fatalf("revision %s", co.CommitSHA)
	}
	if st, err := os.Stat(co.Dir); err != nil || st.Mode().Perm() != 0700 {
		t.Fatalf("context permission %v %v", st, err)
	}
	cleanup()
	if _, err := os.Stat(co.Dir); !os.IsNotExist(err) {
		t.Fatalf("context retained: %v", err)
	}
}
