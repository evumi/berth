//go:build docker

package cron_test

// End to end with the real binaries: berth-panel on this host (127.0.0.1:28200, gRPC on the
// default bridge's gateway :28201) and berth-agent as root inside one privileged docker:dind
// container (berthtest-cron-dind; test infrastructure only). No agent ever talks to this host's
// Docker daemon. The app is testdata/cronapp in a scratch image, pushed to a registry inside
// dind.
//
// A command job every minute prints a variable (redacted in its log); an HTTP job is verified
// by the app with BERTH_SIGNING_SECRET; run now; a long job is skipped while running and then
// cancelled (its container goes); a failing predeploy keeps the old version serving and a
// succeeding one goes live with its jobs; deleting the service removes everything.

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
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/panel/cron"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

const (
	dindImage = "docker:29-dind"
	regImage  = "registry:2.8.3"
	appImage  = "localhost:5000/cronapp:1"
	httpAddr  = "127.0.0.1:28200"
	grpcPort  = "28201"
	agentData = "/var/lib/berth/agent"
	secretVal = "cron-dind-secret-value-42"
)

var dindName = fmt.Sprintf("berthtest-cron-dind-%d", time.Now().UnixNano())

type rig struct {
	t        *testing.T
	ctx      context.Context
	cli      *client.Client
	gw       string
	dindIP   string
	dataDir  string
	panel    *exec.Cmd
	panelBin string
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

func goBuild(t *testing.T, out, pkg string) string {
	if dir := os.Getenv("BERTH_TEST_BIN_DIR"); dir != "" {
		bin := filepath.Join(dir, filepath.Base(out))
		if _, err := os.Stat(bin); err != nil {
			t.Fatalf("prebuilt %s: %v", bin, err)
		}
		return bin
	}
	cmd := exec.Command("go", "build", "-o", out, pkg)
	cmd.Dir = repoRoot(t)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", pkg, err, b)
	}
	return out
}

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

func (r *rig) copyTar(dir string, files map[string][]byte, mode int64) {
	r.t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, b := range files {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: mode, Size: int64(len(b)), ModTime: time.Now()}); err != nil {
			r.t.Fatal(err)
		}
		_, _ = tw.Write(b)
	}
	_ = tw.Close()
	if _, err := r.cli.CopyToContainer(r.ctx, dindName, client.CopyToContainerOptions{DestinationPath: dir, Content: &buf}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) copyFile(src, dst string, mode int64) {
	r.t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		r.t.Fatal(err)
	}
	r.copyTar(filepath.Dir(dst), map[string][]byte{filepath.Base(dst): b}, mode)
}

func startDind(t *testing.T, ctx context.Context, cli *client.Client) string {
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
		a.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if out != nil && res.StatusCode < 300 && len(b) > 0 && strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") {
		if err := json.Unmarshal(b, out); err != nil {
			a.t.Fatalf("%s %s: %v: %s", method, path, err, b)
		}
	}
	return res.StatusCode, string(b)
}

func (a *apiClient) do(method, path string, body any, out any) string {
	a.t.Helper()
	code, b := a.call(method, path, body, out)
	if code >= 300 {
		a.t.Fatalf("%s %s: %d %s", method, path, code, b)
	}
	return b
}

func newRig(t *testing.T) *rig {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	t.Cleanup(cancel)
	cli, err := client.New(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Skip(err)
	}
	bin := t.TempDir()
	panelBin := goBuild(t, filepath.Join(bin, "berth-panel"), "./cmd/berth-panel")
	agentBin := goBuild(t, filepath.Join(bin, "berth-agent"), "./cmd/berth-agent")
	appBin := goBuild(t, filepath.Join(bin, "app"), "./internal/panel/cron/testdata/cronapp")
	bridge, err := cli.NetworkInspect(ctx, "bridge", client.NetworkInspectOptions{})
	if err != nil || len(bridge.Network.IPAM.Config) == 0 {
		t.Skipf("default bridge: %v", err)
	}
	r := &rig{t: t, ctx: ctx, cli: cli, gw: bridge.Network.IPAM.Config[0].Gateway.String(), dataDir: t.TempDir()}
	r.dindIP = startDind(t, ctx, cli)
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
	// a registry inside dind, and the app image (scratch + the static binary) pushed to it
	rc, err := cli.ImageSave(ctx, []string{regImage})
	if err != nil {
		t.Skipf("save %s: %v", regImage, err)
	}
	img, _ := io.ReadAll(rc)
	rc.Close()
	r.copyTar("/root", map[string][]byte{"registry.tar": img}, 0o644)
	r.must(2*time.Minute, "docker", "load", "-i", "/root/registry.tar")
	r.must(time.Minute, "docker", "run", "-d", "--name", "reg", "-p", "127.0.0.1:5000:5000", regImage)
	app, _ := os.ReadFile(appBin)
	var rootfs bytes.Buffer
	tw := tar.NewWriter(&rootfs)
	_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "app", Mode: 0o755, Size: int64(len(app)), ModTime: time.Now()})
	_, _ = tw.Write(app)
	_ = tw.Close()
	r.copyTar("/root", map[string][]byte{"rootfs.tar": rootfs.Bytes()}, 0o644)
	r.must(time.Minute, "docker", "import", "--change", `CMD ["/app","serve"]`, "/root/rootfs.tar", appImage)
	for i := 0; ; i++ {
		if _, err := r.exec(time.Minute, nil, "docker", "push", appImage); err == nil {
			break
		}
		if i > 20 {
			t.Fatal("push to the dind registry failed")
		}
		time.Sleep(500 * time.Millisecond)
	}
	r.startPanel(panelBin)
	jar, _ := cookiejar.New(nil)
	r.api = &apiClient{t: t, base: "http://" + httpAddr, hc: &http.Client{Jar: jar, Timeout: 60 * time.Second}}
	return r
}

func (r *rig) startPanel(bin string) {
	r.panelBin = bin
	log, _ := os.OpenFile(filepath.Join(r.dataDir, "panel.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	r.panel = exec.Command(bin, "--data-dir", filepath.Join(r.dataDir, "panel"), "--http", httpAddr,
		"--grpc", r.gw+":"+grpcPort, "--advertise-grpc", r.gw+":"+grpcPort, "--no-acme", "--panel-url", "http://"+httpAddr)
	r.panel.Stdout, r.panel.Stderr = log, log
	if err := r.panel.Start(); err != nil {
		r.t.Fatal(err)
	}
	process := r.panel
	r.t.Cleanup(func() {
		if process.ProcessState == nil {
			_ = process.Process.Signal(syscall.SIGTERM)
			_ = process.Wait()
		}
		log.Close()
		if r.t.Failed() {
			b, _ := os.ReadFile(log.Name())
			r.t.Logf("panel log tail:\n%s", tail(string(b), 80))
			if r.agentLog != nil {
				b, _ := os.ReadFile(r.agentLog.Name())
				r.t.Logf("agent log tail:\n%s", tail(string(b), 80))
			}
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

func (r *rig) crashPanelAndRestart() {
	r.t.Helper()
	if err := r.panel.Process.Kill(); err != nil {
		r.t.Fatal(err)
	}
	_ = r.panel.Wait()
	r.startPanel(r.panelBin)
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
				Status string `json:"status"`
			} `json:"items"`
		}
		r.api.do("GET", "/nodes", nil, &list)
		if len(list.Items) == 1 && list.Items[0].Status == "online" {
			return
		}
		if i > 120 {
			r.t.Fatalf("node not online: %+v (see %s)", list.Items, r.agentLog.Name())
		}
		time.Sleep(500 * time.Millisecond)
	}
}

type depView struct {
	Deployment struct{ ID, Status, Error string } `json:"deployment"`
	Instances  []struct {
		State       string `json:"state"`
		BackendAddr string `json:"backend_addr"`
	} `json:"instances"`
}

func (r *rig) waitDeploy(org, dep string, want string) depView {
	r.t.Helper()
	for i := 0; ; i++ {
		var d depView
		r.api.do("GET", "/orgs/"+org+"/deployments/"+dep, nil, &d)
		switch d.Deployment.Status {
		case want:
			return d
		case "live", "failed", "cancelled":
			r.t.Fatalf("deployment %s: %s %s (want %s)", dep, d.Deployment.Status, d.Deployment.Error, want)
		}
		if i > 900 {
			r.t.Fatalf("deployment %s still %s", dep, d.Deployment.Status)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (r *rig) runs(base, job string) []cron.Run {
	var l struct{ Items []cron.Run }
	r.api.do("GET", base+"/jobs/"+job+"/runs?limit=50", nil, &l)
	return l.Items
}

// waitRun waits for a run of the job that matches.
func (r *rig) waitRun(base, job string, within time.Duration, match func(cron.Run) bool) cron.Run {
	r.t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		for _, run := range r.runs(base, job) {
			if match(run) {
				return run
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	r.t.Fatalf("no matching run of %s within %s: %+v", job, within, r.runs(base, job))
	return cron.Run{}
}

func (r *rig) jobContainers() string {
	return strings.TrimSpace(r.must(30*time.Second, "docker", "ps", "-aq", "--filter", "label=berth.job"))
}

func httpGet(t *testing.T, u string) (int, string) {
	res, err := http.Get(u)
	if err != nil {
		return 0, err.Error()
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func TestCronDind(t *testing.T) {
	r := newRig(t)
	var s struct {
		Org struct{ ID string } `json:"org"`
	}
	r.api.do("POST", "/setup", map[string]string{"email": "owner@example.com", "password": "correct horse battery", "name": "Owner", "org_name": "Alpha"}, &s)
	org := s.Org.ID
	r.joinAgent()

	var p struct {
		Project struct{ ID string } `json:"project"`
		Env     struct{ ID string } `json:"production_environment"`
	}
	r.api.do("POST", "/orgs/"+org+"/projects", map[string]string{"name": "shop"}, &p)
	pa, prod := p.Project.ID, p.Env.ID
	r.api.do("PUT", "/orgs/"+org+"/projects/"+pa+"/capabilities/cron", map[string]any{"enabled": true}, nil)
	var svc struct{ ID string }
	r.api.do("POST", "/orgs/"+org+"/projects/"+pa+"/services", map[string]any{
		"name": "app", "source": map[string]any{"type": "image", "image": appImage}, "command": []string{"/app", "serve"},
		"port": 8080, "health": map[string]any{"path": "/healthz"},
	}, &svc)
	r.api.do("PUT", "/orgs/"+org+"/environments/"+prod+"/variables", map[string]any{"items": []map[string]any{
		{"key": "API_KEY", "value": secretVal, "service_id": svc.ID}}}, nil)
	var d1 struct{ ID string }
	r.api.do("POST", "/orgs/"+org+"/services/"+svc.ID+"/deployments", map[string]string{"environment_id": prod}, &d1)
	live := r.waitDeploy(org, d1.ID, "live")
	backend := live.Instances[0].BackendAddr
	t.Logf("app live at %s", backend)
	base := "/orgs/" + org + "/projects/" + pa + "/cron"
	r.checkRecovery(base, svc.ID, backend, false)
	r.checkRecovery(base, svc.ID, backend, true)

	// 1. HTTP job, run now: the app verifies the signature with its BERTH_SIGNING_SECRET.
	var hj cron.Job
	r.api.do("POST", base+"/jobs", map[string]any{"service_id": svc.ID, "name": "digest", "schedule": "0 0 1 1 *",
		"target": map[string]any{"kind": "http", "path": "/cron"}}, &hj)
	r.api.do("POST", base+"/jobs/"+hj.ID+"/run", nil, nil)
	hr := r.waitRun(base, hj.ID, time.Minute, func(x cron.Run) bool { return x.Status != "queued" && x.Status != "running" })
	if hr.Status != "succeeded" || hr.HTTPStatus == nil || *hr.HTTPStatus != 200 {
		t.Fatalf("http run: %+v", hr)
	}
	_, calls := httpGet(t, "http://"+backend+"/calls")
	var c struct {
		Verified, Rejected int
		Last               struct {
			Job, Source string
			Body        struct {
				Cron          string `json:"cron"`
				ScheduledTime int64  `json:"scheduledTime"`
				Name          string `json:"name"`
			}
		}
	}
	_ = json.Unmarshal([]byte(calls), &c)
	if c.Verified != 1 || c.Rejected != 0 || c.Last.Job != "digest" || c.Last.Source != "cron" || c.Last.Body.Cron != "0 0 1 1 *" || c.Last.Body.ScheduledTime == 0 {
		t.Fatalf("app saw: %s", calls)
	}
	hlog := r.api.do("GET", base+"/runs/"+hr.ID+"/log", nil, nil)
	t.Logf("HTTP job run now: %s; the app verified the signature (%s); log:\n%s", hr.Status, strings.TrimSpace(calls), hlog)

	// 2. command jobs every minute: one prints a variable, one runs long.
	var ej, lj cron.Job
	r.api.do("POST", base+"/jobs", map[string]any{"service_id": svc.ID, "name": "env", "schedule": "* * * * *",
		"target": map[string]any{"kind": "command", "command": []string{"/app", "print-env", "API_KEY"}}}, &ej)
	r.api.do("POST", base+"/jobs", map[string]any{"service_id": svc.ID, "name": "long", "schedule": "* * * * *",
		"target": map[string]any{"kind": "command", "command": []string{"/app", "sleep", "600"}}}, &lj)
	er := r.waitRun(base, ej.ID, 3*time.Minute, func(x cron.Run) bool { return x.Trigger == "schedule" && x.Status == "succeeded" })
	elog := r.api.do("GET", base+"/runs/"+er.ID+"/log", nil, nil)
	if strings.Contains(elog, secretVal) || !strings.Contains(elog, "API_KEY=***") || er.ExitCode == nil || *er.ExitCode != 0 {
		t.Fatalf("env run %+v log:\n%s", er, elog)
	}
	t.Logf("scheduled command run %s at %s (%d ms); log:\n%s", er.Status, er.ScheduledAt.Format(time.TimeOnly), er.DurationMS, elog)
	r.api.do("PATCH", base+"/jobs/"+ej.ID, map[string]any{"enabled": false}, nil)

	lr := r.waitRun(base, lj.ID, 3*time.Minute, func(x cron.Run) bool { return x.Status == "running" })
	if code, body := r.api.call("POST", base+"/jobs/"+lj.ID+"/run", nil, nil); code != 409 {
		t.Fatalf("run now while running: %d %s", code, body)
	}
	if r.jobContainers() == "" {
		t.Fatal("no job container while the long job runs")
	}
	sk := r.waitRun(base, lj.ID, 2*time.Minute, func(x cron.Run) bool { return x.Status == "skipped" })
	t.Logf("long job: run %s running, next slot skipped (%s)", lr.ID, sk.Error)
	r.api.do("POST", base+"/runs/"+lr.ID+"/cancel", nil, nil)
	cr := r.waitRun(base, lj.ID, time.Minute, func(x cron.Run) bool { return x.ID == lr.ID && x.Status == "cancelled" })
	r.api.do("PATCH", base+"/jobs/"+lj.ID, map[string]any{"enabled": false}, nil)
	for i := 0; r.jobContainers() != ""; i++ {
		if i > 60 {
			t.Fatalf("job containers left after cancel: %s", r.jobContainers())
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Logf("cancelled after %d ms (%s); no job container left", cr.DurationMS, cr.Error)

	// 3. predeploy: a failing one keeps the old version; a passing one goes live with its jobs.
	db, err := sqlite.Open(filepath.Join(r.dataDir, "panel", "berth.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Org(org).SetDeploymentJobConfig(r.ctx, d1.ID, []byte(`{"source":"berth.json","crons":[],"predeploy":["/app","exit","3"]}`)); err != nil {
		t.Fatal(err)
	}
	var rb struct{ ID string }
	r.api.do("POST", "/orgs/"+org+"/deployments/"+d1.ID+"/rollback", nil, &rb)
	f := r.waitDeploy(org, rb.ID, "failed")
	if !strings.Contains(f.Deployment.Error, "predeploy command failed with exit code 3") {
		t.Fatalf("predeploy failure: %+v", f.Deployment)
	}
	if code, _ := httpGet(t, "http://"+backend+"/healthz"); code != 200 {
		t.Fatalf("the old version stopped serving: %d", code)
	}
	var still depView
	r.api.do("GET", "/orgs/"+org+"/deployments/"+d1.ID, nil, &still)
	if still.Deployment.Status != "live" || still.Instances[0].State != "healthy" {
		t.Fatalf("old deployment: %+v", still)
	}
	flog := r.api.do("GET", "/orgs/"+org+"/deployments/"+rb.ID+"/build-log", nil, nil)
	t.Logf("failing predeploy: %s; old version still serves; log tail:\n%s", f.Deployment.Error, tail(flog, 8))
	cfg := `{"source":"berth.json","crons":[{"name":"nightly","schedule":"0 3 * * *","kind":"command","command":["/app","print-env","API_KEY"],"timeout_seconds":60}],"predeploy":["/app","print-env","API_KEY"]}`
	if err := db.Org(org).SetDeploymentJobConfig(r.ctx, d1.ID, []byte(cfg)); err != nil {
		t.Fatal(err)
	}
	r.api.do("POST", "/orgs/"+org+"/deployments/"+d1.ID+"/rollback", nil, &rb)
	r.waitDeploy(org, rb.ID, "live")
	plog := r.api.do("GET", "/orgs/"+org+"/deployments/"+rb.ID+"/build-log", nil, nil)
	if !strings.Contains(plog, "[predeploy] API_KEY=***") || strings.Contains(plog, secretVal) {
		t.Fatalf("predeploy log:\n%s", plog)
	}
	var jobs struct{ Items []cron.Job }
	for i := 0; ; i++ {
		r.api.do("GET", base+"/jobs", nil, &jobs)
		found := false
		for _, j := range jobs.Items {
			found = found || j.Name == "nightly" && j.Source == "berth.json"
		}
		if found {
			break
		}
		if i > 50 {
			t.Fatalf("file job not applied: %+v", jobs.Items)
		}
		time.Sleep(200 * time.Millisecond)
	}
	for _, j := range jobs.Items {
		if j.Source != "berth.json" {
			continue
		}
		if code, body := r.api.call("PATCH", base+"/jobs/"+j.ID, map[string]any{"enabled": false}, nil); code != 409 || !strings.Contains(body, "read_only") {
			t.Fatalf("file job edited: %d %s", code, body)
		}
	}
	t.Logf("passing predeploy went live; its berth.json job is listed (read-only)")

	// 4. deleting the service removes its jobs and leaves no job container.
	r.api.do("DELETE", "/orgs/"+org+"/services/"+svc.ID, nil, nil)
	r.api.do("GET", base+"/jobs", nil, &jobs)
	if len(jobs.Items) != 0 || r.jobContainers() != "" {
		t.Fatalf("after delete: jobs %+v containers %q", jobs.Items, r.jobContainers())
	}
	t.Log("service delete: jobs and runs gone, no job container")
}

func (r *rig) checkRecovery(base, service, backend string, cancelAfter bool) {
	r.t.Helper()
	name := "restart-success"
	seconds := "20"
	if cancelAfter {
		name = "restart-cancel"
		seconds = "120"
	}
	var job cron.Job
	r.api.do("POST", base+"/jobs", map[string]any{"service_id": service, "name": name, "schedule": "0 0 1 1 *", "timeout_seconds": 180,
		"target": map[string]any{"kind": "command", "command": []string{"/app", "mark-and-sleep", "http://app:8080/effects?key=" + name, seconds}}}, &job)
	r.api.do("POST", base+"/jobs/"+job.ID+"/run", nil, nil)
	run := r.waitRun(base, job.ID, time.Minute, func(x cron.Run) bool { return x.Status == "running" })
	count := func() int {
		_, body := httpGet(r.t, "http://"+backend+"/effects")
		var effects map[string]int
		_ = json.Unmarshal([]byte(body), &effects)
		return effects[name]
	}
	deadline := time.Now().Add(15 * time.Second)
	for count() != 1 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if n := count(); n != 1 {
		r.t.Fatalf("job did not produce exactly one initial effect: %d", n)
	}
	containerID := strings.TrimSpace(r.must(10*time.Second, "docker", "ps", "-aq", "--filter", "label=berth.job="+run.ID))
	if containerID == "" {
		r.t.Fatal("no original container")
	}
	r.crashPanelAndRestart()
	if current := strings.TrimSpace(r.must(10*time.Second, "docker", "ps", "-aq", "--filter", "label=berth.job="+run.ID)); current != containerID {
		r.t.Fatalf("container changed on panel restart: %s -> %s", containerID, current)
	}
	if cancelAfter {
		r.api.do("POST", base+"/runs/"+run.ID+"/cancel", nil, nil)
	}
	want := "succeeded"
	if cancelAfter {
		want = "cancelled"
	}
	finished := r.waitRun(base, job.ID, 90*time.Second, func(x cron.Run) bool {
		return x.ID == run.ID && x.Status != "queued" && x.Status != "running" && x.Status != "recovering"
	})
	if finished.Status != want {
		r.t.Fatalf("recovered run=%+v want=%s", finished, want)
	}
	if n := count(); n != 1 {
		r.t.Fatalf("external effect repeated: %d", n)
	}
	if runs := r.runs(base, job.ID); len(runs) != 1 {
		r.t.Fatalf("replacement run created: %+v", runs)
	}
	r.t.Logf("panel crash recovered run %s on original container %s: %s; effect count=1", run.ID, containerID, finished.Status)
}
