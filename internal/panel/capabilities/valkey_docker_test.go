//go:build docker

package capabilities_test

// End to end with the real binaries: berth-panel on this host (127.0.0.1:28000, gRPC on the
// default bridge's gateway :28001) and berth-agent as root inside one privileged docker:dind
// container (berthtest-valkey-dind; test infrastructure only), so the agent's iptables rules
// apply inside that container's network namespace and never on this host. No agent ever talks to
// this host's Docker daemon.
//
// kv on: the project's Valkey is provisioned; the production app writes and reads through
// BERTH_KV_URL; the preview app cannot touch production's keys (NOPERM) nor run dangerous
// commands; /v1/kv on the config listener; the panel's KV API; writing past maxmemory fails
// (noeviction); disable without confirm is 422, with confirm the container, volume and users
// go; a project delete tears its Valkey down. RSS of the Valkey and the panel are logged.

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
	"syscall"
	"testing"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/capabilities"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

const (
	dindName  = "berthtest-valkey-dind"
	dindImage = "docker:29-dind"
	appImage  = capabilities.Image // has valkey-cli and busybox wget
	httpAddr  = "127.0.0.1:28000"
	grpcPort  = "28001"
	agentData = "/var/lib/berth/agent"
)

type rig struct {
	t        *testing.T
	ctx      context.Context
	cli      *client.Client
	gw       string
	dindIP   string
	dataDir  string
	panel    *exec.Cmd
	api      *apiClient
	agentLog *os.File
	name     string // the dind container
	http     string // the panel's HTTP address on this host
	grpc     string // the panel's gRPC port on the bridge gateway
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

func (r *rig) exec(timeout time.Duration, env []string, argv ...string) (string, error) {
	ctx, cancel := context.WithTimeout(r.ctx, timeout)
	defer cancel()
	ex, err := r.cli.ExecCreate(ctx, r.name, client.ExecCreateOptions{Cmd: argv, Env: env, AttachStdout: true, AttachStderr: true})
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
	if _, err := r.cli.CopyToContainer(r.ctx, r.name, client.CopyToContainerOptions{DestinationPath: filepath.Dir(dst), Content: &buf}); err != nil {
		r.t.Fatal(err)
	}
}

func startDind(t *testing.T, ctx context.Context, cli *client.Client, name string) string {
	_, _ = cli.ContainerRemove(ctx, name, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	if _, err := cli.ImageInspect(ctx, dindImage); err != nil {
		t.Skipf("%s not present: %v", dindImage, err)
	}
	_, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name:       name,
		Config:     &container.Config{Image: dindImage, Env: []string{"DOCKER_TLS_CERTDIR="}, Labels: map[string]string{"berth.test": "1"}},
		HostConfig: &container.HostConfig{Privileged: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if os.Getenv("BERTH_TEST_KEEP") == "" {
			_, _ = cli.ContainerRemove(context.Background(), name, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		}
	})
	if _, err := cli.ContainerStart(ctx, name, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	ins, err := cli.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, ep := range ins.Container.NetworkSettings.Networks {
		return ep.IPAddress.String()
	}
	t.Fatal("dind has no address")
	return ""
}

type apiClient struct {
	t    *testing.T
	base string
	hc   *http.Client
}

// call returns the status and body; out is filled on 2xx.
func (a *apiClient) call(method, path string, body any, out any) (int, string) {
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
	if out != nil && res.StatusCode < 300 && len(b) > 0 {
		if err := json.Unmarshal(b, out); err != nil {
			a.t.Fatalf("%s %s: %v: %s", method, path, err, b)
		}
	}
	return res.StatusCode, string(b)
}

func (a *apiClient) do(method, path string, body any, out any) {
	a.t.Helper()
	if code, b := a.call(method, path, body, out); code >= 300 {
		a.t.Fatalf("%s %s: %d %s", method, path, code, b)
	}
}

func newRig(t *testing.T) *rig { return newRigOn(t, dindName, httpAddr, grpcPort) }

// newRigOn is newRig with its own dind container and panel ports (tests that run alongside).
func newRigOn(t *testing.T, name, httpAddr, grpcPort string) *rig {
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
	r := &rig{t: t, ctx: ctx, cli: cli, gw: bridge.Network.IPAM.Config[0].Gateway.String(), dataDir: t.TempDir(), name: name, http: httpAddr, grpc: grpcPort}
	r.dindIP = startDind(t, ctx, cli, name)
	r.copyFile(agentBin, "/usr/local/bin/berth-agent", 0o755)
	for i := 0; ; i++ {
		if _, err := r.exec(10*time.Second, nil, "docker", "info"); err == nil {
			break
		}
		if i > 60 {
			t.Fatal("dind docker did not start")
		}
		time.Sleep(time.Second)
	}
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
	r.api = &apiClient{t: t, base: "http://" + r.http, hc: &http.Client{Jar: jar, Timeout: 60 * time.Second}}
	return r
}

func (r *rig) startPanel(bin string) {
	log, _ := os.Create(filepath.Join(r.dataDir, "panel.log"))
	r.panel = exec.Command(bin, "--data-dir", filepath.Join(r.dataDir, "panel"), "--http", r.http,
		"--grpc", r.gw+":"+r.grpc, "--advertise-grpc", r.gw+":"+r.grpc, "--no-acme", "--panel-url", "http://"+r.http)
	r.panel.Stdout, r.panel.Stderr = log, log
	if err := r.panel.Start(); err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() {
		if r.panel.ProcessState == nil {
			_ = r.panel.Process.Signal(syscall.SIGTERM)
			_ = r.panel.Wait()
		}
		if r.t.Failed() {
			b, _ := os.ReadFile(log.Name())
			r.t.Logf("panel log tail:\n%s", tail(string(b), 60))
			if r.agentLog != nil {
				b, _ := os.ReadFile(r.agentLog.Name())
				r.t.Logf("agent log tail:\n%s", tail(string(b), 60))
			}
		}
	})
	for i := 0; ; i++ {
		if res, err := http.Get("http://" + r.http + "/api/v1/setup"); err == nil {
			res.Body.Close()
			return
		}
		if i > 100 {
			r.t.Fatal("panel did not start")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func tail(s string, n int) string {
	l := strings.Split(s, "\n")
	if len(l) > n {
		l = l[len(l)-n:]
	}
	return strings.Join(l, "\n")
}

var fpRE = regexp.MustCompile(`--ca-sha256 ([0-9a-f]{64})`)

func (r *rig) joinAgent() {
	var jt struct{ Token, Command string }
	r.api.do("POST", "/nodes/join-tokens", map[string]bool{"ingress": false}, &jt)
	m := fpRE.FindStringSubmatch(jt.Command)
	if m == nil {
		r.t.Fatalf("join command %q", jt.Command)
	}
	panel := r.gw + ":" + r.grpc
	if out, err := r.exec(time.Minute, []string{"BERTH_JOIN_TOKEN=" + jt.Token}, "berth-agent", "enroll", "--panel", panel,
		"--ca-sha256", m[1], "--data-dir", agentData, "--hostname", "dind"); err != nil {
		r.t.Fatalf("enroll: %v\n%s", err, out)
	}
	ex, err := r.cli.ExecCreate(r.ctx, r.name, client.ExecCreateOptions{AttachStdout: true, AttachStderr: true,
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
		if len(list.Items) == 1 && list.Items[0].Status == "online" {
			r.t.Logf("node online; warnings: %v", list.Items[0].Warnings)
			return
		}
		if i > 120 {
			r.t.Fatalf("node not online: %+v (see %s)", list.Items, r.agentLog.Name())
		}
		time.Sleep(500 * time.Millisecond)
	}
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
		if i > 900 {
			r.t.Fatalf("deployment %s still %s", dep, d.Deployment.Status)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (r *rig) caps(org, project string) capabilities.View {
	var v capabilities.View
	r.api.do("GET", "/orgs/"+org+"/projects/"+project+"/capabilities", nil, &v)
	return v
}

func (r *rig) waitValkey(org, project, want string) capabilities.View {
	r.t.Helper()
	for i := 0; ; i++ {
		v := r.caps(org, project)
		if v.Valkey.Status == want {
			return v
		}
		if v.Valkey.Status == "failed" && want != "failed" {
			r.t.Fatalf("valkey failed: %s", v.Valkey.Error)
		}
		if i > 900 {
			r.t.Fatalf("valkey still %s (want %s)", v.Valkey.Status, want)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (r *rig) container(filters ...string) string {
	argv := []string{"docker", "ps", "-q"}
	for _, f := range filters {
		argv = append(argv, "--filter", f)
	}
	out := strings.TrimSpace(r.must(30*time.Second, argv...))
	if out == "" || strings.Contains(out, "\n") {
		r.t.Fatalf("containers %v: %q", filters, out)
	}
	return out
}

func (r *rig) envOf(ctr, key string) string {
	return strings.TrimSpace(r.must(30*time.Second, "docker", "exec", ctr, "printenv", key))
}

// cli runs valkey-cli in an app container against its BERTH_KV_URL (through the KV proxy).
func (r *rig) vcli(ctr, kvURL string, args ...string) string {
	out, _ := r.exec(30*time.Second, nil, append([]string{"docker", "exec", ctr, "timeout", "10", "valkey-cli", "--no-auth-warning", "-u", kvURL}, args...)...)
	return strings.TrimSpace(out)
}

func (r *rig) pidRSS(pid int) int {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		r.t.Fatal(err)
	}
	m := regexp.MustCompile(`VmRSS:\s+(\d+) kB`).FindStringSubmatch(string(b))
	n, _ := strconv.Atoi(m[1])
	return n
}

// containerRSS is the RSS of the Valkey server process in the container (PID 1 is Docker's init).
func (r *rig) containerRSS(ctr string) int {
	pid := strings.Fields(r.must(10*time.Second, "docker", "exec", ctr, "pidof", "valkey-server"))[0]
	out := r.must(10*time.Second, "docker", "exec", ctr, "cat", "/proc/"+pid+"/status")
	m := regexp.MustCompile(`VmRSS:\s+(\d+) kB`).FindStringSubmatch(out)
	if m == nil {
		r.t.Fatalf("no VmRSS: %s", out)
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

func TestValkeyDind(t *testing.T) {
	r := newRig(t)
	var s struct {
		Org struct{ ID string } `json:"org"`
	}
	r.api.do("POST", "/setup", map[string]string{"email": "owner@example.com", "password": "correct horse battery", "name": "Owner", "org_name": "Alpha"}, &s)
	org := s.Org.ID
	var orgB struct{ ID string }
	r.api.do("POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)
	r.joinAgent()

	pa, prod := r.project(org, "shop")
	db, err := sqlite.Open(filepath.Join(r.dataDir, "panel", "berth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	prev := &core.Environment{ProjectID: pa, Kind: core.EnvPreview, Name: "pr-1", PRNumber: 1, Status: core.EnvActive}
	if err := db.Org(org).CreateEnvironment(r.ctx, prev); err != nil {
		t.Fatal(err)
	}
	app := r.service(org, pa)
	time.Sleep(3 * time.Second)
	panel0 := r.pidRSS(r.panel.Process.Pid)

	// 1. kv on: the project's Valkey is provisioned in production.
	start := time.Now()
	r.api.do("PUT", "/orgs/"+org+"/projects/"+pa+"/capabilities/kv", map[string]any{"enabled": true}, nil)
	v := r.waitValkey(org, pa, "ready")
	t.Logf("valkey ready %v after kv was turned on; node %s, limit %d MB", time.Since(start).Round(100*time.Millisecond), v.Valkey.NodeID, v.Valkey.MemoryLimitMB)
	vk := r.container("label=berth.platform=valkey")
	t.Logf("valkey container: idle RSS %d KiB; %s", r.containerRSS(vk), strings.TrimSpace(r.must(30*time.Second, "docker", "stats", "--no-stream", "--format", "{{.Name}} mem {{.MemUsage}}", vk)))
	var svcs struct{ Items []struct{ ID string } }
	r.api.do("GET", "/orgs/"+org+"/projects/"+pa+"/services", nil, &svcs)
	if len(svcs.Items) != 1 || svcs.Items[0].ID != app {
		t.Fatalf("the Valkey is listed as a service: %+v", svcs)
	}

	// 2. apps in production and the preview get their own users.
	r.waitLive(org, r.deploy(org, app, prod))
	r.waitLive(org, r.deploy(org, app, prev.ID))
	ctrProd, ctrPrev := r.container("label=berth.env="+prod, "label=berth.service="+app), r.container("label=berth.env="+prev.ID, "label=berth.service="+app)
	urlProd, urlPrev := r.envOf(ctrProd, "BERTH_KV_URL"), r.envOf(ctrPrev, "BERTH_KV_URL")
	for _, c := range []struct{ name, url, ctr, env string }{{"production", urlProd, ctrProd, prod}, {"preview", urlPrev, ctrPrev, prev.ID}} {
		u, err := url.Parse(c.url)
		if err != nil || u.Port() != "7301" || u.User.Username() != capabilities.UserName(c.env) {
			t.Fatalf("%s BERTH_KV_URL %q", c.name, c.url)
		}
		if p := r.envOf(c.ctr, "BERTH_KV_PREFIX"); p != "e:"+c.env+":" {
			t.Fatalf("%s prefix %q", c.name, p)
		}
		pw, _ := u.User.Password()
		t.Logf("%s: BERTH_KV_URL=redis://%s:***@%s/0", c.name, u.User.Username(), u.Host)
		_ = pw
	}
	pfxProd, pfxPrev := "e:"+prod+":", "e:"+prev.ID+":"
	if out := r.vcli(ctrProd, urlProd, "SET", pfxProd+"greeting", "hello"); out != "OK" {
		t.Fatalf("production SET: %q", out)
	}
	if out := r.vcli(ctrProd, urlProd, "GET", pfxProd+"greeting"); out != "hello" {
		t.Fatalf("production GET: %q", out)
	}
	t.Log("production writes and reads through BERTH_KV_URL (the KV proxy on its gateway)")

	// 3. the preview: its own keys only, nothing dangerous.
	if out := r.vcli(ctrPrev, urlPrev, "SET", pfxPrev+"x", "1"); out != "OK" {
		t.Fatalf("preview SET own key: %q", out)
	}
	for _, args := range [][]string{
		{"GET", pfxProd + "greeting"}, {"SET", pfxProd + "greeting", "pwned"}, {"DEL", pfxProd + "greeting"},
		{"KEYS", "*"}, {"SCAN", "0"}, {"RANDOMKEY"}, {"DBSIZE"}, {"FLUSHALL"}, {"FLUSHDB"}, {"CONFIG", "GET", "maxmemory"},
		{"INFO"}, {"ACL", "LIST"}, {"ACL", "WHOAMI"}, {"SHUTDOWN"}, {"DEBUG", "SLEEP", "0"}, {"MODULE", "LIST"}, {"MONITOR"},
		{"FUNCTION", "LIST"}, {"SCRIPT", "FLUSH"}, {"CLIENT", "LIST"}, {"PUBSUB", "CHANNELS"}, {"PUBLISH", pfxProd + "c", "x"},
		{"EVAL", "return redis.call('GET', ARGV[1])", "0", pfxProd + "greeting"}, {"SELECT", "1"},
	} {
		out := r.vcli(ctrPrev, urlPrev, args...)
		if !strings.Contains(out, "NOPERM") && !strings.Contains(out, "ERR") {
			t.Fatalf("preview %v: %q", args, out)
		}
	}
	if out := r.vcli(ctrProd, urlProd, "GET", pfxProd+"greeting"); out != "hello" {
		t.Fatalf("production key after the preview tried: %q", out)
	}
	t.Log("the preview cannot read, write or list production's keys, nor run admin/dangerous commands (NOPERM)")
	// another environment's gateway is dropped
	gwProd, _ := url.Parse(urlProd)
	if out, err := r.exec(30*time.Second, nil, "docker", "exec", ctrPrev, "timeout", "5", "valkey-cli", "-h", gwProd.Hostname(), "-p", "7301", "PING"); err == nil && strings.Contains(out, "PONG") {
		t.Fatalf("preview reached production's gateway: %s", out)
	}

	// 4. /v1/kv on the config listener.
	cfgURL, tok := r.envOf(ctrProd, "BERTH_CONFIG_URL"), r.envOf(ctrProd, "BERTH_CONFIG_TOKEN")
	out, _ := r.exec(30*time.Second, nil, "docker", "exec", ctrProd, "wget", "-q", "-O", "-", "--header", "Authorization: Bearer "+tok, cfgURL+"/v1/kv/greeting")
	if strings.TrimSpace(out) != "hello" {
		t.Fatalf("/v1/kv: %q", out)
	}
	tokPrev := r.envOf(ctrPrev, "BERTH_CONFIG_TOKEN")
	cfgPrev := r.envOf(ctrPrev, "BERTH_CONFIG_URL")
	out, _ = r.exec(30*time.Second, nil, "docker", "exec", ctrPrev, "wget", "-q", "-S", "-O", "-", "--header", "Authorization: Bearer "+tokPrev, cfgPrev+"/v1/kv/greeting")
	if !strings.Contains(out, "404") {
		t.Fatalf("preview /v1/kv sees production's key: %q", out)
	}
	t.Log("/v1/kv serves the environment's own keys")

	// 5. the panel's KV API.
	kvBase := "/orgs/" + org + "/projects/" + pa + "/environments/" + prod + "/kv"
	var page capabilities.KVPage
	r.api.do("GET", kvBase, nil, &page)
	if len(page.Items) != 1 || page.Items[0].Key != "greeting" || page.Items[0].Type != "string" {
		t.Fatalf("list %+v", page)
	}
	var val capabilities.KVValue
	r.api.do("GET", kvBase+"/greeting", nil, &val)
	if val.Value != "hello" {
		t.Fatalf("get %+v", val)
	}
	r.api.do("PUT", kvBase+"/"+url.PathEscape("user/1"), map[string]any{"value": "from-panel", "ttl_seconds": 3600}, &val)
	if out := r.vcli(ctrProd, urlProd, "GET", pfxProd+"user/1"); out != "from-panel" {
		t.Fatalf("app reads the panel's write: %q", out)
	}
	if ttl := r.vcli(ctrProd, urlProd, "TTL", pfxProd+"user/1"); ttl == "-1" {
		t.Fatal("no TTL")
	}
	r.api.do("DELETE", kvBase+"/"+url.PathEscape("user/1"), nil, nil)
	if out := r.vcli(ctrProd, urlProd, "EXISTS", pfxProd+"user/1"); out != "0" {
		t.Fatalf("after delete: %q", out)
	}
	var pagePrev capabilities.KVPage
	r.api.do("GET", "/orgs/"+org+"/projects/"+pa+"/environments/"+prev.ID+"/kv", nil, &pagePrev)
	if len(pagePrev.Items) != 1 || pagePrev.Items[0].Key != "x" {
		t.Fatalf("preview list %+v", pagePrev)
	}
	t.Log("panel KV API: list, get, put (with TTL), delete")

	// 6. maxmemory (64 MB, noeviction): writes past it fail.
	fill := `i=0; while [ $i -lt 2000 ]; do o=$(head -c 100000 /dev/zero | tr '\0' x | valkey-cli --no-auth-warning -u "$BERTH_KV_URL" -x SET "${BERTH_KV_PREFIX}big$i" 2>&1); [ "$o" = OK ] || { echo "$i $o"; exit 0; }; i=$((i+1)); done; echo "$i never"`
	out, _ = r.exec(5*time.Minute, nil, "docker", "exec", ctrProd, "sh", "-c", fill)
	if !strings.Contains(out, "OOM") {
		t.Fatalf("writing past maxmemory: %q", out)
	}
	t.Logf("writes stop at the limit: %s", strings.TrimSpace(out))
	if out := r.vcli(ctrProd, urlProd, "GET", pfxProd+"greeting"); out != "hello" {
		t.Fatalf("existing keys evicted: %q", out)
	}
	code, body := r.api.call("PUT", kvBase+"/more", map[string]any{"value": strings.Repeat("y", 500000)}, nil)
	if code != 507 || !strings.Contains(body, "kv_full") {
		t.Fatalf("panel PUT when full: %d %s", code, body)
	}
	t.Logf("valkey RSS when full: %d KiB", r.containerRSS(vk))
	time.Sleep(35 * time.Second) // a reconcile records the usage
	v = r.caps(org, pa)
	t.Logf("capabilities view: used_bytes %d of %d MB; panel RSS %d KiB before kv, %d KiB now", v.Valkey.UsedBytes, v.Valkey.MemoryLimitMB, panel0, r.pidRSS(r.panel.Process.Pid))
	if v.Valkey.UsedBytes < 50<<20 {
		t.Fatalf("used_bytes %d", v.Valkey.UsedBytes)
	}

	// 7. disable: confirm required; then container, volume and users go.
	capPath := "/orgs/" + org + "/projects/" + pa + "/capabilities/kv"
	if code, body := r.api.call("PUT", capPath, map[string]any{"enabled": false}, nil); code != 422 || !strings.Contains(body, "confirm_required") {
		t.Fatalf("disable without confirm: %d %s", code, body)
	}
	vol := strings.TrimSpace(r.must(30*time.Second, "docker", "volume", "ls", "-q", "--filter", "name=berth-"+strings.ToLower(org)))
	if !strings.Contains(vol, "-data") {
		t.Fatalf("no valkey volume: %q", vol)
	}
	r.api.do("PUT", capPath, map[string]any{"enabled": false, "confirm": "shop"}, nil)
	r.waitValkey(org, pa, "none")
	if out := strings.TrimSpace(r.must(30*time.Second, "docker", "ps", "-aq", "--filter", "label=berth.platform=valkey")); out != "" {
		t.Fatalf("valkey container left: %q", out)
	}
	for i := 0; ; i++ {
		vols := strings.TrimSpace(r.must(30*time.Second, "docker", "volume", "ls", "-q", "--filter", "name=berth-"+strings.ToLower(org)))
		if vols == "" {
			break
		}
		if i > 100 {
			t.Fatalf("volume left: %q", vols)
		}
		time.Sleep(300 * time.Millisecond)
	}
	if us, _ := db.Org(org).ValkeyUsers(r.ctx, pa); len(us) != 0 {
		t.Fatalf("users left: %d", len(us))
	}
	if out := r.vcli(ctrProd, urlProd, "PING"); strings.Contains(out, "PONG") {
		t.Fatalf("the app still reaches a Valkey: %q", out)
	}
	t.Log("disable with confirm: container, volume and ACL users removed; the proxy refuses the app")

	// 8. a project delete tears its Valkey down.
	pb, _ := r.project(orgB.ID, "other")
	r.api.do("PUT", "/orgs/"+orgB.ID+"/projects/"+pb+"/capabilities/queues", map[string]any{"enabled": true}, nil)
	r.waitValkey(orgB.ID, pb, "ready")
	r.container("label=berth.platform=valkey")
	r.api.do("DELETE", "/orgs/"+orgB.ID+"/projects/"+pb, nil, nil)
	for i := 0; ; i++ {
		ctrs := strings.TrimSpace(r.must(30*time.Second, "docker", "ps", "-aq", "--filter", "label=berth.platform=valkey"))
		vols := strings.TrimSpace(r.must(30*time.Second, "docker", "volume", "ls", "-q", "--filter", "name=berth-"+strings.ToLower(orgB.ID)))
		if ctrs == "" && vols == "" {
			break
		}
		if i > 100 {
			t.Fatalf("after project delete: containers %q volumes %q", ctrs, vols)
		}
		time.Sleep(300 * time.Millisecond)
	}
	if all, _ := db.System().ProjectValkeys(r.ctx); len(all) != 0 {
		t.Fatalf("valkey rows left: %+v", all)
	}
	t.Log("project delete: its Valkey container, volume and rows are gone")
}
