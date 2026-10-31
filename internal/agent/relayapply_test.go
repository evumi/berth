package agent

import (
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/evumi/berth/internal/agent/docker"
	"github.com/evumi/berth/internal/agent/panelrelay"
	"github.com/evumi/berth/internal/agent/traefik"
	"github.com/evumi/berth/internal/agentpb"
)

func TestRelayRouteApplyPersistsBeforeWritingAndIgnoresStale(t *testing.T) {
	dir := t.TempDir()
	r := panelrelay.New(panelrelay.Config{StateFile: filepath.Join(dir, "panel-relay.json")})
	w := &traefik.Writer{Dir: filepath.Join(dir, "dynamic"), StateFile: filepath.Join(dir, "routes-state.json"), PanelRelayURL: "http://127.0.0.1:18091"}
	d := &dispatcher{routes: w, relay: r, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	apply := func(version, origin string) *agentpb.CommandResult {
		return d.execute(context.Background(), "routes", &agentpb.PanelMessage{Cmd: &agentpb.PanelMessage_Routes{Routes: &agentpb.ApplyRoutes{
			Version: version, TraefikYaml: []byte("http: {}"), PanelRelay: &agentpb.PanelRelay{Backends: []string{origin}},
		}}})
	}
	if res := apply("0000000000000002-a", "http://127.0.0.1:7000"); !res.Ok {
		t.Fatal(res)
	}
	if _, err := os.Stat(filepath.Join(dir, "panel-relay.json")); err != nil {
		t.Fatal(err)
	}
	if res := apply("0000000000000001-a", "http://127.0.0.1:7001"); !res.Ok {
		t.Fatal(res)
	}
	if s := r.Status(); len(s) != 1 || s[0].Origin != "http://127.0.0.1:7000" {
		t.Fatalf("stale changed relay: %+v", s)
	}
	if res := apply("", "http://127.0.0.1:7002"); res.Ok {
		t.Fatal("unversioned relay accepted")
	}
	if s := r.Status(); s[0].Origin != "http://127.0.0.1:7000" {
		t.Fatal("unversioned request changed relay")
	}
	if res := apply("0000000000000003-a", "http://127.0.0.1:7002/bad"); res.Ok {
		t.Fatal("invalid relay accepted")
	}
	if !w.Stale("0000000000000001-a") || w.Stale("0000000000000002-a") {
		t.Fatal("invalid relay advanced route version")
	}
}

func TestRelayStartupRestoresAndReservesPort(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := Config{DataDir: t.TempDir(), Logger: log}
	cfg.defaults()
	if cfg.PanelRelayAddr != "127.0.0.1:18091" {
		t.Fatal(cfg.PanelRelayAddr)
	}
	off := Config{PanelRelayAddr: "off"}
	off.defaults()
	if off.PanelRelayAddr != "" {
		t.Fatal("off not respected")
	}
	if r := startRelay(context.Background(), cfg, false, nil); r.available() {
		t.Fatal("worker runs relay")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.PanelRelayAddr = ln.Addr().String()
	port := ln.Addr().(*net.TCPAddr).Port
	busy := startRelay(context.Background(), cfg, true, &traefik.Writer{})
	if busy.available() {
		t.Fatal("busy relay reported available")
	}
	ln.Close()
	persist := panelrelay.New(panelrelay.Config{StateFile: filepath.Join(cfg.DataDir, "panel-relay.json")})
	if err := persist.Apply(&agentpb.PanelRelay{Backends: []string{"http://127.0.0.1:7000"}}); err != nil {
		t.Fatal(err)
	}
	w := &traefik.Writer{}
	r := startRelay(context.Background(), cfg, true, w)
	defer r.close()
	if !r.available() || w.PanelRelayURL != "http://"+cfg.PanelRelayAddr || len(r.srv.Status()) != 1 {
		t.Fatalf("relay=%+v URL=%s", r, w.PanelRelayURL)
	}
	if err := docker.ValidateExternalPorts([]*agentpb.ExternalPort{{HostPort: int32(port), ContainerPort: 5432}}); err == nil {
		t.Fatal("relay port accepted for database")
	}
}
