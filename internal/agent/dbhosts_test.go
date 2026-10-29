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
