package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

type gatewayConfig struct {
	fakeConfig
	gws map[string]string
}

func (g *gatewayConfig) Gateway(network string) string { return g.gws[network] }

// Shared preview database names map to the container's own bridge gateway; a bad name is
// dropped, and with no gateway on the network no name resolves at all (never another address).
func TestWithDatabaseHosts(t *testing.T) {
	ctx := context.Background()
	d := &dispatcher{}
	req := &agentpb.RunContainer{Network: "berth-env_pr1", DatabaseHosts: []string{"svc-pg.env-resources-prj1.berth.internal", "evil.example.com"}}
	if got := d.withDatabaseHosts(ctx, req); got != req {
		t.Fatal("no config server: request changed")
	}
	d.config = &gatewayConfig{gws: map[string]string{"berth-env_pr1": "172.20.0.1"}}
	got := d.withDatabaseHosts(ctx, req)
	if strings.Join(got.GetDatabaseHosts(), ",") != "svc-pg.env-resources-prj1.berth.internal:172.20.0.1" {
		t.Fatalf("hosts %v", got.GetDatabaseHosts())
	}
	if len(req.GetDatabaseHosts()) != 2 || strings.Contains(req.GetDatabaseHosts()[0], ":") {
		t.Fatal("the caller's request was modified")
	}
	other := &agentpb.RunContainer{Network: "berth-env_prod", DatabaseHosts: req.GetDatabaseHosts()}
	if got := d.withDatabaseHosts(ctx, other); len(got.GetDatabaseHosts()) != 0 {
		t.Fatalf("no gateway: %v", got.GetDatabaseHosts())
	}
}

// BERTH_S3_INTERNAL_ENDPOINT's name resolves to the container's own gateway, only when the
// panel injected it, and never to another address when the network has no gateway.
func TestWithS3Host(t *testing.T) {
	ctx := context.Background()
	d := &dispatcher{config: &gatewayConfig{gws: map[string]string{"berth-env_pr1": "172.20.0.1"}}}
	run := func(env map[string]string, network string) []string {
		req := &agentpb.RunContainer{Network: network, Env: env}
		return d.withDatabaseHosts(ctx, d.withS3Host(req)).GetDatabaseHosts()
	}
	if got := run(map[string]string{"BERTH_S3_INTERNAL_ENDPOINT": "http://s3.berth.invalid:7305"}, "berth-env_pr1"); strings.Join(got, ",") != "s3.berth.invalid:172.20.0.1" {
		t.Fatalf("hosts %v", got)
	}
	if got := run(nil, "berth-env_pr1"); len(got) != 0 {
		t.Fatalf("no variable, no host: %v", got)
	}
	if got := run(map[string]string{"BERTH_S3_INTERNAL_ENDPOINT": "http://evil.example.com:7305"}, "berth-env_pr1"); len(got) != 0 {
		t.Fatalf("another name: %v", got)
	}
	if got := run(map[string]string{"BERTH_S3_INTERNAL_ENDPOINT": "http://s3.berth.invalid:7305"}, "berth-env_other"); len(got) != 0 {
		t.Fatalf("no gateway on the network: %v", got)
	}
	req := &agentpb.RunContainer{Env: map[string]string{"BERTH_S3_INTERNAL_ENDPOINT": "http://s3.berth.invalid:7305"}}
	d.withS3Host(req)
	if len(req.GetDatabaseHosts()) != 0 {
		t.Fatal("the caller's request was modified")
	}
}
