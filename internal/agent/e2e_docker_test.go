//go:build docker

package agent

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agentpb"
)

// TestEndToEndDocker drives a real container through the panel protocol: network, run, health,
// logs (redacted), stop, remove.
func TestEndToEndDocker(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	run := hex.EncodeToString(b)
	rt, err := docker.New(ctx, docker.Options{ExtraLabels: map[string]string{docker.LabelTest: "1", "berth.test.run": run}})
	if err != nil {
		t.Skipf("docker unavailable: %v", err)
	}
	t.Cleanup(func() {
		c := context.Background()
		f := client.Filters{}.Add("label", "berth.test.run="+run)
		list, _ := rt.Client().ContainerList(c, client.ContainerListOptions{All: true, Filters: f})
		for _, it := range list.Items {
			_, _ = rt.Client().ContainerRemove(c, it.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		}
		nets, _ := rt.Client().NetworkList(c, client.NetworkListOptions{Filters: f})
		for _, n := range nets.Items {
			_, _ = rt.Client().NetworkRemove(c, n.ID, client.NetworkRemoveOptions{})
		}
		rt.Close()
	})

	ca := newTestCA(t)
	p := &fakePanel{t: t, ca: ca, lifetime: [2]time.Duration{-time.Minute, 30 * 24 * time.Hour},
		hellos: make(chan *agentpb.Hello, 10), sessions: make(chan *panelSession, 10)}
	addr := startPanel(t, p)
	dir := t.TempDir()
	if err := Enroll(ctx, addr, "join-123", fingerprint(ca.cert.Raw), dir, "h1"); err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = Run(ctx, Config{PanelAddr: addr, DataDir: dir, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}, Deps{Runtime: rt})
	}()
	select {
	case <-p.hellos:
	case <-time.After(20 * time.Second):
		t.Fatal("no hello")
	}
	s := <-p.sessions
	send := func(m *agentpb.PanelMessage) *agentpb.CommandResult {
		t.Helper()
		if err := s.stream.Send(m); err != nil {
			t.Fatal(err)
		}
		return s.waitResult(t, m.RequestId)
	}

	netName := "berth-test-" + run
	if r := send(&agentpb.PanelMessage{RequestId: "net", Cmd: &agentpb.PanelMessage_Network{Network: &agentpb.EnsureNetwork{Name: netName}}}); !r.GetOk() {
		t.Fatalf("network %+v", r)
	}
	secret := "tok_" + run + "_secret"
	r := send(&agentpb.PanelMessage{RequestId: "run", Cmd: &agentpb.PanelMessage_Run{Run: &agentpb.RunContainer{
		InstanceId: "e2e-" + run, Image: "traefik/whoami:latest", Name: "berth-test-e2e-" + run,
		Network: netName, NetworkAliases: []string{"web"}, ContainerPort: 80,
		Env:     map[string]string{"TOKEN": secret},
		Command: []string{"--verbose"},
	}}})
	if !r.GetOk() {
		t.Fatalf("run %+v", r)
	}
	cid, backend := r.GetRun().GetContainerId(), r.GetRun().GetBackendAddr()
	if !strings.HasPrefix(backend, "127.0.0.1:") {
		t.Fatalf("backend %q", backend)
	}
	h := send(&agentpb.PanelMessage{RequestId: "health", Cmd: &agentpb.PanelMessage_Health{Health: &agentpb.CheckHealth{
		BackendAddr: backend, Path: "/health", IntervalSeconds: 1, HealthyThreshold: 2, StartTimeoutSeconds: 30, ContainerId: cid,
	}}})
	if !h.GetHealth().GetHealthy() {
		t.Fatalf("health %+v", h)
	}

	// whoami logs request lines in verbose mode: put the secret (and its base64) in a request
	for _, path := range []string{"/x?t=" + secret, "/" + base64.StdEncoding.EncodeToString([]byte(secret))} {
		resp, err := http.Get("http://" + backend + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	if err := s.stream.Send(&agentpb.PanelMessage{RequestId: "logs", Cmd: &agentpb.PanelMessage_Logs{Logs: &agentpb.StreamLogs{ContainerId: cid}}}); err != nil {
		t.Fatal(err)
	}
	var logs strings.Builder
	timeout := time.After(10 * time.Second)
	for done := false; !done; {
		select {
		case m := <-s.in:
			if l := m.GetLog(); l != nil && l.GetStreamId() == "logs" {
				logs.Write(l.GetData())
				if l.GetKind() != agentpb.LogKind_LOG_KIND_CONTAINER {
					t.Fatalf("kind %v", l.GetKind())
				}
			}
			if res := m.GetResult(); res != nil && res.GetRequestId() == "logs" {
				done = true
			}
		case <-timeout:
			t.Fatal("logs did not finish")
		}
	}
	if strings.Contains(logs.String(), run) || strings.Count(logs.String(), "***") < 2 {
		t.Fatalf("logs %q", logs.String())
	}

	if r := send(&agentpb.PanelMessage{RequestId: "stop", Cmd: &agentpb.PanelMessage_Stop{Stop: &agentpb.StopContainer{ContainerId: cid, GraceSeconds: 2}}}); !r.GetOk() {
		t.Fatalf("stop %+v", r)
	}
	if r := send(&agentpb.PanelMessage{RequestId: "rm", Cmd: &agentpb.PanelMessage_Remove{Remove: &agentpb.RemoveContainer{ContainerId: cid}}}); !r.GetOk() {
		t.Fatalf("remove %+v", r)
	}
}
