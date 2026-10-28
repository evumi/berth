package build

import (
	"context"
	"os"
	"strings"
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

func gitWorkerRequest() *agentpb.Build {
	return &agentpb.Build{OrgId: "org", ProjectId: "prj", ServiceId: "svc", Image: "berth/svc:app", RepoUrl: "https://github.com/evumi/blog.git", Ref: "main", WorkerApp: true, WorkerDatabase: "libsql"}
}

func TestGitWorkerBuildSource(t *testing.T) {
	if worker, err := validateBuildSource(gitWorkerRequest(), false); err != nil || worker {
		t.Fatalf("git worker: inline=%v %v", worker, err)
	}
	for name, change := range map[string]func(*agentpb.Build){
		"files":      func(r *agentpb.Build) { r.WorkerFiles = map[string]string{"functions/index.ts": ""} },
		"revision":   func(r *agentpb.Build) { r.WorkerRevision = "wrev" },
		"dockerfile": func(r *agentpb.Build) { r.DockerfilePath = "Dockerfile" },
		"database":   func(r *agentpb.Build) { r.WorkerDatabase = "" },
		"url":        func(r *agentpb.Build) { r.RepoUrl = "http://user:pw@example.com/x.git" },
	} {
		r := gitWorkerRequest()
		change(r)
		if _, err := validateBuildSource(r, false); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestGitWorkerSelection(t *testing.T) {
	repo := func(berth string) (string, *platformFiles) {
		dir := t.TempDir()
		_ = os.WriteFile(dir+"/package.json", []byte("{}"), 0o600)
		_ = os.WriteFile(dir+"/bun.lock", []byte("{}"), 0o600)
		pf := &platformFiles{}
		if berth != "" {
			_ = os.WriteFile(dir+"/berth.json", []byte(berth), 0o600)
			var err error
			if pf, err = readPlatformFiles(dir, dir); err != nil {
				t.Fatal(err)
			}
		}
		return dir, pf
	}
	req := gitWorkerRequest()
	req.BuildSecrets = map[string]string{"VITE_KEY": "v"}
	dir, pf := repo(`{"worker": {"framework": "tanstack-start"}}`)
	sel, err := appSelection(req, dir, pf)
	if err != nil {
		t.Fatal(err)
	}
	if sel.Kind != KindWorker || sel.DockerfileDir != dir+"/.berth" || sel.DockerfileName != "Dockerfile" {
		t.Fatalf("selection %+v", sel)
	}
	if b, _ := os.ReadFile(dir + "/.berth/Dockerfile"); !strings.Contains(string(b), "id=VITE_KEY,env=VITE_KEY") {
		t.Fatalf("build secret not mounted:\n%s", b)
	}
	for name, berth := range map[string]string{"no berth.json": "", "no worker section": `{"crons": []}`} {
		dir, pf := repo(berth)
		if _, err := appSelection(req, dir, pf); err == nil || !strings.Contains(err.Error(), "worker") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
