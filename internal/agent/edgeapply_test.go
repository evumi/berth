package agent

import (
	"context"
	"io"
	"log/slog"
	"net"
	"testing"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/traefik"
	"github.com/evumi/berth/internal/agentpb"
)

// A node with --edge off (or a dead edge) keeps applying route documents for every tenant: the
// edge table is dropped and its hostnames fail closed in Traefik.
func TestEdgeOffStillAppliesRoutes(t *testing.T) {
	d := &dispatcher{routes: &traefik.Writer{Dir: t.TempDir()}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	req := &agentpb.ApplyRoutes{Version: "0000000000000002-a", TraefikYaml: []byte("http: {}\n"),
		Edge: &agentpb.ApplyEdge{Hosts: []*agentpb.EdgeHost{{Host: "web-pr-1.other-org.example.com"}}}}
	if err := d.applyEdge(req); err != nil {
		t.Fatalf("route document refused: %v", err)
	}
}

// An edge that cannot bind its port is reported as not running, leaves Traefik's edge URL
// empty (fail closed), and its port is still never a database's external port.
func TestStartEdgePortBusy(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	routes := &traefik.Writer{Dir: t.TempDir()}
	// The bind is retried in the background (TestEdgeListensOnceLoopbackIsThere); it ends with
	// the test, before the port is released.
	busyCtx, stopBusy := context.WithCancel(context.Background())
	r := startEdge(busyCtx, Config{EdgeAddr: ln.Addr().String(), Logger: log}, "n1", true, routes)
	defer r.close()
	defer stopBusy()
	st := r.status()
	if r.server() != nil || routes.EdgeURL != "" || st.GetRunning() || st.GetError() == "" || int(st.GetPort()) != ln.Addr().(*net.TCPAddr).Port {
		t.Fatalf("busy port: srv=%v url=%q status=%v", r.server(), routes.EdgeURL, st)
	}
	err = docker.ValidateExternalPorts([]*agentpb.ExternalPort{{HostPort: st.GetPort(), ContainerPort: 5432}})
	if err == nil {
		t.Fatal("the edge port was accepted as a database external port")
	}
	// --edge off.
	r = startEdge(context.Background(), Config{Logger: log}, "n1", true, &traefik.Writer{Dir: t.TempDir()})
	if st := r.status(); st == nil || st.GetRunning() || st.GetError() == "" {
		t.Fatalf("off: %v", st)
	}
	// Not an ingress node: nothing to report.
	if r := startEdge(context.Background(), Config{Logger: log}, "n1", false, nil); r.status() != nil {
		t.Fatal("non-ingress node reports an edge")
	}
	// A free port: Traefik is pointed at it.
	ctx := t.Context()
	w := &traefik.Writer{Dir: t.TempDir()}
	free, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := free.Addr().String()
	free.Close()
	r = startEdge(ctx, Config{EdgeAddr: addr, Logger: log, DataDir: t.TempDir()}, "n1", true, w)
	if r.server() == nil || w.EdgeURL != "http://"+addr {
		t.Fatalf("free port: %+v %q", r, w.EdgeURL)
	}
	// The running edge reports its response cache (docs/EDGE-CACHE.md) in the status.
	if st := r.status(); st.GetCache() == nil || !st.GetCache().GetEnabled() {
		t.Fatalf("no cache status: %v", st)
	}
}
