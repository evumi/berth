package docker

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/api/types/mount"

	"github.com/evumi/berth/internal/agentpb"
)

// A database on a custom image from a private registry runs like any database: the image as
// given, its data in the named volume only, no host paths, no privileges, and the pull
// credential nowhere in the container's configuration.
func TestDatabaseCustomImageRunSpec(t *testing.T) {
	const pullSecret = "registry-pull-secret"
	req := &agentpb.RunContainer{
		InstanceId: "ins_db", Name: "berth-pg-ins_db", Image: "ghcr.io/acme/postgis:16-3.5",
		Network: "berth-env1", NetworkAliases: []string{"pg--m0"},
		Env:     map[string]string{"POSTGRES_PASSWORD": "db-password-123", "BERTH_ROLE": "primary"},
		Command: []string{"sh", "-c", "exec docker-entrypoint.sh postgres"}, ContainerPort: 5432, CpuMilli: 1000, MemoryMb: 512,
		Volumes:      []*agentpb.VolumeMount{{Name: "berth-org_a-svc_b-env_c-data", MountPath: "/var/lib/postgresql/data"}},
		RegistryAuth: &agentpb.RegistryAuth{Server: "ghcr.io", Username: "bot", Password: pullSecret},
	}
	if err := validateRun(req); err != nil {
		t.Fatal(err)
	}
	opts := createOptions(req, netip.MustParseAddr("127.0.0.1"), RuntimeGVisor)
	cfg, host := opts.Config, opts.HostConfig
	if cfg.Image != req.Image {
		t.Fatalf("image %q", cfg.Image)
	}
	if host.Privileged || host.Runtime != RuntimeGVisor || !slices.Contains(host.SecurityOpt, "no-new-privileges:true") || len(host.Binds) != 0 {
		t.Fatalf("host config %+v", host)
	}
	if len(host.Mounts) != 1 || host.Mounts[0].Type != mount.TypeVolume || host.Mounts[0].Source != "berth-org_a-svc_b-env_c-data" ||
		host.Mounts[0].Target != "/var/lib/postgresql/data" {
		t.Fatalf("mounts %+v", host.Mounts)
	}
	for _, s := range append(append(slices.Clone(cfg.Env), cfg.Cmd...), cfg.Entrypoint...) {
		if strings.Contains(s, pullSecret) {
			t.Fatal("pull credential in the container configuration")
		}
	}
	for k, v := range cfg.Labels {
		if strings.Contains(k+v, pullSecret) {
			t.Fatal("pull credential in a label")
		}
	}

	// PostgreSQL 18's data directory one level up is still a named volume.
	req.Volumes[0].MountPath = "/var/lib/postgresql"
	if err := validateRun(req); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"/var/lib/docker/volumes/x", "/", "../data"} {
		req.Volumes[0].Name = bad
		if err := validateRun(req); !errors.Is(err, ErrInvalid) {
			t.Fatalf("volume %q accepted: %v", bad, err)
		}
	}
}

func TestVolumeUsageCache(t *testing.T) {
	vol := "berth-org_a-svc_b-env_c-data"
	member := vol + "-m1"
	var mu sync.Mutex
	now := time.Unix(1000, 0)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	var calls atomic.Int32
	release := make(chan struct{})
	measure := func(ctx context.Context) (map[string]int64, error) {
		n := calls.Add(1)
		if n == 2 {
			<-release // the second measurement hangs until released
		}
		if _, ok := ctx.Deadline(); !ok {
			return nil, errors.New("measurement without a deadline")
		}
		return map[string]int64{vol: 42 * int64(n), member: -1, "berth-org_x-svc_y-env_z-data": 7}, nil
	}
	var c volumeUsageCache
	// The first request waits for the first measurement.
	got, at, err := c.get(t.Context(), []string{vol, member, "berth-org_a-svc_b-env_c-gone"}, clock, measure)
	if err != nil || got[vol] != 42 || got[member] != -1 || len(got) != 2 || !at.Equal(time.Unix(1000, 0)) {
		t.Fatalf("got %v %v %v", got, at, err)
	}
	// Fresh: answered from the cache, only the names asked for.
	advance(30 * time.Second)
	if got, _, _ := c.get(t.Context(), []string{vol}, clock, measure); len(got) != 1 || calls.Load() != 1 {
		t.Fatalf("got %v after %d measurements", got, calls.Load())
	}
	// Stale while a slow measurement runs: the old figures come back at once, never blocking.
	advance(volumeUsageTTL)
	for range 3 {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		got, _, err := c.get(ctx, []string{vol}, clock, measure)
		cancel()
		if err != nil || got[vol] != 42 {
			t.Fatalf("stale answer %v %v", got, err)
		}
	}
	for wait := time.Now().Add(5 * time.Second); calls.Load() < 2; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(wait) {
			t.Fatal("no refresh started")
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("%d measurements; want one refresh in flight", calls.Load())
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, _, _ := c.get(t.Context(), []string{vol}, clock, measure)
		if got[vol] == 84 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("refresh never landed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, bad := range [][]string{nil, {"/var/run/docker.sock"}, {"berth-registry-data"}, {vol, "headscale"}, slices.Repeat([]string{vol}, maxVolumeUsageNames+1)} {
		if _, _, err := c.get(t.Context(), bad, time.Now, measure); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%v accepted: %v", bad, err)
		}
	}
	failing := func(context.Context) (map[string]int64, error) { return nil, errors.New("docker down") }
	var fresh volumeUsageCache
	if _, _, err := fresh.get(t.Context(), []string{vol}, time.Now, failing); err == nil {
		t.Fatal("error swallowed")
	}
	// A request that gives up does not wait for Docker.
	hang := make(chan struct{})
	defer close(hang)
	var slow volumeUsageCache
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, _, err := slow.get(ctx, []string{vol}, time.Now, func(context.Context) (map[string]int64, error) { <-hang; return nil, nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waited past the request deadline: %v", err)
	}
}
