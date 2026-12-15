package build

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

func workerRequest() *agentpb.Build {
	return &agentpb.Build{OrgId: "org", ProjectId: "prj", ServiceId: "svc", Image: "berth/svc:worker", WorkerRevision: "wrev_test", WorkerDatabase: "none", WorkerFiles: map[string]string{"functions/index.ts": "export const GET=() => ({ok:true})"}}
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
	req.BuildEnv = map[string]string{"BERTH_ENV": "preview", "BERTH_DEPLOYMENT_ID": "dep_test"}
	dir, pf := repo(`{"worker": {"framework": "tanstack-start"}}`)
	sel, err := appSelection(req, dir, pf)
	if err != nil {
		t.Fatal(err)
	}
	if sel.Kind != KindWorker || sel.DockerfileDir != dir+"/.berth" || sel.DockerfileName != "Dockerfile" {
		t.Fatalf("selection %+v", sel)
	}
	if b, _ := os.ReadFile(dir + "/.berth/Dockerfile"); !strings.Contains(string(b), "id=VITE_KEY,env=VITE_KEY") || !strings.Contains(string(b), "id=BERTH_ENV,env=BERTH_ENV") || !strings.Contains(string(b), "id=BERTH_DEPLOYMENT_ID,env=BERTH_DEPLOYMENT_ID") {
		t.Fatalf("build secret not mounted:\n%s", b)
	}
	for name, berth := range map[string]string{"no berth.json": "", "no worker section": `{"crons": []}`} {
		dir, pf := repo(berth)
		if _, err := appSelection(req, dir, pf); err == nil || !strings.Contains(err.Error(), "worker") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func editableAppRequest() *agentpb.Build {
	return &agentpb.Build{OrgId: "org", ProjectId: "prj", ServiceId: "svc", Image: "berth/svc:app", WorkerApp: true, WorkerDatabase: "libsql", WorkerRevision: strings.Repeat("a", 64), WorkerFiles: map[string]string{
		"package.json":         `{"name":"blog"}`,
		"berth.json":           `{"worker": {"framework": "tanstack-start"}}`,
		"src/routes/index.tsx": "export {}",
	}}
}

func TestEditableAppBuildSource(t *testing.T) {
	if !editableApp(editableAppRequest()) {
		t.Fatal("not recognized as an editable app")
	}
	if worker, err := validateBuildSource(editableAppRequest(), false); err != nil || worker {
		t.Fatalf("editable app: inline=%v %v", worker, err)
	}
	for name, change := range map[string]func(*agentpb.Build){
		"ref":          func(r *agentpb.Build) { r.Ref = "main" },
		"token":        func(r *agentpb.Build) { r.GitToken = "secret" },
		"subdir":       func(r *agentpb.Build) { r.Subdir = "app" },
		"dockerfile":   func(r *agentpb.Build) { r.DockerfilePath = "Dockerfile" },
		"dependencies": func(r *agentpb.Build) { r.WorkerDependencies = map[string]string{"zod": "3.0.0"} },
		"revision":     func(r *agentpb.Build) { r.WorkerRevision = "" },
		"database":     func(r *agentpb.Build) { r.WorkerDatabase = "" },
		"platform dir": func(r *agentpb.Build) { r.WorkerFiles[".berth/runner.ts"] = "x" },
		"escape":       func(r *agentpb.Build) { r.WorkerFiles["../x"] = "x" },
	} {
		r := editableAppRequest()
		change(r)
		if _, err := validateBuildSource(r, false); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestEditableAppPreparationAndSelection(t *testing.T) {
	b := &Builder{cfg: Config{TempDir: t.TempDir()}}
	req := editableAppRequest()
	co, cleanup, err := b.prepareSource(context.Background(), req, false, newLineWriter(NewRedactor(nil), nil))
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if co.CommitSHA != req.WorkerRevision {
		t.Fatalf("revision %s", co.CommitSHA)
	}
	if b, err := os.ReadFile(co.Dir + "/src/routes/index.tsx"); err != nil || string(b) != "export {}" {
		t.Fatalf("app file %q %v", b, err)
	}
	pf, err := readPlatformFiles(co.Dir, co.Dir)
	if err != nil {
		t.Fatal(err)
	}
	// No bun.lock and none recorded yet: the first build resolves it.
	if _, err := appSelection(req, co.Dir, pf); err != nil {
		t.Fatal(err)
	}
	df, _ := os.ReadFile(co.Dir + "/.berth/Dockerfile")
	if strings.Contains(string(df), "--frozen-lockfile") {
		t.Fatalf("first build must not be frozen:\n%s", df)
	}
	cleanup()
	if _, err := os.Stat(co.Dir); !os.IsNotExist(err) {
		t.Fatalf("app source retained: %v", err)
	}
}

func TestWorkerBuildEnvCannotOverwriteBerthSecretsHash(t *testing.T) {
	req := gitWorkerRequest()
	req.BuildEnv = map[string]string{
		"BERTH_SECRETS_HASH": "attacker-spoofed-value",
		"NODE_ENV":           "production",
	}
	secrets := map[string][]byte{
		"API_KEY":            []byte("secret-value-1"),
		"BERTH_SECRETS_HASH": []byte("attacker-spoofed-value"),
		"NODE_ENV":           []byte("production"),
	}
	orgKey := []byte("0123456789abcdef0123456789abcdef")

	attrs := map[string]string{}
	applyDockerfileBuildArgs(attrs, req, secrets, orgKey)

	if attrs["build-arg:NODE_ENV"] != "production" {
		t.Fatalf("missing build-arg:NODE_ENV: %+v", attrs)
	}
	gotHash := attrs["build-arg:BERTH_SECRETS_HASH"]
	if gotHash == "" || gotHash == "attacker-spoofed-value" {
		t.Fatalf("user BuildEnv overwrote BERTH_SECRETS_HASH: got %q", gotHash)
	}
	wantHash := secretsHash(orgKey, map[string]string{
		"API_KEY":            "secret-value-1",
		"BERTH_SECRETS_HASH": "attacker-spoofed-value",
		"NODE_ENV":           "production",
	})
	if gotHash != wantHash {
		t.Fatalf("BERTH_SECRETS_HASH = %q, want %q", gotHash, wantHash)
	}

	// Changing a secret must produce a different hash even when BuildEnv pins BERTH_SECRETS_HASH.
	secrets["API_KEY"] = []byte("secret-value-2")
	attrs2 := map[string]string{}
	applyDockerfileBuildArgs(attrs2, req, secrets, orgKey)
	if attrs2["build-arg:BERTH_SECRETS_HASH"] == gotHash {
		t.Fatal("BERTH_SECRETS_HASH did not change when a build secret changed")
	}
}
