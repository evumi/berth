//go:build docker

package docker

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agentpb"
)

// Run on a Linux Docker daemon with runsc registered by setup-runtime. An available runsc
// with incompatible networking must fail this test rather than be skipped. A cached BusyBox
// compatible image can be selected for nodes without Docker Hub access.
func TestRunscBridgeDNSAndIsolation(t *testing.T) {
	image := os.Getenv("BERTH_TEST_RUNSC_IMAGE")
	if image == "" {
		image = imgBusybox
	}
	r, run := newTestRuntime(t, image)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	var testContainers []string
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		// Only our test containers, with bounded logs and every image/container env
		// value redacted as well as the runtime's usual secret redaction.
		dctx, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		for _, id := range testContainers {
			ins, err := r.cli.ContainerInspect(dctx, id, client.ContainerInspectOptions{})
			if err != nil || ins.Container.State == nil {
				continue
			}
			s := ins.Container.State
			t.Logf("test container %s: state=%s exit=%d restarting=%v restarts=%d oom=%v", id[:12], s.Status, s.ExitCode, s.Restarting, ins.Container.RestartCount, s.OOMKilled)
			var values []string
			for _, kv := range ins.Container.Config.Env {
				if _, value, ok := strings.Cut(kv, "="); ok && value != "" {
					values = append(values, value)
				}
			}
			remaining := 2048
			_ = r.Logs(dctx, &agentpb.StreamLogs{ContainerId: id, Tail: 10, Redact: values}, func(line LogLine) {
				if remaining > 0 {
					n := min(remaining, len(line.Data))
					t.Logf("test container %s: %s", id[:12], line.Data[:n])
					remaining -= n
				}
			})
		}
	})
	caps, err := r.Capabilities(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !caps.Runsc {
		t.Skip("runsc is not installed")
	}
	netA, netB := "berth-test-"+run+"-a", "berth-test-"+run+"-b"
	for _, name := range []string{netA, netB} {
		if err := r.EnsureNetwork(ctx, &agentpb.EnsureNetwork{Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	alias := "dns-target-" + run
	start := func(role, network string, command []string, aliases ...string) *agentpb.RunContainerResult {
		t.Helper()
		res, err := r.RunContainer(ctx, &agentpb.RunContainer{
			InstanceId: "gvisor-" + role + "-" + run, Name: "berth-test-gvisor-" + role + "-" + run,
			Image: image, Command: command, Network: network, NetworkAliases: aliases,
			UseRunsc: true, MemoryMb: 128, CpuMilli: 500,
		})
		if err != nil {
			t.Fatal(err)
		}
		testContainers = append(testContainers, res.ContainerId)
		ins, err := r.cli.ContainerInspect(ctx, res.ContainerId, client.ContainerInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if s := ins.Container.State; s == nil || !s.Running || s.Restarting || ins.Container.RestartCount != 0 {
			t.Fatalf("test %s container did not stay running; verify the image provides httpd, sleep, nslookup and wget", role)
		}
		hc := ins.Container.HostConfig
		if hc.Runtime != RuntimeGVisor || string(hc.NetworkMode) != network || hc.Privileged || len(hc.Binds) != 0 || len(hc.CapAdd) != 0 || !slices.Contains(hc.SecurityOpt, "no-new-privileges:true") {
			t.Fatalf("runsc must keep Docker bridge and container restrictions: %+v", hc)
		}
		// When the test runs on the Docker host, also check the actual sentry namespace.
		// Remote Docker hosts do not expose these /proc entries to the test process.
		if os.Getenv("DOCKER_HOST") == "" || strings.HasPrefix(os.Getenv("DOCKER_HOST"), "unix://") {
			hostNS, hostErr := os.Stat("/proc/self/ns/net")
			containerNS, containerErr := os.Stat(fmt.Sprintf("/proc/%d/ns/net", ins.Container.State.Pid))
			if hostErr == nil && containerErr == nil && os.SameFile(hostNS, containerNS) {
				t.Fatal("runsc is using the host's network namespace")
			}
		}
		return res
	}
	server := start("server", netA, []string{"httpd", "-f", "-p", "8080", "-h", "/etc"}, alias)
	clientA := start("a", netA, []string{"sleep", "120"})
	clientB := start("b", netB, []string{"sleep", "120"})
	ins, err := r.cli.ContainerInspect(ctx, server.ContainerId, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if s := ins.Container.State; s == nil || !s.Running || s.Restarting || ins.Container.RestartCount != 0 {
		t.Fatal("test HTTP server exited before DNS assertions; verify the image provides httpd")
	}
	ip := ins.Container.NetworkSettings.Networks[netA].IPAddress.String()

	exec := func(c *agentpb.RunContainerResult, argv ...string) (string, int) {
		t.Helper()
		inspect, err := r.cli.ContainerInspect(ctx, c.ContainerId, client.ContainerInspectOptions{})
		if err != nil {
			t.Fatal(err)
		}
		p, err := r.Exec(ctx, &agentpb.ExecStart{InstanceId: inspect.Container.Config.Labels[LabelInstance], ContainerId: c.ContainerId, Argv: argv})
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		stop := context.AfterFunc(ctx, func() { _ = p.Close() })
		defer stop()
		out, err := io.ReadAll(p)
		if err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(time.Second); ; {
			code, running, err := p.ExitCode(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !running {
				return string(out), code
			}
			if time.Now().After(deadline) {
				t.Fatal("exec did not exit after closing stdout")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if out, code := exec(server, "wget", "-q", "-T", "3", "-O", "-", "http://127.0.0.1:8080/hostname"); code != 0 || strings.TrimSpace(out) != ins.Container.Config.Hostname {
		t.Fatalf("test HTTP server is not ready on its own loopback: exit=%d output=%s", code, out)
	}
	if out, code := exec(clientA, "cat", "/etc/resolv.conf"); code != 0 || !strings.Contains(out, "127.0.0.11") {
		t.Fatalf("not using Docker embedded DNS: exit=%d output=%s", code, out)
	}
	if out, code := exec(clientA, "nslookup", "-timeout=2", alias, "127.0.0.11"); code != 0 || !strings.Contains(out, ip) {
		t.Fatalf("same-environment DNS failed: exit=%d output=%s", code, out)
	}
	if out, code := exec(clientA, "wget", "-q", "-T", "3", "-O", "-", "http://"+alias+":8080/hostname"); code != 0 || strings.TrimSpace(out) != ins.Container.Config.Hostname {
		t.Fatalf("same-environment HTTP by alias failed: exit=%d output=%s", code, out)
	}
	if out, code := exec(clientB, "nslookup", "-timeout=2", alias, "127.0.0.11"); code == 0 {
		t.Fatalf("another environment resolved the private alias: %s", out)
	}
	if out, code := exec(clientB, "wget", "-q", "-T", "2", "-O", "-", "http://"+ip+":8080/hostname"); code == 0 {
		t.Fatalf("another environment reached the private container IP: %s", out)
	}
}
