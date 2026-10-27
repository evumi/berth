//go:build docker

package dbbrowse

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agent/valkey"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// Requires an explicitly supplied, already-cached Redis image. Never pulls or reuses
// application containers/data. The temporary instance has loopback-only access.
func TestDockerRedisBrowseAndExecDeadline(t *testing.T) {
	image := os.Getenv("BERTH_TEST_REDIS_IMAGE")
	if image == "" {
		t.Skip("set BERTH_TEST_REDIS_IMAGE to an already-cached Redis image")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	port := network.MustParsePort("6379/tcp")
	res, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{Config: &container.Config{Image: image, Cmd: []string{"redis-server", "--save", "", "--appendonly", "no", "--requirepass", "browse-fixture"}, Env: []string{"REDIS_PASSWORD=browse-fixture"}, Labels: map[string]string{"berth.org": "test-org", "berth.service": "test-service", "berth.env": "test-env", "berth.instance": "test-instance"}, ExposedPorts: network.PortSet{port: {}}}, HostConfig: &container.HostConfig{Resources: container.Resources{Memory: 64 << 20, NanoCPUs: 100000000}, PortBindings: network.PortMap{port: {{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: ""}}}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, c := context.WithTimeout(context.Background(), 10*time.Second)
		defer c()
		if _, e := cli.ContainerRemove(cleanup, res.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); e != nil {
			t.Error(e)
		}
	}()
	if _, err = cli.ContainerStart(ctx, res.ID, client.ContainerStartOptions{}); err != nil {
		t.Fatal(err)
	}
	ins, err := cli.ContainerInspect(ctx, res.ID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	addr, err := backend(ins.Container, "6379/tcp")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 30; i++ {
		_, err = valkey.Run(ctx, addr, "", "browse-fixture", []*agentpb.ValkeyCommand{{Args: [][]byte{[]byte("SET"), []byte("fixture"), []byte("hello")}}})
		if err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{Docker: cli}
	q := &agentpb.DatabaseBrowse{ContainerId: res.ID, InstanceId: "test-instance", OrgId: "test-org", ServiceId: "test-service", EnvironmentId: "test-env", Kind: "redis"}
	got, err := r.Browse(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	var rows Result
	if err = json.Unmarshal(got.Json, &rows); err != nil || len(rows.Rows) != 1 || rows.Rows[0][0] != "fixture" {
		t.Fatalf("keys %s %v", got.Json, err)
	}
	q.Collection = "fixture"
	got, err = r.Browse(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(got.Json, &rows); err != nil || rows.Rows[0][1] != `"hello"` {
		t.Fatalf("value %s %v", got.Json, err)
	}
	start := time.Now()
	if _, err = r.exec(ctx, res.ID, []string{"sleep", "30"}, nil); err == nil {
		t.Fatal("watchdog did not kill long client")
	}
	if time.Since(start) > 11*time.Second {
		t.Fatal("watchdog exceeded deadline")
	}
	ins, err = cli.ContainerInspect(ctx, res.ID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ins.Container.ExecIDs {
		state, e := cli.ExecInspect(ctx, id, client.ExecInspectOptions{})
		if e != nil || state.Running {
			t.Fatalf("database client still running after timeout: %v", e)
		}
	}
}
