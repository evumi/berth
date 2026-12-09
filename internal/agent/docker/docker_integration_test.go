//go:build docker

package docker

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agent/health"
	"github.com/evumi/berth/internal/agentpb"
)

const (
	imgWhoami  = "traefik/whoami:latest"
	imgBusybox = "busybox:latest"
)

// Everything this test creates carries berth.test=1 and a per-run label, and cleanup removes only
// objects with that run label. Never prune: other containers on this host belong to the user.
func newTestRuntime(t *testing.T, images ...string) (*Runtime, string) {
	t.Helper()
	ctx := context.Background()
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	run := hex.EncodeToString(b)
	r, err := New(ctx, Options{BackendIP: "127.0.0.1", ExtraLabels: map[string]string{LabelTest: "1", "berth.test.run": run}})
	if err != nil {
		t.Skipf("docker unavailable: %v", err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		f := client.Filters{}.Add("label", "berth.test.run="+run)
		list, _ := r.cli.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: f})
		for _, c := range list.Items {
			_, _ = r.cli.ContainerRemove(ctx, c.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		}
		nets, _ := r.cli.NetworkList(ctx, client.NetworkListOptions{Filters: f})
		for _, n := range nets.Items {
			_, _ = r.cli.NetworkRemove(ctx, n.ID, client.NetworkRemoveOptions{})
		}
		vols, _ := r.cli.VolumeList(ctx, client.VolumeListOptions{Filters: client.Filters{}.Add("name", "berth-test-"+run)})
		for _, v := range vols.Items {
			_, _ = r.cli.VolumeRemove(ctx, v.Name, client.VolumeRemoveOptions{})
		}
		r.Close()
	})
	if len(images) == 0 {
		images = []string{imgWhoami, imgBusybox}
	}
	for _, img := range images {
		if _, _, found, _ := (cliImages{r}).inspectImage(ctx, img); found {
			continue
		}
		if err := r.PullImage(ctx, img, nil); err != nil {
			t.Fatalf("pull %s: %v", img, err)
		}
	}
	return r, run
}

func TestNetworkIdempotent(t *testing.T) {
	r, run := newTestRuntime(t)
	ctx := context.Background()
	name := "berth-test-" + run
	var wg sync.WaitGroup
	errs := make([]error, 3)
	for i := range errs {
		wg.Go(func() {
			errs[i] = r.EnsureNetwork(ctx, &agentpb.EnsureNetwork{Name: name, Labels: map[string]string{"berth.env": "e1"}})
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	n, err := r.cli.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if n.Network.Driver != "bridge" || n.Network.Internal || n.Network.Labels["berth.env"] != "e1" || n.Network.Labels[LabelManaged] != "1" {
		t.Fatalf("network %+v", n.Network)
	}
	if err := r.EnsureNetwork(ctx, &agentpb.EnsureNetwork{Name: "host"}); err == nil {
		t.Fatal("host network accepted")
	}
}

func TestRunHealthStatsStopRemove(t *testing.T) {
	r, run := newTestRuntime(t)
	ctx := context.Background()
	netName := "berth-test-" + run
	if err := r.EnsureNetwork(ctx, &agentpb.EnsureNetwork{Name: netName}); err != nil {
		t.Fatal(err)
	}
	vol := "berth-org_test-svc_test-env_test-berth-test-" + run
	req := &agentpb.RunContainer{
		InstanceId: "inst-" + run, Image: imgWhoami, Name: "berth-test-web-" + run,
		Network: netName, NetworkAliases: []string{"web"},
		Env:           map[string]string{"WHOAMI_NAME": "berth"},
		Labels:        map[string]string{LabelOrg: "org_test", LabelService: "svc_test", "berth.env": "env_test"},
		ContainerPort: 80, CpuMilli: 250, MemoryMb: 64,
		Volumes: []*agentpb.VolumeMount{{Name: vol, MountPath: "/data"}},
	}
	res, err := r.RunContainer(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(res.BackendAddr, "127.0.0.1:") || strings.HasSuffix(res.BackendAddr, ":0") {
		t.Fatalf("backend addr %q", res.BackendAddr)
	}
	// idempotent by instance id, also with a new request after a lost result cache
	again, err := r.RunContainer(ctx, req)
	if err != nil || again.ContainerId != res.ContainerId || again.BackendAddr != res.BackendAddr {
		t.Fatalf("second run %+v %v", again, err)
	}

	ins, err := r.cli.ContainerInspect(ctx, res.ContainerId, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	hc := ins.Container.HostConfig
	// Podman's inspect lists named volumes under Binds too ("<volume>:<path>:..."); a host
	// bind would start with a path.
	for _, b := range hc.Binds {
		if r.engine.EngineKind() != engine.Podman || strings.HasPrefix(b, "/") {
			t.Fatalf("host bind %q", b)
		}
	}
	if hc.Privileged || hc.NanoCPUs != 250_000_000 || hc.Memory != 64<<20 || hc.LogConfig.Type != "json-file" {
		t.Fatalf("host config %+v", hc)
	}
	if _, ok := ins.Container.NetworkSettings.Networks[netName]; !ok {
		t.Fatalf("not attached to %s", netName)
	}

	chk := &health.Checker{State: r}
	h := chk.Check(ctx, &agentpb.CheckHealth{BackendAddr: res.BackendAddr, Path: "/health", IntervalSeconds: 1, HealthyThreshold: 2, StartTimeoutSeconds: 20, ContainerId: res.ContainerId})
	if !h.Healthy {
		t.Fatalf("health %+v", h)
	}
	h = chk.Check(ctx, &agentpb.CheckHealth{BackendAddr: res.BackendAddr, IntervalSeconds: 1, HealthyThreshold: 1, StartTimeoutSeconds: 10})
	if !h.Healthy {
		t.Fatalf("tcp health %+v", h)
	}

	list, err := r.ListManaged(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range list {
		if c.InstanceId == req.InstanceId && c.ContainerId == res.ContainerId && c.State == "running" && c.BackendAddr == res.BackendAddr {
			found = true
		}
	}
	if !found {
		t.Fatalf("not in ListManaged: %+v", list)
	}

	if _, err := r.Stats(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	stats, err := r.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var st *agentpb.ContainerStats
	for _, s := range stats {
		if s.InstanceId == req.InstanceId {
			st = s
		}
	}
	if st == nil || st.MemoryMb < 0 || st.CpuMilli < 0 {
		t.Fatalf("stats %+v", stats)
	}

	if err := r.StopContainer(ctx, &agentpb.StopContainer{ContainerId: res.ContainerId, GraceSeconds: 2}); err != nil {
		t.Fatal(err)
	}
	if err := r.RemoveContainer(ctx, res.ContainerId); err != nil {
		t.Fatal(err)
	}
	if _, err := r.cli.ContainerInspect(ctx, res.ContainerId, client.ContainerInspectOptions{}); !cerrdefs.IsNotFound(err) {
		t.Fatalf("container still there: %v", err)
	}
	// the named volume survives container removal
	if _, err := r.cli.VolumeInspect(ctx, vol, client.VolumeInspectOptions{}); err != nil {
		t.Fatalf("named volume removed: %v", err)
	}
	// idempotent on a missing container
	if err := r.StopContainer(ctx, &agentpb.StopContainer{ContainerId: res.ContainerId}); err != nil {
		t.Fatal(err)
	}
	if err := r.RemoveContainer(ctx, res.ContainerId); err != nil {
		t.Fatal(err)
	}
}

func TestLogsAreRedacted(t *testing.T) {
	r, run := newTestRuntime(t)
	ctx := context.Background()
	secret := "sk_live_" + run + "Zx9/+q"
	req := &agentpb.RunContainer{
		InstanceId: "logs-" + run, Image: imgBusybox, Name: "berth-test-logs-" + run,
		Env: map[string]string{"API_KEY": secret, "PORT": "8080"},
		// echo takes argv directly; no shell involved
		Command: []string{"echo", "plain=" + secret, "b64=" + base64.StdEncoding.EncodeToString([]byte(secret)),
			"q=" + url.QueryEscape(secret), "port=8080", "extra=registry-pass-" + run},
		Redact: []string{"registry-pass-" + run},
	}
	res, err := r.RunContainer(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	waitExit(t, r, res.ContainerId)

	var mu sync.Mutex
	var out bytes.Buffer
	err = r.Logs(ctx, &agentpb.StreamLogs{ContainerId: res.ContainerId, InstanceId: req.InstanceId}, func(l LogLine) {
		mu.Lock()
		out.Write(l.Data)
		mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if strings.Contains(got, run) || strings.Contains(got, "sk_live") {
		t.Fatalf("secret leaked: %q", got)
	}
	if !strings.Contains(got, "plain=***") || !strings.Contains(got, "b64=***") || !strings.Contains(got, "q=***") ||
		!strings.Contains(got, "port=8080") || !strings.Contains(got, "extra=***") {
		t.Fatalf("unexpected output %q", got)
	}
}

func TestFollowLogsStopOnCancel(t *testing.T) {
	r, run := newTestRuntime(t)
	ctx := context.Background()
	res, err := r.RunContainer(ctx, &agentpb.RunContainer{
		InstanceId: "follow-" + run, Image: imgBusybox, Name: "berth-test-follow-" + run,
		Command: []string{"sleep", "60"},
	})
	if err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := r.Logs(cctx, &agentpb.StreamLogs{ContainerId: res.ContainerId, Follow: true}, func(LogLine) {}); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("follow did not stop on cancel")
	}
}

func TestEventsAndFailFast(t *testing.T) {
	r, run := newTestRuntime(t)
	ctx := t.Context()
	evs := make(chan *agentpb.ContainerEvent, 100)
	go func() { _ = r.Events(ctx, func(e *agentpb.ContainerEvent) { evs <- e }) }()
	time.Sleep(200 * time.Millisecond)

	inst := "crash-" + run
	res, err := r.RunContainer(ctx, &agentpb.RunContainer{
		InstanceId: inst, Image: imgBusybox, Name: "berth-test-crash-" + run,
		Command: []string{"false"},
	})
	if err != nil {
		t.Fatal(err)
	}
	chk := &health.Checker{State: r}
	h := chk.Check(ctx, &agentpb.CheckHealth{BackendAddr: "127.0.0.1:1", IntervalSeconds: 1, StartTimeoutSeconds: 60, ContainerId: res.ContainerId})
	if h.Healthy || !strings.Contains(h.Detail, "not running") {
		t.Fatalf("health %+v", h)
	}
	seen := map[string]bool{}
	deadline := time.After(20 * time.Second)
	for !(seen["start"] && seen["die"]) {
		select {
		case e := <-evs:
			if e.InstanceId != inst {
				continue
			}
			seen[e.Action] = true
			if e.Action == "die" && e.ExitCode != 1 {
				t.Fatalf("exit code %d", e.ExitCode)
			}
		case <-deadline:
			t.Fatalf("events seen %v", seen)
		}
	}
}

func TestRefusesUnmanagedAndBadRuntime(t *testing.T) {
	r, run := newTestRuntime(t)
	ctx := context.Background()
	// a container without berth.instance (still labelled for cleanup)
	c, err := r.cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name:   "berth-test-foreign-" + run,
		Config: &container.Config{Image: imgBusybox, Cmd: []string{"sleep", "30"}, Labels: map[string]string{LabelTest: "1", "berth.test.run": run}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.StopContainer(ctx, &agentpb.StopContainer{ContainerId: c.ID}); err == nil {
		t.Fatal("stopped an unmanaged container")
	}
	if err := r.RemoveContainer(ctx, c.ID); err == nil {
		t.Fatal("removed an unmanaged container")
	}
	if err := r.Logs(ctx, &agentpb.StreamLogs{ContainerId: c.ID}, func(LogLine) {}); err == nil {
		t.Fatal("read logs of an unmanaged container")
	}
	// the name is taken by a foreign container
	if _, err := r.RunContainer(ctx, &agentpb.RunContainer{InstanceId: "x-" + run, Image: imgBusybox, Name: "berth-test-foreign-" + run}); err == nil {
		t.Fatal("took over a foreign container's name")
	}

	caps, err := r.Capabilities(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !caps.Runsc {
		_, err := r.RunContainer(ctx, &agentpb.RunContainer{InstanceId: "g-" + run, Image: imgBusybox, Name: "berth-test-g-" + run, UseRunsc: true})
		if err == nil || !strings.Contains(err.Error(), "runsc") {
			t.Fatalf("expected runsc error, got %v", err)
		}
	}
}

// A local berth/ image without the builder's org label (or another org's) is not run, and a
// missing berth/ image is never pulled from Docker Hub.
func TestRunRefusesForeignLocalBuild(t *testing.T) {
	r, run := newTestRuntime(t)
	ctx := context.Background()
	tag := "berth/berth-test-" + run + ":x"
	if _, err := r.cli.ImageTag(ctx, client.ImageTagOptions{Source: imgBusybox, Target: tag}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = r.cli.ImageRemove(context.Background(), tag, client.ImageRemoveOptions{}) })
	_, err := r.RunContainer(ctx, &agentpb.RunContainer{
		InstanceId: "o-" + run, Image: tag, Name: "berth-test-o-" + run, Labels: map[string]string{LabelOrg: "orgB"},
	})
	if err == nil || !strings.Contains(err.Error(), "does not belong") {
		t.Fatalf("ran an unlabelled local build: %v", err)
	}
	_, err = r.RunContainer(ctx, &agentpb.RunContainer{
		InstanceId: "m-" + run, Image: "berth/berth-test-missing-" + run + ":x", Name: "berth-test-m-" + run, Labels: map[string]string{LabelOrg: "orgB"},
	})
	if err == nil || !strings.Contains(err.Error(), "not on this node") {
		t.Fatalf("missing local build: %v", err)
	}
}

// An unlabelled image that is only in the node's store (another org's private pull, here a
// local tag no registry has) does not run for an org that cannot pull it, by name or by id.
func TestRunRefusesCachedImageOrgCannotPull(t *testing.T) {
	r, run := newTestRuntime(t)
	ctx := context.Background()
	tag := "localhost:1/berth-test-private-" + run + ":x"
	if _, err := r.cli.ImageTag(ctx, client.ImageTagOptions{Source: imgBusybox, Target: tag}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = r.cli.ImageRemove(context.Background(), tag, client.ImageRemoveOptions{}) })
	ins, err := r.cli.ImageInspect(ctx, tag)
	if err != nil {
		t.Fatal(err)
	}
	for i, img := range []string{tag, ins.ID, strings.TrimPrefix(ins.ID, "sha256:")[:12]} {
		_, err := r.RunContainer(ctx, &agentpb.RunContainer{
			InstanceId: fmt.Sprintf("p%d-%s", i, run), Image: img, Name: fmt.Sprintf("berth-test-p%d-%s", i, run), Labels: map[string]string{LabelOrg: "orgB"},
		})
		if err == nil {
			t.Fatalf("ran cached image %s for an org that cannot pull it", img)
		}
	}
}

func waitExit(t *testing.T, r *Runtime, id string) {
	t.Helper()
	for range 100 {
		ins, err := r.cli.ContainerInspect(context.Background(), id, client.ContainerInspectOptions{})
		if err == nil && ins.Container.State != nil && !ins.Container.State.Running {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("container did not exit")
}
