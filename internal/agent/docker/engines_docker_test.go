//go:build docker

package docker

import (
	"bytes"
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/health"
	"github.com/evumi/berth/internal/agentpb"
)

// TestEngineProbes starts each database image on a fresh volume (first boot, so the image runs
// its init step with a temporary server first) and checks that the engine probe reports healthy
// only after the init step is done, while a bare TCP connect to the published port succeeds
// from the start (Docker's port proxy accepts for the container).
func TestEngineProbes(t *testing.T) {
	r, run := newTestRuntime(t)
	ctx := context.Background()
	netName := "berth-test-" + run
	if err := r.EnsureNetwork(ctx, &agentpb.EnsureNetwork{Name: netName}); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		probe, image string
		port         int32
		mount        string
		env          map[string]string
		cmd          []string
		pwEnv        string
		initDone     string // log line printed when the init step is over ("" = no init step)
	}{
		{probe: "postgres", image: "postgres:17.11-alpine", port: 5432, mount: "/var/lib/postgresql/data",
			env:      map[string]string{"POSTGRES_USER": "app", "POSTGRES_PASSWORD": "pw-test-1", "POSTGRES_DB": "app"},
			initDone: "PostgreSQL init process complete"},
		{probe: "mysql", image: "mysql:8.4.13", port: 3306, mount: "/var/lib/mysql",
			env:      map[string]string{"MYSQL_ROOT_PASSWORD": "pw-test-1", "MYSQL_USER": "app", "MYSQL_PASSWORD": "pw-test-2", "MYSQL_DATABASE": "app"},
			initDone: "MySQL init process done"},
		{probe: "mongodb", image: "mongo:8.0.34", port: 27017, mount: "/data/db",
			env:      map[string]string{"MONGO_INITDB_ROOT_USERNAME": "root", "MONGO_INITDB_ROOT_PASSWORD": "pw-test-1"},
			initDone: "MongoDB init process complete"},
		{probe: "redis", image: "redis:7.4.11-alpine", port: 6379, mount: "/data",
			env:   map[string]string{"REDIS_PASSWORD": "pw-test-1"},
			cmd:   []string{"redis-server", "--appendonly", "yes", "--requirepass", "pw-test-1"},
			pwEnv: "REDIS_PASSWORD"},
	}
	for _, tt := range tests {
		t.Run(tt.probe, func(t *testing.T) {
			if _, _, found, _ := (cliImages{r}).inspectImage(ctx, tt.image); !found {
				if err := r.PullImage(ctx, tt.image, nil); err != nil {
					t.Skipf("pull %s: %v", tt.image, err)
				}
			}
			res, err := r.RunContainer(ctx, &agentpb.RunContainer{
				InstanceId: "inst-" + tt.probe + "-" + run, Image: tt.image, Name: "berth-test-" + tt.probe + "-" + run,
				Network: netName, Env: tt.env, Command: tt.cmd, ContainerPort: tt.port, CpuMilli: 1000, MemoryMb: 1024,
				Volumes: []*agentpb.VolumeMount{{Name: "berth-test-" + run + "-" + tt.probe, MountPath: tt.mount}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if tt.initDone != "" {
				// the port proxy accepts at once; that is what a TCP-only check used to see
				if c, err := net.DialTimeout("tcp", res.BackendAddr, time.Second); err == nil {
					c.Close()
				} else {
					t.Logf("tcp connect right after start: %v", err)
				}
				one := (&health.Checker{State: r}).Check(ctx, &agentpb.CheckHealth{
					BackendAddr: res.BackendAddr, Probe: tt.probe, HealthyThreshold: 1, StartTimeoutSeconds: 1, ContainerId: res.ContainerId,
				})
				if one.Healthy && !initDone(ctx, t, r, res.ContainerId, tt.initDone) {
					t.Fatalf("healthy during the init step: %+v", one)
				}
			}
			start := time.Now()
			h := (&health.Checker{State: r}).Check(ctx, &agentpb.CheckHealth{
				BackendAddr: res.BackendAddr, Probe: tt.probe, ProbePasswordEnv: tt.pwEnv,
				IntervalSeconds: 2, TimeoutSeconds: 2, HealthyThreshold: 2, StartTimeoutSeconds: 180, ContainerId: res.ContainerId,
			})
			if !h.Healthy {
				t.Fatalf("not healthy: %+v", h)
			}
			if tt.initDone != "" && !initDone(ctx, t, r, res.ContainerId, tt.initDone) {
				t.Fatalf("healthy before %q was logged", tt.initDone)
			}
			t.Logf("%s healthy after %s (%s)", tt.probe, time.Since(start).Round(time.Millisecond), h.Detail)
			if tt.probe == "mysql" {
				// mysqld blocks a host after max_connect_errors (100) interrupted handshakes;
				// probes must never get the agent's address blocked
				for i := range 110 {
					h := (&health.Checker{}).Check(ctx, &agentpb.CheckHealth{
						BackendAddr: res.BackendAddr, Probe: "mysql", HealthyThreshold: 1, StartTimeoutSeconds: 5,
					})
					if !h.Healthy {
						t.Fatalf("probe %d: %+v", i, h)
					}
				}
			}
			if tt.probe == "redis" {
				// without the password the server answers NOAUTH, which still counts
				h := (&health.Checker{State: r}).Check(ctx, &agentpb.CheckHealth{
					BackendAddr: res.BackendAddr, Probe: "redis", HealthyThreshold: 1, StartTimeoutSeconds: 5,
				})
				if !h.Healthy {
					t.Fatalf("redis without password: %+v", h)
				}
			}
		})
	}
}

// TestTCPProbeBehindPortProxy: nothing listens in the container, yet Docker's port proxy accepts
// on the published port; the TCP probe must not call that healthy.
func TestTCPProbeBehindPortProxy(t *testing.T) {
	r, run := newTestRuntime(t)
	ctx := context.Background()
	netName := "berth-test-" + run
	if err := r.EnsureNetwork(ctx, &agentpb.EnsureNetwork{Name: netName}); err != nil {
		t.Fatal(err)
	}
	res, err := r.RunContainer(ctx, &agentpb.RunContainer{
		InstanceId: "inst-idle-" + run, Image: imgBusybox, Name: "berth-test-idle-" + run,
		Network: netName, Command: []string{"sleep", "60"}, ContainerPort: 80, CpuMilli: 250, MemoryMb: 64,
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.DialTimeout("tcp", res.BackendAddr, time.Second)
	if err != nil {
		t.Skipf("no userland port proxy on this host (connect refused): %v", err)
	}
	c.Close()
	h := (&health.Checker{State: r}).Check(ctx, &agentpb.CheckHealth{
		BackendAddr: res.BackendAddr, HealthyThreshold: 1, StartTimeoutSeconds: 2, ContainerId: res.ContainerId,
	})
	if h.Healthy || !bytes.Contains([]byte(h.Detail), []byte("closed by the backend")) {
		t.Fatalf("got %+v", h)
	}
}

func initDone(ctx context.Context, t *testing.T, r *Runtime, id, marker string) bool {
	t.Helper()
	rc, err := r.cli.ContainerLogs(ctx, id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	b, _ := io.ReadAll(rc)
	return bytes.Contains(b, []byte(marker))
}
