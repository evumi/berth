//go:build docker

package build

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

func TestGitAppTanStackBuildKit(t *testing.T) {
	e := newEnv(t)
	b := e.builder(Config{Mode: ModeStandard, BuildkitImage: os.Getenv("BERTH_TEST_BUILDKIT_IMAGE")})
	files := tanstackFixture(t)
	// The repository excludes a sensitive file and the overlay. Berth must preserve the
	// former exclusion while restoring its own runner, including private 0700/0600 files.
	files[".dockerignore"] = "private.txt\n.berth\n"
	files["private.txt"] = "must-not-enter-image-" + e.run
	files[".env"] = "MUST_NOT_ENTER_IMAGE=env-file-" + e.run
	files["build.ts"] = `if (!Bun.env.BUILD_TOKEN) throw Error('missing build secret');
console.log('build token: '+Bun.env.BUILD_TOKEN);
if (await Bun.file('private.txt').exists() || await Bun.file('.env').exists()) throw Error('context exclusion lost');
const child = Bun.spawn(['bun', 'run', 'build'], {stdout:'inherit', stderr:'inherit'});
if (await child.exited) process.exit(1);`
	files["berth.json"] = `{"worker":{"framework":"tanstack-start","build":["bun","run","build.ts"]}}`
	url, sha := repo(t, files)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	token := "build-only-" + e.run
	var logs logBuf
	result, err := b.Build(ctx, &agentpb.Build{
		OrgId: e.org("gitworker"), ProjectId: "prj", ServiceId: "svc", DeploymentId: "dep",
		RepoUrl: url, Ref: "main", Image: e.image("gitworker"), WorkerApp: true, WorkerDatabase: "libsql",
		BuildSecrets: map[string]string{"BUILD_TOKEN": token},
	}, logs.write)
	if err != nil {
		t.Fatalf("build: %v\n%s", err, logs.String())
	}
	if result.Builder != KindWorker || result.CommitSha != sha {
		t.Fatalf("result %+v", result)
	}
	if strings.Contains(logs.String(), token) || !strings.Contains(logs.String(), "build token: ***") {
		t.Fatalf("secret redaction: %s", logs.String())
	}
	// Secret values do not participate in BuildKit's default cache key. The same
	// checkout must execute the build again after the environment changes.
	var rebuiltLogs logBuf
	_, err = b.Build(ctx, &agentpb.Build{
		OrgId: e.org("gitworker"), ProjectId: "prj", ServiceId: "svc", DeploymentId: "dep2",
		RepoUrl: url, Ref: "main", Image: e.image("gitworker-rebuilt"), WorkerApp: true, WorkerDatabase: "libsql",
		BuildSecrets: map[string]string{"BUILD_TOKEN": "changed-" + token},
	}, rebuiltLogs.write)
	if err != nil || !strings.Contains(rebuiltLogs.String(), "build token: ***") {
		t.Fatalf("changed build secret reused cached build: %v\n%s", err, rebuiltLogs.String())
	}
	info, err := e.docker.ImageInspect(ctx, result.Image)
	if err != nil {
		t.Fatal(err)
	}
	if info.Config.User != "bun" || info.Config.Labels[LabelImageOrg] != e.org("gitworker") {
		t.Fatalf("image ownership %+v", info.Config)
	}
	for _, v := range info.Config.Env {
		if strings.HasPrefix(v, "BUILD_TOKEN=") {
			t.Fatal("build secret persisted in image env")
		}
	}
	id := startContainer(t, e.docker, result.Image, []string{"context=not-request-options", "inlineCss=not-request-options"}, "3000/tcp")
	checkTanStackHTTP(t, "http://127.0.0.1:"+hostPort(t, e.docker, id, "3000/tcp"), func() string { return containerLogs(e.docker, id) })
	// Inspect every image layer, not only the merged final filesystem.
	for _, forbidden := range []string{token, "must-not-enter-image-" + e.run, "env-file-" + e.run} {
		if imageContains(t, e.docker, result.Image, forbidden) {
			t.Fatal("secret or excluded context file persisted in image")
		}
	}
}
