//go:build docker

package configsrv_test

// End to end with the real binaries: berth-panel on this host (127.0.0.1:27500, gRPC on the
// default bridge's gateway :27501) and berth-agent as root inside one privileged docker:dind
// container (berthtest-config-dind; test infrastructure only), so the agent's iptables rules apply
// inside that container's network namespace and never on this host. No agent ever talks to this
// host's Docker daemon (the panel would remove containers it does not know).
//
// Two orgs, two projects, production and a preview: each app reads its own config through
// BERTH_CONFIG_URL; another environment's gateway and the host's other ports are dropped; a
// token of another environment is refused on the app's own gateway; a long poll sees a change
// within a second; reads keep working with the panel stopped.
//
// BERTH_TEST_CONFIG_MEM=1 instead deploys ~20 environments, measures the RSS of panel and
// agent, then holds 200 long polls and measures again. BERTH_TEST_PANEL_BIN and
// BERTH_TEST_AGENT_BIN use prebuilt binaries; with BERTH_TEST_BASELINE=1 (binaries without
// config) only the RSS after deploying is measured.

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/core"
	projconfig "github.com/evumi/berth/internal/panel/config"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

const (
	dindName  = "berthtest-config-dind"
	dindImage = "docker:29-dind"
	appImage  = "busybox:1.37"
	httpAddr  = "127.0.0.1:27500"
	grpcPort  = "27501"
	agentData = "/var/lib/berth/agent"
)

type rig struct {
	t        *testing.T
	ctx      context.Context
	cli      *client.Client
	gw       string // this host's address on Docker's default bridge
	dindIP   string
	dataDir  string
	panel    *exec.Cmd
	api      *apiClient
	agentLog *os.File
}

func repoRoot(t *testing.T) string {
	dir, _ := os.Getwd()
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}

func buildBins(t *testing.T) (panel, agent string) {
	panel, agent = os.Getenv("BERTH_TEST_PANEL_BIN"), os.Getenv("BERTH_TEST_AGENT_BIN")
	if panel != "" && agent != "" {
		return panel, agent
	}
	out := t.TempDir()
	root := repoRoot(t)
	for _, b := range []string{"berth-panel", "berth-agent"} {
		cmd := exec.Command("go", "build", "-o", filepath.Join(out, b), "./cmd/"+b)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build: %v\n%s", err, b)
		}
	}
	return filepath.Join(out, "berth-panel"), filepath.Join(out, "berth-agent")
}

// exec runs argv inside the dind container and returns its combined output.
func (r *rig) exec(timeout time.Duration, env []string, argv ...string) (string, error) {
	ctx, cancel := context.WithTimeout(r.ctx, timeout)
	defer cancel()
	ex, err := r.cli.ExecCreate(ctx, dindName, client.ExecCreateOptions{Cmd: argv, Env: env, AttachStdout: true, AttachStderr: true})
	if err != nil {
		return "", err
	}
	att, err := r.cli.ExecAttach(ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		return "", err
	}
	defer att.Close()
	var out bytes.Buffer
	done := make(chan struct{})
	go func() { _, _ = stdcopy.StdCopy(&out, &out, att.Reader); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		return out.String(), ctx.Err()
	}
	ins, err := r.cli.ExecInspect(context.Background(), ex.ID, client.ExecInspectOptions{})
	if err != nil {
		return out.String(), err
	}
	if ins.ExitCode != 0 {
		return out.String(), fmt.Errorf("exit %d", ins.ExitCode)
	}
	return out.String(), nil
}

func (r *rig) must(timeout time.Duration, argv ...string) string {
	r.t.Helper()
	out, err := r.exec(timeout, nil, argv...)
	if err != nil {
		r.t.Fatalf("%v: %v\n%s", argv, err, out)
	}
	return out
}

func (r *rig) copyFile(src, dst string, mode int64) {
	r.t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		r.t.Fatal(err)
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: filepath.Base(dst), Mode: mode, Size: int64(len(b)), ModTime: time.Now()}); err != nil {
		r.t.Fatal(err)
	}
	_, _ = tw.Write(b)
	_ = tw.Close()
	if _, err := r.cli.CopyToContainer(r.ctx, dindName, client.CopyToContainerOptions{DestinationPath: filepath.Dir(dst), Content: &buf}); err != nil {
		r.t.Fatal(err)
	}
}

func startDind(t *testing.T, ctx context.Context, cli *client.Client) string {
	_, _ = cli.ContainerRemove(ctx, dindName, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	if _, err := cli.ImageInspect(ctx, dindImage); err != nil {
		t.Skipf("%s not present: %v", dindImage, err)
	}
	_, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name:       dindName,
		Config:     &container.Config{Image: dindImage, Env: []string{"DOCKER_TLS_CERTDIR="}, Labels: map[string]string{"berth.test": "1"}},
		HostConfig: &container.HostConfig{Privileged: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if os.Getenv("BERTH_TEST_KEEP") == "" {
			_, _ = cli.ContainerRemove(context.Background(), dindName, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		}
	})
	if _, err := cli.ContainerStart(ctx, dindName, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	ins, err := cli.ContainerInspect(ctx, dindName, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, ep := range ins.Container.NetworkSettings.Networks {
		return ep.IPAddress.String()
	}
	t.Fatal("dind has no address")
	return ""
}

// ---- panel API ----

type apiClient struct {
	t    *testing.T
	base string
	hc   *http.Client
}

func (a *apiClient) do(method, path string, body any, out any) int {
	a.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, a.base+"/api/v1"+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	u, _ := url.Parse(a.base)
	for _, c := range a.hc.Jar.Cookies(u) {
		if c.Name == "berth_csrf" {
			req.Header.Set("X-Berth-CSRF", c.Value)
		}
	}
	res, err := a.hc.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if out != nil && res.StatusCode < 300 {
		if err := json.Unmarshal(b, out); err != nil {
			a.t.Fatalf("%s %s: %v: %s", method, path, err, b)
		}
	}
	if res.StatusCode >= 300 && out != nil {
		a.t.Fatalf("%s %s: %d %s", method, path, res.StatusCode, b)
	}
	return res.StatusCode
}

func newRig(t *testing.T) *rig {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	t.Cleanup(cancel)
	cli, err := client.New(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Skip(err)
	}
	panelBin, agentBin := buildBins(t)
	bridge, err := cli.NetworkInspect(ctx, "bridge", client.NetworkInspectOptions{})
	if err != nil || len(bridge.Network.IPAM.Config) == 0 {
		t.Skipf("default bridge: %v", err)
	}
	r := &rig{t: t, ctx: ctx, cli: cli, gw: bridge.Network.IPAM.Config[0].Gateway.String(), dataDir: t.TempDir()}
	r.dindIP = startDind(t, ctx, cli)
	r.copyFile(agentBin, "/usr/local/bin/berth-agent", 0o755)
	// the dind daemon needs a moment
	for i := 0; ; i++ {
		if _, err := r.exec(10*time.Second, nil, "docker", "info"); err == nil {
			break
		}
		if i > 60 {
			t.Fatal("dind docker did not start")
		}
		time.Sleep(time.Second)
	}
	// the app image, from this host (no registry round trip for the first pull)
	rc, err := cli.ImageSave(ctx, []string{appImage})
	if err != nil {
		t.Skipf("save %s: %v", appImage, err)
	}
	img, _ := io.ReadAll(rc)
	rc.Close()
	tmp := filepath.Join(r.dataDir, "app.tar")
	_ = os.WriteFile(tmp, img, 0o600)
	r.copyFile(tmp, "/root/app.tar", 0o644)
	r.must(2*time.Minute, "docker", "load", "-i", "/root/app.tar")

	r.startPanel(panelBin)
	jar, _ := cookiejar.New(nil)
	r.api = &apiClient{t: t, base: "http://" + httpAddr, hc: &http.Client{Jar: jar, Timeout: 30 * time.Second}}
	return r
}

func (r *rig) startPanel(bin string) {
	log, _ := os.Create(filepath.Join(r.dataDir, "panel.log"))
	r.panel = exec.Command(bin, "--data-dir", filepath.Join(r.dataDir, "panel"), "--http", httpAddr,
		"--grpc", r.gw+":"+grpcPort, "--advertise-grpc", r.gw+":"+grpcPort, "--no-acme", "--panel-url", "http://"+httpAddr)
	r.panel.Stdout, r.panel.Stderr = log, log
	if err := r.panel.Start(); err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() {
		if r.panel.ProcessState == nil {
			_ = r.panel.Process.Signal(syscall.SIGTERM)
			_ = r.panel.Wait()
		}
	})
	for i := 0; ; i++ {
		if res, err := http.Get("http://" + httpAddr + "/api/v1/setup"); err == nil {
			res.Body.Close()
			return
		}
		if i > 100 {
			r.t.Fatal("panel did not start")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (r *rig) stopPanel() {
	_ = r.panel.Process.Signal(syscall.SIGTERM)
	_ = r.panel.Wait()
}

var fpRE = regexp.MustCompile(`--ca-sha256 ([0-9a-f]{64})`)

// joinAgent enrolls the dind node and runs its agent (root, iptables in dind's namespace).
func (r *rig) joinAgent() {
	var jt struct{ Token, Command string }
	r.api.do("POST", "/nodes/join-tokens", map[string]bool{"ingress": false}, &jt)
	m := fpRE.FindStringSubmatch(jt.Command)
	if m == nil {
		r.t.Fatalf("join command %q", jt.Command)
	}
	panel := r.gw + ":" + grpcPort
	if out, err := r.exec(time.Minute, []string{"BERTH_JOIN_TOKEN=" + jt.Token}, "berth-agent", "enroll", "--panel", panel,
		"--ca-sha256", m[1], "--data-dir", agentData, "--hostname", "dind"); err != nil {
		r.t.Fatalf("enroll: %v\n%s", err, out)
	}
	ex, err := r.cli.ExecCreate(r.ctx, dindName, client.ExecCreateOptions{AttachStdout: true, AttachStderr: true,
		Cmd: []string{"berth-agent", "run", "--panel", panel, "--data-dir", agentData, "--backend-ip", r.dindIP,
			"--traefik-metrics", "off", "--edge", "off"}})
	if err != nil {
		r.t.Fatal(err)
	}
	att, err := r.cli.ExecAttach(r.ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		r.t.Fatal(err)
	}
	r.agentLog, _ = os.Create(filepath.Join(r.dataDir, "agent.log"))
	go func() { _, _ = stdcopy.StdCopy(r.agentLog, r.agentLog, att.Reader); att.Close() }()
	for i := 0; ; i++ {
		var list struct {
			Items []struct {
				Status   string   `json:"status"`
				Warnings []string `json:"warnings"`
			} `json:"items"`
		}
		r.api.do("GET", "/nodes", nil, &list)
		nodes := list.Items
		if len(nodes) == 1 && nodes[0].Status == "online" {
			r.t.Logf("node online; warnings: %v", nodes[0].Warnings)
			return
		}
		if i > 120 {
			r.t.Fatalf("node not online: %+v (see %s)", nodes, r.agentLog.Name())
		}
		time.Sleep(500 * time.Millisecond)
	}
}

type world struct {
	orgA, orgB string
}

func (r *rig) setup() world {
	var s struct {
		Org struct{ ID string } `json:"org"`
	}
	r.api.do("POST", "/setup", map[string]string{"email": "owner@example.com", "password": "correct horse battery", "name": "Owner", "org_name": "Alpha"}, &s)
	var b struct{ ID string }
	r.api.do("POST", "/orgs", map[string]string{"name": "Bravo"}, &b)
	return world{orgA: s.Org.ID, orgB: b.ID}
}

func (r *rig) project(org, name string) (projectID, prodID string) {
	var p struct {
		Project struct{ ID string } `json:"project"`
		Env     struct{ ID string } `json:"production_environment"`
	}
	r.api.do("POST", "/orgs/"+org+"/projects", map[string]string{"name": name}, &p)
	return p.Project.ID, p.Env.ID
}

func (r *rig) service(org, project string) string {
	var s struct{ ID string }
	r.api.do("POST", "/orgs/"+org+"/projects/"+project+"/services", map[string]any{
		"name": "app", "source": map[string]any{"type": "image", "image": appImage}, "command": []string{"sleep", "100000"},
	}, &s)
	return s.ID
}

func (r *rig) deploy(org, svc, env string) string {
	var d struct{ ID string }
	r.api.do("POST", "/orgs/"+org+"/services/"+svc+"/deployments", map[string]string{"environment_id": env}, &d)
	return d.ID
}

func (r *rig) waitLive(org, dep string) {
	for i := 0; ; i++ {
		var d struct {
			Deployment struct{ Status, Error string } `json:"deployment"`
		}
		r.api.do("GET", "/orgs/"+org+"/deployments/"+dep, nil, &d)
		switch d.Deployment.Status {
		case "live":
			return
		case "failed", "cancelled":
			r.t.Fatalf("deployment %s: %s %s", dep, d.Deployment.Status, d.Deployment.Error)
		}
		if i > 600 {
			r.t.Fatalf("deployment %s still %s", dep, d.Deployment.Status)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (r *rig) putConfig(org, project, env string, doc any, base int64) int64 {
	var v struct{ Version int64 }
	r.api.do("PUT", "/orgs/"+org+"/projects/"+project+"/environments/"+env+"/config", map[string]any{"document": doc, "base_version": base}, &v)
	return v.Version
}

// container is the app container of an environment in dind.
func (r *rig) container(env string) string {
	out := strings.TrimSpace(r.must(30*time.Second, "docker", "ps", "-q", "--filter", "label=berth.env="+env))
	if out == "" || strings.Contains(out, "\n") {
		r.t.Fatalf("containers of %s: %q", env, out)
	}
	return out
}

func (r *rig) envOf(ctr, key string) string {
	return strings.TrimSpace(r.must(30*time.Second, "docker", "exec", ctr, "printenv", key))
}

// fetch runs busybox wget in the app container. code is the HTTP status (0: no HTTP answer),
// body the response, detail wget's error line.
func (r *rig) fetch(ctr, url, token string, headers ...string) (code int, body string) {
	argv := []string{"docker", "exec", ctr, "wget", "-q", "-T", "3", "-S", "-O", "-"}
	if token != "" {
		argv = append(argv, "--header", "Authorization: Bearer "+token)
	}
	for _, h := range headers {
		argv = append(argv, "--header", h)
	}
	out, _ := r.exec(30*time.Second, nil, append(argv, url)...)
	if m := regexp.MustCompile(`HTTP/1\.[01] (\d{3})`).FindAllStringSubmatch(out, -1); m != nil {
		code, _ = strconv.Atoi(m[len(m)-1][1])
	}
	return code, out
}

func (r *rig) rss(pidSource func() (string, error)) int {
	r.t.Helper()
	status, err := pidSource()
	if err != nil {
		r.t.Fatal(err)
	}
	m := regexp.MustCompile(`VmRSS:\s+(\d+) kB`).FindStringSubmatch(status)
	if m == nil {
		r.t.Fatalf("no VmRSS in %q", status)
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

func (r *rig) panelRSS() int {
	return r.rss(func() (string, error) {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", r.panel.Process.Pid))
		return string(b), err
	})
}

func (r *rig) agentRSS() int {
	return r.rss(func() (string, error) {
		pid := strings.TrimSpace(r.must(10*time.Second, "pidof", "berth-agent"))
		return r.exec(10*time.Second, nil, "cat", "/proc/"+strings.Fields(pid)[0]+"/status")
	})
}

func TestConfigDind(t *testing.T) {
	if os.Getenv("BERTH_TEST_CONFIG_MEM") != "" {
		memory(t)
		return
	}
	r := newRig(t)
	w := r.setup()
	r.joinAgent()

	pa, prodA := r.project(w.orgA, "alpha")
	pb, prodB := r.project(w.orgB, "bravo")
	// A preview of project alpha (pull request previews come from GitHub; here through the store,
	// with the same snapshot the preview manager takes).
	db, err := sqlite.Open(filepath.Join(r.dataDir, "panel", "berth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	r.putConfig(w.orgA, pa, prodA, map[string]any{"who": "alpha-production", "flags": map[string]bool{"beta": false}}, 0)
	r.putConfig(w.orgB, pb, prodB, map[string]any{"who": "bravo-production"}, 0)
	prev := &core.Environment{ProjectID: pa, Kind: core.EnvPreview, Name: "pr-1", PRNumber: 1, Status: core.EnvActive}
	if err := db.Org(w.orgA).CreateEnvironment(r.ctx, prev); err != nil {
		t.Fatal(err)
	}
	if err := (&projconfig.Service{Store: db}).SnapshotPreview(r.ctx, w.orgA, prev); err != nil {
		t.Fatal(err)
	}
	r.putConfig(w.orgA, pa, prev.ID, map[string]any{"who": "alpha-preview", "flags": map[string]bool{"beta": true}}, 1)

	sa, sb := r.service(w.orgA, pa), r.service(w.orgB, pb)
	deps := [][2]string{{w.orgA, r.deploy(w.orgA, sa, prodA)}, {w.orgA, r.deploy(w.orgA, sa, prev.ID)}, {w.orgB, r.deploy(w.orgB, sb, prodB)}}
	for _, d := range deps {
		r.waitLive(d[0], d[1])
	}
	type app struct {
		name, env, ctr, url, tok, gw, want string
	}
	apps := []*app{{name: "A production", env: prodA, want: "alpha-production"}, {name: "A preview", env: prev.ID, want: "alpha-preview"},
		{name: "B production", env: prodB, want: "bravo-production"}}
	for _, a := range apps {
		a.ctr = r.container(a.env)
		a.url, a.tok = r.envOf(a.ctr, "BERTH_CONFIG_URL"), r.envOf(a.ctr, "BERTH_CONFIG_TOKEN")
		u, _ := url.Parse(a.url)
		a.gw = u.Hostname()
		if u.Port() != "7300" || !configdoc.WellFormed(a.tok) {
			t.Fatalf("%s: BERTH_CONFIG_URL %q, token well formed %v", a.name, a.url, configdoc.WellFormed(a.tok))
		}
		t.Logf("%s: BERTH_CONFIG_URL=%s", a.name, a.url)
	}
	if apps[0].gw == apps[1].gw || apps[0].gw == apps[2].gw {
		t.Fatal("environments share a gateway")
	}

	// 1. each app reads its own document through its gateway
	for _, a := range apps {
		code, body := r.fetch(a.ctr, a.url+"/v1/config", a.tok)
		if code != 200 || !strings.Contains(body, `"who":"`+a.want+`"`) {
			t.Fatalf("%s reads its config: %d %s", a.name, code, body)
		}
		code, body = r.fetch(a.ctr, a.url+"/v1/config/who", a.tok)
		if code != 200 || !strings.Contains(body, `"`+a.want+`"`) {
			t.Fatalf("%s reads a key: %d %s", a.name, code, body)
		}
	}
	t.Log("each app reads its own config through BERTH_CONFIG_URL")

	// 2. another environment's token on the app's own gateway: refused
	for _, pair := range [][2]int{{0, 2}, {0, 1}, {2, 0}, {1, 0}} {
		a, b := apps[pair[0]], apps[pair[1]]
		if code, body := r.fetch(a.ctr, a.url+"/v1/config", b.tok); code != 401 {
			t.Fatalf("%s with %s's token on its own gateway: %d %s", a.name, b.name, code, body)
		}
	}
	t.Log("tokens of other environments are refused (401) on an app's own gateway")

	// 3. other gateways and the host's other ports are dropped (iptables in dind's namespace)
	for _, pair := range [][2]int{{0, 2}, {0, 1}, {2, 0}} {
		a, b := apps[pair[0]], apps[pair[1]]
		if code, body := r.fetch(a.ctr, "http://"+b.gw+":7300/v1/config", b.tok); code != 0 || !strings.Contains(body, "timed out") {
			t.Fatalf("%s reached %s's gateway: %d %s", a.name, b.name, code, body)
		}
	}
	for _, target := range []string{apps[0].gw + ":2375", apps[0].gw + ":22", r.dindIP + ":7300", r.dindIP + ":2375"} {
		if code, body := r.fetch(apps[0].ctr, "http://"+target+"/", apps[0].tok); code != 0 || !strings.Contains(body, "timed out") {
			t.Fatalf("A production reached host port %s: %d %s", target, code, body)
		}
	}
	t.Log("another environment's gateway, the host's other ports and other host addresses are dropped")

	// 4. a change reaches a long poll in under a second
	_, digest := r.fetch(apps[0].ctr, apps[0].url+"/v1/config", apps[0].tok)
	etag := regexp.MustCompile(`(?i)ETag: ("[0-9a-f]{32}")`).FindStringSubmatch(digest)
	if etag == nil {
		t.Fatalf("no ETag in %s", digest)
	}
	type res struct {
		code int
		body string
		at   time.Time
	}
	done := make(chan res, 1)
	go func() {
		code, body := r.fetchWait(apps[0].ctr, apps[0].url+"/v1/config?wait=30", apps[0].tok, "If-None-Match: "+etag[1])
		done <- res{code, body, time.Now()}
	}()
	time.Sleep(1500 * time.Millisecond)
	start := time.Now()
	r.putConfig(w.orgA, pa, prodA, map[string]any{"who": "alpha-production", "flags": map[string]bool{"beta": true}}, 1)
	saved := time.Now()
	got := <-done
	if got.code != 200 || !strings.Contains(got.body, `"beta":true`) {
		t.Fatalf("long poll: %d %s", got.code, got.body)
	}
	lat := got.at.Sub(start)
	t.Logf("long poll answered %v after the PUT was sent (%v after it returned), docker exec included", lat.Round(time.Millisecond), got.at.Sub(saved).Round(time.Millisecond))
	if lat > time.Second {
		t.Fatalf("change took %v to reach the long poll", lat)
	}

	// 5. the panel stops: reads keep working from the agent's memory
	r.stopPanel()
	for _, a := range apps {
		if code, body := r.fetch(a.ctr, a.url+"/v1/config", a.tok); code != 200 || !strings.Contains(body, a.want) {
			t.Fatalf("%s with the panel stopped: %d %s", a.name, code, body)
		}
	}
	t.Log("reads keep working with the panel stopped")
	if out, err := r.exec(10*time.Second, nil, "iptables", "-S", "BERTH-ISO-IN"); err == nil {
		t.Logf("BERTH-ISO-IN in dind:\n%s", out)
	}
}

// fetchWait is fetch without wget's 3 s network timeout (a long poll stays silent).
func (r *rig) fetchWait(ctr, url, token string, headers ...string) (int, string) {
	argv := []string{"docker", "exec", ctr, "wget", "-q", "-S", "-O", "-", "--header", "Authorization: Bearer " + token}
	for _, h := range headers {
		argv = append(argv, "--header", h)
	}
	out, _ := r.exec(60*time.Second, nil, append(argv, url)...)
	code := 0
	if m := regexp.MustCompile(`HTTP/1\.[01] (\d{3})`).FindAllStringSubmatch(out, -1); m != nil {
		code, _ = strconv.Atoi(m[len(m)-1][1])
	}
	return code, out
}

func memory(t *testing.T) {
	r := newRig(t)
	w := r.setup()
	r.joinAgent()
	baseline := os.Getenv("BERTH_TEST_BASELINE") != ""
	const envs = 20
	type env struct{ org, project, prod, svc, dep string }
	var all []env
	for i := 0; i < envs; i++ {
		org := w.orgA
		if i%2 == 1 {
			org = w.orgB
		}
		p, prod := r.project(org, fmt.Sprintf("p%02d", i))
		e := env{org: org, project: p, prod: prod, svc: r.service(org, p)}
		if !baseline {
			doc := map[string]any{"name": e.project, "flags": map[string]bool{"a": true, "b": false}, "limits": map[string]int{"rpm": 60 + i}}
			r.putConfig(org, p, prod, doc, 0)
		}
		e.dep = r.deploy(org, e.svc, prod)
		all = append(all, e)
	}
	for _, e := range all {
		r.waitLive(e.org, e.dep)
	}
	time.Sleep(15 * time.Second) // heartbeats, metrics, a resync
	p1, a1 := r.panelRSS(), r.agentRSS()
	t.Logf("RSS with %d environments deployed: panel %d KiB, agent %d KiB", envs, p1, a1)
	if baseline {
		return
	}
	// 200 long polls held at once, 10 per environment, each with its own token
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i, e := range all {
		ctr := r.container(e.prod)
		u, tok := r.envOf(ctr, "BERTH_CONFIG_URL"), r.envOf(ctr, "BERTH_CONFIG_TOKEN")
		_, head := r.fetch(ctr, u+"/v1/config", tok)
		etag := regexp.MustCompile(`(?i)ETag: ("[0-9a-f]{32}")`).FindStringSubmatch(head)
		if etag == nil {
			t.Fatalf("env %d: %s", i, head)
		}
		// one shell in the container starts 10 pollers, so 200 polls cost 20 docker execs
		script := fmt.Sprintf(`for i in 1 2 3 4 5 6 7 8 9 10; do wget -q -O /dev/null --header "Authorization: Bearer %s" --header 'If-None-Match: %s' '%s/v1/config?wait=60' & done; wait`, tok, etag[1], u)
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = r.exec(90*time.Second, nil, "docker", "exec", ctr, "sh", "-c", script)
		}()
	}
	time.Sleep(10 * time.Second)
	conns := strings.TrimSpace(r.must(10*time.Second, "sh", "-c", "netstat -tn 2>/dev/null | grep -c ':7300 .*ESTABLISHED' || true"))
	p2, a2 := r.panelRSS(), r.agentRSS()
	t.Logf("RSS with 200 long polls held (%s established connections to :7300): panel %d KiB, agent %d KiB", conns, p2, a2)
	close(stop)
	wg.Wait()
}
