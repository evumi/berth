//go:build docker

package build

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agentpb"
)

// Everything these tests create carries this label or the berth-test image prefix, and only
// that is removed afterwards.
const testLabel = "berth-test"

type env struct {
	t      *testing.T
	docker *client.Client
	prefix string
	run    string // random suffix shared by org ids and image tags
	mu     sync.Mutex
	images []string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	// The engine the environment selects (BERTH_CONTAINER_ENGINE, BERTH_ENGINE_SOCKET), as
	// the builder itself does for everything that differs between the engines.
	docker, err := engine.Config{}.NewClient()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := docker.Ping(context.Background(), client.PingOptions{}); err != nil {
		t.Skipf("docker not available: %v", err)
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	e := &env{t: t, docker: docker, prefix: "berth-test-bk-", run: hex.EncodeToString(b)}
	t.Cleanup(e.cleanup)
	return e
}

func (e *env) builder(cfg Config) *Builder {
	e.t.Helper()
	cfg.Docker = e.docker
	cfg.NamePrefix = e.prefix
	cfg.Labels = map[string]string{testLabel: "1"}
	cfg.AllowLocalGit = true
	b, err := New(cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = b.Close() })
	return b
}

func (e *env) org(name string) string { return name + e.run }

func (e *env) image(name string) string {
	img := "berth-test/" + name + ":" + e.run
	e.mu.Lock()
	e.images = append(e.images, img)
	e.mu.Unlock()
	return img
}

func (e *env) cleanup() {
	ctx := context.Background()
	f := client.Filters{}.Add("label", testLabel+"=1")
	if list, err := e.docker.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: f}); err == nil {
		for _, c := range list.Items {
			_, _ = e.docker.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true})
		}
	}
	if list, err := e.docker.VolumeList(ctx, client.VolumeListOptions{Filters: f}); err == nil {
		for _, v := range list.Items {
			if strings.HasPrefix(v.Name, e.prefix) {
				_, _ = e.docker.VolumeRemove(ctx, v.Name, client.VolumeRemoveOptions{Force: true})
			}
		}
	}
	if list, err := e.docker.NetworkList(ctx, client.NetworkListOptions{Filters: f}); err == nil {
		for _, n := range list.Items {
			if strings.HasPrefix(n.Name, e.prefix) {
				_, _ = e.docker.NetworkRemove(ctx, n.ID, client.NetworkRemoveOptions{})
			}
		}
	}
	for _, img := range e.images {
		_, _ = e.docker.ImageRemove(ctx, img, client.ImageRemoveOptions{Force: true, PruneChildren: true})
	}
}

// repo creates a git repository with one commit of files and returns its file:// URL.
func repo(t *testing.T, files map[string]string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	r, err := git.PlainInitWithOptions(dir, &git.PlainInitOptions{
		InitOptions: git.InitOptions{DefaultBranch: plumbing.NewBranchReferenceName("main")},
	})
	if err != nil {
		t.Fatal(err)
	}
	wt, err := r.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := wt.Add(name); err != nil {
			t.Fatal(err)
		}
	}
	h, err := wt.Commit("test app\n\nbody", &git.CommitOptions{Author: &object.Signature{Name: "t", Email: "t@example.com", When: time.Now()}})
	if err != nil {
		t.Fatal(err)
	}
	return "file://" + dir, h.String()
}

type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) write(c []byte) { l.mu.Lock(); l.b.Write(c); l.mu.Unlock() }
func (l *logBuf) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

const secretValue = "berth-test-SECRET-9f2c71d0"

var dockerfileApp = map[string]string{
	"Dockerfile": `FROM busybox:1.36
ARG GREETING
RUN echo "$GREETING" > /greeting
RUN --mount=type=secret,id=FOO,required=true \
    test -s /run/secrets/FOO && sha256sum /run/secrets/FOO | cut -d' ' -f1 > /secret.sha && \
    echo "leaking: $(cat /run/secrets/FOO)"
CMD ["cat", "/greeting", "/secret.sha"]
`,
}

func TestDockerfileBuildWithSecret(t *testing.T) {
	e := newEnv(t)
	b := e.builder(Config{})
	url, sha := repo(t, dockerfileApp)
	img := e.image("dockerfile")
	greeting := "hello-from-build-arg-" + e.run

	var logs logBuf
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	res, err := b.Build(ctx, &agentpb.Build{
		OrgId: e.org("orga"), ProjectId: "prj1", ServiceId: "svc1", DeploymentId: "dep1",
		RepoUrl: url, Ref: "main", Image: img,
		BuildSecrets: map[string]string{"FOO": secretValue},
		BuildEnv:     map[string]string{"GREETING": greeting},
	}, logs.write)
	if err != nil {
		t.Fatalf("build: %v\n%s", err, logs.String())
	}
	if res.Builder != KindDockerfile || res.CommitSha != sha || res.CommitMessage != "test app" || res.Image != img {
		t.Fatalf("result %+v", res)
	}
	out := logs.String()
	t.Logf("build log:\n%s", out)
	if strings.Contains(out, secretValue) {
		t.Fatalf("secret in build log:\n%s", out)
	}
	if !strings.Contains(out, "leaking: ***") {
		t.Fatalf("expected redacted secret echo in log:\n%s", out)
	}

	// The secret was mounted (its hash is in the image) ...
	got := runOnce(t, e.docker, img, nil)
	sum := sha256.Sum256([]byte(secretValue))
	if !strings.Contains(got, greeting) || !strings.Contains(got, hex.EncodeToString(sum[:])) {
		t.Fatalf("container output %q", got)
	}
	// ... but its value is in neither the history nor any layer.
	hist, err := e.docker.ImageHistory(ctx, img)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hist.Items {
		if strings.Contains(h.CreatedBy, secretValue) || strings.Contains(h.Comment, secretValue) {
			t.Fatalf("secret in history: %q", h.CreatedBy)
		}
	}
	if !imageContains(t, e.docker, img, greeting) {
		t.Fatal("layer scan cannot see layer content (control string not found)")
	}
	if imageContains(t, e.docker, img, secretValue) {
		t.Fatal("secret value found in saved image")
	}
}

func TestRailpackNodeBuild(t *testing.T) {
	testRailpackNodeBuild(t, ModeAuto)
}

func TestRailpackNodeBuildStandard(t *testing.T) {
	testRailpackNodeBuild(t, ModeStandard)
}

func testRailpackNodeBuild(t *testing.T, mode Mode) {
	t.Helper()
	e := newEnv(t)
	b := e.builder(Config{Mode: mode})
	url, _ := repo(t, map[string]string{
		"package.json": `{"name":"berth-test-app","version":"1.0.0","private":true,
  "scripts":{"build":"node build.js","start":"node index.js"},"engines":{"node":"22"}}`,
		// The build step sees build env and secrets as environment variables; it records the
		// flavor and a hash of the secret so the test can check both arrived.
		"build.js": `const fs = require("fs"), crypto = require("crypto");
const status = fs.readFileSync("/proc/self/status", "utf8");
for (const field of ["CapEff", "CapBnd"]) {
  const match = status.match(new RegExp("^" + field + ":\\s*([0-9a-f]+)$", "mi"));
  if (!match || (BigInt("0x" + match[1]) & ((1n << 12n) | (1n << 21n))) !== 0n) {
    throw new Error("build steps must not inherit daemon SYS_ADMIN or NET_ADMIN");
  }
}
const sha = crypto.createHash("sha256").update(process.env.API_KEY || "").digest("hex");
fs.writeFileSync("build.txt", (process.env.BUILD_FLAVOR || "none") + " " + sha);
`,
		"index.js": `const http = require("http"), fs = require("fs");
const port = process.env.PORT || 3000;
http.createServer((req, res) => res.end("hello from railpack " + fs.readFileSync(__dirname + "/build.txt", "utf8"))).listen(port);
`,
	})
	img := e.image("railpack")
	var logs logBuf
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	res, err := b.Build(ctx, &agentpb.Build{
		OrgId: e.org("orga"), ProjectId: "prj1", ServiceId: "svc2", DeploymentId: "dep1",
		RepoUrl: url, Image: img,
		BuildSecrets: map[string]string{"API_KEY": secretValue},
		BuildEnv:     map[string]string{"BUILD_FLAVOR": "plain"},
	}, logs.write)
	if err != nil {
		t.Fatalf("build: %v\n%s", err, logs.String())
	}
	t.Logf("build log:\n%s", logs.String())
	if res.Builder != KindRailpack {
		t.Fatalf("builder %s", res.Builder)
	}
	if mode == ModeStandard {
		assertStandardBuildkitIsolation(t, ctx, b, e.org("orga"))
	}
	if strings.Contains(logs.String(), secretValue) {
		t.Fatal("secret in build log")
	}
	if imageContains(t, e.docker, img, secretValue) {
		t.Fatal("secret value found in saved image")
	}
	// The Railpack frontend has no label option; the nested gateway build stamps the org.
	if ins, err := e.docker.ImageInspect(ctx, img); err != nil || ins.Config == nil || ins.Config.Labels[LabelImageOrg] != e.org("orga") {
		t.Fatalf("railpack image not labelled with its org: %v", err)
	}

	id := startContainer(t, e.docker, img, []string{"PORT=3000"}, "3000/tcp")
	port := hostPort(t, e.docker, id, "3000/tcp")
	deadline := time.Now().Add(60 * time.Second)
	for {
		resp, err := http.Get("http://127.0.0.1:" + port + "/")
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			sum := sha256.Sum256([]byte(secretValue))
			if want := "hello from railpack plain " + hex.EncodeToString(sum[:]); string(body) != want {
				t.Fatalf("body %q, want %q", body, want)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("app never answered: %v\n%s", err, containerLogs(e.docker, id))
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func TestOrgsGetSeparateBuildkitd(t *testing.T) {
	e := newEnv(t)
	var hooks sync.Map // network name -> isolation refresh ran before the daemon existed
	b := e.builder(Config{NetworkHook: func(ctx context.Context) error {
		list, err := e.docker.NetworkList(ctx, client.NetworkListOptions{Filters: client.Filters{}.Add("label", testLabel+"=1")})
		if err != nil {
			return err
		}
		for _, n := range list.Items {
			if strings.HasPrefix(n.Name, e.prefix) {
				hooks.Store(n.Name, true)
			}
		}
		return nil
	}})
	url, _ := repo(t, map[string]string{"Dockerfile": "FROM busybox:1.36\nRUN echo built > /x\n"})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	orgs := []string{e.org("orgx"), e.org("orgy")}
	var wg sync.WaitGroup
	errs := make([]error, len(orgs))
	for i, org := range orgs {
		wg.Go(func() {
			_, errs[i] = b.Build(ctx, &agentpb.Build{OrgId: org, ProjectId: "p", ServiceId: "s", RepoUrl: url, Image: e.image("org" + fmt.Sprint(i))}, nil)
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	ids := map[string]bool{}
	for _, org := range orgs {
		info, err := e.docker.ContainerInspect(ctx, e.prefix+org, client.ContainerInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		c := info.Container
		if c.Config.Labels[LabelBuildkit] != "1" || c.Config.Labels[LabelOrg] != org || !c.State.Running {
			t.Fatalf("container for %s: labels %v running %v", org, c.Config.Labels, c.State.Running)
		}
		if c.HostConfig.Privileged {
			t.Fatal("buildkitd must not be privileged")
		}
		if len(c.HostConfig.PortBindings) != 0 || len(c.NetworkSettings.Ports) != 0 {
			t.Fatalf("buildkitd publishes ports: %v", c.NetworkSettings.Ports)
		}
		if len(c.Mounts) != 1 || c.Mounts[0].Type != "volume" || !strings.HasPrefix(c.Mounts[0].Name, e.prefix+org+"-state-") {
			t.Fatalf("mounts %+v", c.Mounts)
		}
		if _, ok := c.NetworkSettings.Networks[e.prefix+org]; !ok || len(c.NetworkSettings.Networks) != 1 {
			t.Fatalf("networks %v", c.NetworkSettings.Networks)
		}
		// Covered by the bth-+ isolation wildcard from the start, and the rules were refreshed.
		n, err := e.docker.NetworkInspect(ctx, e.prefix+org, client.NetworkInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if br := n.Network.Options["com.docker.network.bridge.name"]; !strings.HasPrefix(br, "bth-") {
			t.Fatalf("buildkitd bridge %q is not covered by the isolation wildcard", br)
		}
		if _, ok := hooks.Load(e.prefix + org); !ok {
			t.Fatal("isolation was not refreshed for the new buildkitd network")
		}
		hc := c.HostConfig
		if hc.PidsLimit == nil || *hc.PidsLimit != 4096 || hc.Memory <= 0 || hc.NanoCPUs <= 0 {
			t.Fatalf("buildkitd limits: pids %v memory %d cpus %d", hc.PidsLimit, hc.Memory, hc.NanoCPUs)
		}
		ids[c.ID] = true
	}
	if len(ids) != 2 {
		t.Fatal("orgs share a buildkitd")
	}
	for i, org := range orgs {
		img, err := e.docker.ImageInspect(ctx, e.image("org"+fmt.Sprint(i)))
		if err != nil {
			t.Fatal(err)
		}
		if img.Config == nil || img.Config.Labels[LabelImageOrg] != org {
			t.Fatalf("image of %s is not labelled with its org: %+v", org, img.Config)
		}
	}

	// Idle reaper: a fresh Builder knows only the start time, so with a tiny timeout it stops
	// both; the next build starts the daemon again.
	reaper := e.builder(Config{IdleTimeout: time.Millisecond})
	time.Sleep(10 * time.Millisecond)
	reaper.ReapIdle(ctx)
	_ = reaper.Close() // its ticker would otherwise keep stopping daemons the other Builder uses
	for _, org := range orgs {
		info, err := e.docker.ContainerInspect(ctx, e.prefix+org, client.ContainerInspectOptions{})
		if err != nil || info.Container.State.Running {
			t.Fatalf("buildkitd for %s not stopped (err %v)", org, err)
		}
	}
	if _, err := b.Build(ctx, &agentpb.Build{OrgId: orgs[0], ProjectId: "p", ServiceId: "s", RepoUrl: url, Image: e.image("again")}, nil); err != nil {
		t.Fatalf("rebuild after reap: %v", err)
	}
}

func TestBuildCancelStopsSolve(t *testing.T) {
	e := newEnv(t)
	b := e.builder(Config{})
	url, _ := repo(t, map[string]string{"Dockerfile": "FROM busybox:1.36\nRUN echo started && sleep 600\n"})
	ctx, cancel := context.WithCancel(context.Background())
	var logs logBuf
	started := make(chan struct{})
	var once sync.Once
	log := func(c []byte) {
		logs.write(c)
		if strings.Contains(logs.String(), "started") {
			once.Do(func() { close(started) })
		}
	}
	done := make(chan error, 1)
	go func() {
		_, err := b.Build(ctx, &agentpb.Build{OrgId: e.org("orgc"), ProjectId: "p", ServiceId: "s", RepoUrl: url, Image: e.image("cancel")}, log)
		done <- err
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("build ended early: %v\n%s", err, logs.String())
	case <-time.After(5 * time.Minute):
		t.Fatalf("build never started\n%s", logs.String())
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("Build did not return after cancel")
	}
}

// ---- helpers ----

func runOnce(t *testing.T, docker *client.Client, img string, env []string) string {
	t.Helper()
	ctx := context.Background()
	c, err := docker.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{Image: img, Env: env, Labels: map[string]string{testLabel: "1"}},
		// A file log on either engine: a Podman host's default driver may be journald, which
		// the logs endpoint cannot read back everywhere.
		HostConfig: &container.HostConfig{NetworkMode: "none", LogConfig: engine.Config{}.EngineKind().LogConfig(container.LogConfig{Type: "json-file"})},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer docker.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true})
	if _, err := docker.ContainerStart(ctx, c.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	w := docker.ContainerWait(ctx, c.ID, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	select {
	case <-w.Result:
	case err := <-w.Error:
		t.Fatal(err)
	case <-time.After(time.Minute):
		t.Fatal("container did not exit")
	}
	return containerLogs(docker, c.ID)
}

func startContainer(t *testing.T, docker *client.Client, img string, env []string, port string) string {
	t.Helper()
	ctx := context.Background()
	p := network.MustParsePort(port)
	c, err := docker.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{Image: img, Env: env, Labels: map[string]string{testLabel: "1"}, ExposedPorts: network.PortSet{p: {}}},
		HostConfig: &container.HostConfig{PortBindings: network.PortMap{
			p: {{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: ""}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = docker.ContainerRemove(context.Background(), c.ID, client.ContainerRemoveOptions{Force: true})
	})
	if _, err := docker.ContainerStart(ctx, c.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	return c.ID
}

func hostPort(t *testing.T, docker *client.Client, id, port string) string {
	t.Helper()
	for range 50 {
		info, err := docker.ContainerInspect(context.Background(), id, client.ContainerInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if b := info.Container.NetworkSettings.Ports[network.MustParsePort(port)]; len(b) > 0 && b[0].HostPort != "" {
			return b[0].HostPort
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("no host port")
	return ""
}

func containerLogs(docker *client.Client, id string) string {
	rc, err := docker.ContainerLogs(context.Background(), id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true})
	if err != nil {
		return err.Error()
	}
	defer rc.Close()
	var out bytes.Buffer
	_, _ = stdcopy.StdCopy(&out, &out, rc)
	return out.String()
}

// imageContains saves the image and searches every blob, decompressing gzip layers and
// descending into layer tarballs.
func imageContains(t *testing.T, docker *client.Client, img, needle string) bool {
	t.Helper()
	rc, err := docker.ImageSave(context.Background(), []string{img})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	found, err := tarContains(rc, []byte(needle), 0)
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func tarContains(r io.Reader, needle []byte, depth int) (bool, error) {
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if bytes.Contains([]byte(hdr.Name), needle) || bytes.Contains([]byte(hdr.Linkname), needle) {
			return true, nil
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return false, err
		}
		if bytes.HasPrefix(data, []byte{0x1f, 0x8b}) {
			if zr, err := gzip.NewReader(bytes.NewReader(data)); err == nil {
				if d, err := io.ReadAll(bufio.NewReader(zr)); err == nil {
					data = d
				}
			}
		}
		if bytes.Contains(data, needle) {
			return true, nil
		}
		if depth < 2 && len(data) >= 512 && string(data[257:262]) == "ustar" {
			if ok, err := tarContains(bytes.NewReader(data), needle, depth+1); err == nil && ok {
				return true, nil
			}
		}
	}
}
