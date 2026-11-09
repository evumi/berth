//go:build docker

package upgrade_test

// The real-binaries harness (after internal/panel/capabilities/valkey_docker_test.go):
// berth-panel runs on this host (HTTP on loopback, gRPC on the default bridge's gateway, free
// ports) and berth-agent as root inside a privileged docker:dind container
// (berthtest-upgrade-*, label berth.test=1; test infrastructure only), so the agent's iptables
// rules, dummy interface and DNS listeners exist only in that container's network namespace.
// No agent talks to this host's Docker daemon. Everything the test creates lives inside the
// dind container, which is removed with its volumes at the end (also on failure).

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

const (
	dindImage = "docker:29-dind"
	agentData = "/var/lib/berth/agent"
	// oldRef is main before the agent forwarder (the released behaviour).
	oldRef = "17109e5"
)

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

func goBuild(t *testing.T, src, out string) (panel, agent string) {
	return goBuildVersion(t, src, out, "")
}

// goBuildVersion builds both binaries with main.version set (release versions let the panel
// roll agents out; "" leaves "dev").
func goBuildVersion(t *testing.T, src, out, version string) (panel, agent string) {
	t.Helper()
	for _, b := range []string{"berth-panel", "berth-agent"} {
		args := []string{"build", "-o", filepath.Join(out, b)}
		if version != "" {
			args = append(args, "-ldflags", "-X main.version="+version)
		}
		cmd := exec.Command("go", append(args, "./cmd/"+b)...)
		cmd.Dir = src
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
		if msg, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s in %s: %v\n%s", b, src, err, msg)
		}
	}
	return filepath.Join(out, "berth-panel"), filepath.Join(out, "berth-agent")
}

// newBins builds this checkout (BERTH_TEST_PANEL_BIN / BERTH_TEST_AGENT_BIN override).
func newBins(t *testing.T) (panel, agent string) {
	if p, a := os.Getenv("BERTH_TEST_PANEL_BIN"), os.Getenv("BERTH_TEST_AGENT_BIN"); p != "" && a != "" {
		return p, a
	}
	return goBuild(t, repoRoot(t), t.TempDir())
}

// oldBins builds oldRef from this repository's history (git archive into a temp dir; the
// working tree is not touched). BERTH_TEST_OLD_PANEL_BIN / BERTH_TEST_OLD_AGENT_BIN override.
func oldBins(t *testing.T) (panel, agent string) {
	if p, a := os.Getenv("BERTH_TEST_OLD_PANEL_BIN"), os.Getenv("BERTH_TEST_OLD_AGENT_BIN"); p != "" && a != "" {
		return p, a
	}
	return goBuild(t, archiveRef(t, oldRef), t.TempDir())
}

// archiveRef extracts ref of this repository into a temp dir (git archive; the working tree is
// not touched).
func archiveRef(t *testing.T, ref string) string {
	src := t.TempDir()
	cmd := exec.Command("git", "-C", repoRoot(t), "archive", "--format=tar", ref)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Skipf("git archive %s: %v %s", ref, err, stderr.String())
	}
	tr := tar.NewReader(bytes.NewReader(out))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(src, filepath.Clean("/"+h.Name))
		switch h.Typeflag {
		case tar.TypeDir:
			_ = os.MkdirAll(p, 0o755)
		case tar.TypeReg:
			_ = os.MkdirAll(filepath.Dir(p), 0o755)
			b, _ := io.ReadAll(tr)
			if err := os.WriteFile(p, b, os.FileMode(h.Mode)&0o777|0o600); err != nil {
				t.Fatal(err)
			}
		case tar.TypeSymlink:
			_ = os.MkdirAll(filepath.Dir(p), 0o755)
			_ = os.Symlink(h.Linkname, p)
		}
	}
	return src
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// freePort returns a port nothing listens on at host right now.
func freePort(t *testing.T, host string) string {
	l, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	_, p, _ := net.SplitHostPort(l.Addr().String())
	return p
}

type rig struct {
	t       *testing.T
	ctx     context.Context
	cli     *client.Client
	gw      string // the default bridge's gateway on this host (the panel's gRPC address)
	dindIP  string
	name    string // the dind container
	dataDir string
	http    string
	grpc    string

	panel    *exec.Cmd
	panelLog string
	api      *apiClient

	agentLog string // the current agent's log file on this host
	agentN   int
}

func newRig(t *testing.T, appImages ...string) *rig { return newRigOpts(t, false, appImages...) }

// newRigOpts: panelOnGateway serves the panel's HTTP on the default bridge's gateway instead of
// loopback, so the agent in dind can download from /downloads/ (agent self-updates).
func newRigOpts(t *testing.T, panelOnGateway bool, appImages ...string) *rig {
	ctx, cancel := context.WithTimeout(context.Background(), 70*time.Minute)
	t.Cleanup(cancel)
	cli, err := client.New(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Skip(err)
	}
	if _, err := cli.ImageInspect(ctx, dindImage); err != nil {
		t.Skipf("%s not present: %v", dindImage, err)
	}
	bridge, err := cli.NetworkInspect(ctx, "bridge", client.NetworkInspectOptions{})
	if err != nil || len(bridge.Network.IPAM.Config) == 0 {
		t.Skipf("default bridge: %v", err)
	}
	gw := bridge.Network.IPAM.Config[0].Gateway.String()
	r := &rig{t: t, ctx: ctx, cli: cli, gw: gw, dataDir: t.TempDir(), name: "berthtest-upgrade-" + randHex(4),
		http: "127.0.0.1:" + freePort(t, "127.0.0.1"), grpc: freePort(t, gw)}
	if panelOnGateway {
		r.http = gw + ":" + freePort(t, gw)
	}
	r.startDind()
	for i := 0; ; i++ {
		if _, err := r.exec(10*time.Second, nil, "docker", "info"); err == nil {
			break
		}
		if i > 90 {
			t.Fatal("dind docker did not start")
		}
		time.Sleep(time.Second)
	}
	for _, img := range appImages {
		rc, err := cli.ImageSave(ctx, []string{img})
		if err != nil {
			t.Skipf("save %s: %v", img, err)
		}
		b, _ := io.ReadAll(rc)
		rc.Close()
		tmp := filepath.Join(r.dataDir, "img.tar")
		_ = os.WriteFile(tmp, b, 0o600)
		r.copyFile(tmp, "/root/img.tar", 0o644)
		r.must(3*time.Minute, "docker", "load", "-i", "/root/img.tar")
		_ = os.Remove(tmp)
	}
	jar, _ := cookiejar.New(nil)
	r.api = &apiClient{t: t, base: "http://" + r.http, hc: &http.Client{Jar: jar, Timeout: 60 * time.Second}}
	return r
}

func (r *rig) startDind() {
	t := r.t
	_, err := r.cli.ContainerCreate(r.ctx, client.ContainerCreateOptions{
		Name:       r.name,
		Config:     &container.Config{Image: dindImage, Env: []string{"DOCKER_TLS_CERTDIR="}, Labels: map[string]string{"berth.test": "1"}},
		HostConfig: &container.HostConfig{Privileged: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if os.Getenv("BERTH_TEST_KEEP") == "" {
			_, _ = r.cli.ContainerRemove(context.Background(), r.name, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		}
	})
	if _, err := r.cli.ContainerStart(r.ctx, r.name, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	ins, err := r.cli.ContainerInspect(r.ctx, r.name, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, ep := range ins.Container.NetworkSettings.Networks {
		r.dindIP = ep.IPAddress.String()
		return
	}
	t.Fatal("dind has no address")
}

// exec runs argv inside the dind container.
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

// ---------- panel ----------

func (r *rig) startPanel(bin, tag string) {
	r.panelLog = filepath.Join(r.dataDir, "panel-"+tag+".log")
	log, _ := os.Create(r.panelLog)
	cmd := exec.Command(bin, "--data-dir", filepath.Join(r.dataDir, "panel"), "--http", r.http,
		"--grpc", r.gw+":"+r.grpc, "--advertise-grpc", r.gw+":"+r.grpc, "--no-acme", "--panel-url", "http://"+r.http)
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	r.panel = cmd
	logName := r.panelLog
	r.t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
			_ = cmd.Wait()
		}
		if r.t.Failed() {
			b, _ := os.ReadFile(logName)
			r.t.Logf("panel (%s) log tail:\n%s", tag, tail(string(b), 80))
		}
	})
	for i := 0; ; i++ {
		if res, err := http.Get("http://" + r.http + "/api/v1/setup"); err == nil {
			res.Body.Close()
			return
		}
		if i > 300 {
			r.t.Fatal("panel did not start")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (r *rig) stopPanel() {
	if r.panel == nil || r.panel.ProcessState != nil {
		return
	}
	_ = r.panel.Process.Signal(syscall.SIGTERM)
	done := make(chan struct{})
	go func() { _ = r.panel.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		_ = r.panel.Process.Kill()
		<-done
	}
}

func tail(s string, n int) string {
	l := strings.Split(s, "\n")
	if len(l) > n {
		l = l[len(l)-n:]
	}
	return strings.Join(l, "\n")
}

// ---------- agent ----------

var fpRE = regexp.MustCompile(`--ca-sha256 ([0-9a-f]{64})`)

func (r *rig) enroll() {
	var jt struct{ Token, Command string }
	r.api.do("POST", "/nodes/join-tokens", map[string]bool{"ingress": false}, &jt)
	m := fpRE.FindStringSubmatch(jt.Command)
	if m == nil {
		r.t.Fatalf("join command %q", jt.Command)
	}
	if out, err := r.exec(time.Minute, []string{"BERTH_JOIN_TOKEN=" + jt.Token}, "berth-agent", "enroll", "--panel", r.gw+":"+r.grpc,
		"--ca-sha256", m[1], "--data-dir", agentData, "--hostname", "main"); err != nil {
		r.t.Fatalf("enroll: %v\n%s", err, out)
	}
}

// startAgent runs /usr/local/bin/berth-agent (the binary copied there last) as root in dind.
func (r *rig) startAgent(tag string) {
	r.agentN++
	ex, err := r.cli.ExecCreate(r.ctx, r.name, client.ExecCreateOptions{AttachStdout: true, AttachStderr: true,
		Cmd: []string{"berth-agent", "run", "--panel", r.gw + ":" + r.grpc, "--data-dir", agentData, "--backend-ip", r.dindIP,
			"--traefik-metrics", "off", "--edge", "off"}})
	if err != nil {
		r.t.Fatal(err)
	}
	att, err := r.cli.ExecAttach(r.ctx, ex.ID, client.ExecAttachOptions{})
	if err != nil {
		r.t.Fatal(err)
	}
	r.agentLog = filepath.Join(r.dataDir, fmt.Sprintf("agent-%d-%s.log", r.agentN, tag))
	f, _ := os.Create(r.agentLog)
	go func() { _, _ = stdcopy.StdCopy(f, f, att.Reader); att.Close(); f.Close() }()
	name := r.agentLog
	r.t.Cleanup(func() {
		if r.t.Failed() {
			b, _ := os.ReadFile(name)
			r.t.Logf("agent (%s) log tail:\n%s", tag, tail(string(b), 80))
		}
	})
}

// pids lists the processes in dind whose command line starts with argv0 and has sub as its
// first argument ("berth-agent run", "berth-agent dataplane"), from ps (no pattern matching of
// its own command line).
func (r *rig) pids(sub string) []string {
	out, err := r.exec(10*time.Second, nil, "ps", "-o", "pid,args")
	if err != nil {
		r.t.Fatalf("ps: %v %s", err, out)
	}
	var pids []string
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) >= 3 && (f[1] == "berth-agent" || strings.HasSuffix(f[1], "/berth-agent")) && f[2] == sub {
			pids = append(pids, f[0])
		}
	}
	return pids
}

func (r *rig) agentPID() string {
	r.t.Helper()
	p := r.pids("run")
	if len(p) != 1 {
		r.t.Fatalf("berth-agent run pids %v", p)
	}
	return p[0]
}

// stopAgent sends the signal (default SIGTERM) to the agent inside the dind container (the only
// berth-agent run there is the one this test started) and waits until it is gone. The dataplane
// (berth-agent dataplane) is left alone.
func (r *rig) stopAgent(sig ...string) {
	s := "-TERM"
	if len(sig) > 0 {
		s = sig[0]
	}
	r.must(10*time.Second, "kill", s, r.agentPID())
	for i := 0; ; i++ {
		if len(r.pids("run")) == 0 {
			return
		}
		if i > 120 {
			r.t.Fatal("berth-agent did not stop")
		}
		time.Sleep(500 * time.Millisecond)
	}
}

type nodeView struct {
	ID       string   `json:"id"`
	Status   string   `json:"status"`
	Version  string   `json:"version"`
	Warnings []string `json:"warnings"`
	LastSeen string   `json:"last_seen"`
}

// waitOnline waits until the single node is online and its last_seen is after since.
func (r *rig) waitOnline(since time.Time) nodeView {
	for i := 0; ; i++ {
		var list struct{ Items []nodeView }
		if code, _ := r.api.call("GET", "/nodes", nil, &list); code == 200 && len(list.Items) == 1 && list.Items[0].Status == "online" {
			if ls, err := time.Parse(time.RFC3339Nano, list.Items[0].LastSeen); err != nil || ls.After(since) {
				return list.Items[0]
			}
		}
		if i > 240 {
			r.t.Fatalf("node not online: %+v (see %s)", list.Items, r.agentLog)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// ---------- API ----------

type apiClient struct {
	t    *testing.T
	base string
	hc   *http.Client
}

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
		return 0, err.Error()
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
	if code, b := a.call(method, path, body, out); code >= 300 || code == 0 {
		a.t.Fatalf("%s %s: %d %s", method, path, code, b)
	}
}

// login signs in again (the session survives a panel restart, but a new panel may rotate it).
func (a *apiClient) login(email, password string) {
	a.do("POST", "/auth/login", map[string]string{"email": email, "password": password}, nil)
}

// ---------- containers in dind ----------

type ctr struct {
	ID     string
	Name   string
	Image  string
	Labels map[string]string
}

// containers lists the running containers inside the dind container.
func (r *rig) containers() []ctr {
	out := r.must(30*time.Second, "docker", "ps", "--no-trunc", "--format", "{{.ID}}\t{{.Names}}\t{{.Image}}\t{{.Labels}}")
	var cs []ctr
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.SplitN(l, "\t", 4)
		if len(f) < 3 {
			continue
		}
		c := ctr{ID: f[0][:12], Name: f[1], Image: f[2], Labels: map[string]string{}}
		if len(f) == 4 {
			for _, kv := range strings.Split(f[3], ",") {
				k, v, _ := strings.Cut(kv, "=")
				c.Labels[k] = v
			}
		}
		cs = append(cs, c)
	}
	sort.Slice(cs, func(i, j int) bool { return cs[i].Name < cs[j].Name })
	return cs
}

func (r *rig) haproxies() []ctr {
	var out []ctr
	for _, c := range r.containers() {
		if strings.HasPrefix(c.Image, "haproxy:") || strings.HasPrefix(c.Image, "haproxy@") {
			out = append(out, c)
		}
	}
	return out
}

func describe(cs []ctr) string {
	if len(cs) == 0 {
		return "none"
	}
	var s []string
	for _, c := range cs {
		kind := c.Labels["berth.system"]
		if kind == "" && c.Labels["berth.instance"] != "" {
			kind = "instance " + c.Labels["berth.instance"]
		}
		s = append(s, fmt.Sprintf("%s (%s, %s)", c.Name, c.ID, kind))
	}
	return strings.Join(s, "; ")
}

// one returns the single running container with all labels, waiting up to a minute for a
// replaced one (blue-green drain) to go.
func (r *rig) one(labels map[string]string) ctr {
	r.t.Helper()
	var found []ctr
	for i := 0; i < 120; i++ {
		found = nil
		for _, c := range r.containers() {
			ok := true
			for k, v := range labels {
				ok = ok && c.Labels[k] == v
			}
			if ok {
				found = append(found, c)
			}
		}
		if len(found) == 1 {
			return found[0]
		}
		time.Sleep(500 * time.Millisecond)
	}
	r.t.Fatalf("containers with %v: %s", labels, describe(found))
	return ctr{}
}

type netInfo struct {
	IPAddress string
	Gateway   string
	Aliases   []string
	DNSNames  []string
}

type inspectInfo struct {
	Config struct {
		Labels map[string]string
	}
	HostConfig struct {
		DNS []string `json:"Dns"`
	}
	NetworkSettings struct {
		Networks map[string]netInfo
	}
}

func (r *rig) inspect(id string) inspectInfo {
	r.t.Helper()
	out := r.must(30*time.Second, "docker", "inspect", id)
	var v []inspectInfo
	if err := json.Unmarshal([]byte(out), &v); err != nil || len(v) != 1 {
		r.t.Fatalf("inspect %s: %v %s", id, err, out)
	}
	return v[0]
}

// in runs argv in a container inside dind.
func (r *rig) in(id string, timeout time.Duration, argv ...string) (string, error) {
	out, err := r.exec(timeout+5*time.Second, nil, append([]string{"docker", "exec", id}, argv...)...)
	return strings.TrimSpace(out), err
}

// sh runs a shell script in a container inside dind (test code; nothing here is user input).
func (r *rig) sh(id string, timeout time.Duration, script string) (string, error) {
	return r.in(id, timeout, "sh", "-c", script)
}

func (r *rig) bg(id, script string) {
	r.t.Helper()
	r.must(30*time.Second, "docker", "exec", "-d", id, "sh", "-c", script)
}
