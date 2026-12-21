package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/panelmove"
)

// helperAgent answers PanelMoveHeadscale the way the root helper on the panel's machine does,
// which reads the machine's /etc/hosts.
type helperAgent struct {
	describe panelmove.HeadscaleDescription
	info     panelmove.HeadscaleInfo
}

func (a *helperAgent) Send(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	var v any = a.describe
	if cmd.GetPanelMoveHeadscale().GetOp() == "image" {
		v = a.info
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PanelMoveJson{PanelMoveJson: b}}, nil
}

func localViewMover(t *testing.T, agent *helperAgent, hosts string) *headscaleMover {
	t.Helper()
	dir := t.TempDir()
	hostsFile := filepath.Join(dir, "panel.hosts")
	must(t, os.WriteFile(hostsFile, []byte(hosts), 0o644))
	dataDir := filepath.Join(dir, "data")
	must(t, os.MkdirAll(filepath.Dir(panelmove.HeadscaleFile(dataDir, "info")), 0o700))
	return &headscaleMover{
		container: "berth-headscale", dataDir: dataDir, hostsFile: hostsFile,
		nodes:     func(context.Context) ([]core.Node, error) { return []core.Node{{ID: "nod_ctl", Name: "ctl"}}, nil },
		isControl: func(core.Node) bool { return true },
		connected: func(string) bool { return true },
		agents:    agent,
		sha:       func() (string, error) { return strings.Repeat("a", 64), nil },
	}
}

// The panel's unit binds a hosts file of its own over /etc/hosts (systemd BindReadOnlyPaths):
// the helper sees no loopback entry for the name the panel calls Headscale by, the panel does.
// The move must still carry the name, or the destination's panel cannot reach Headscale.
func TestMoveCarriesTheLoopbackNamesThePanelItselfSees(t *testing.T) {
	ctx := context.Background()
	agent := &helperAgent{
		describe: panelmove.HeadscaleDescription{Container: "berth-headscale", Found: true, Running: true},
		info:     panelmove.HeadscaleInfo{Container: "berth-headscale", Spec: panelmove.HeadscaleSpec{ImageID: "sha256:hs"}, ImageSHA256: strings.Repeat("b", 64)},
	}
	h := localViewMover(t, agent, "127.0.0.1 localhost\n127.0.0.1 mesh.example.com\n")

	d, err := h.Describe(ctx)
	if err != nil || !slices.Contains(d.LoopbackHosts, "mesh.example.com") {
		t.Fatalf("Describe = %+v, %v: the panel's own loopback name is missing", d, err)
	}
	info, err := h.Image(ctx, core.Node{ID: "nod_dst"})
	if err != nil || !slices.Contains(info.LoopbackHosts, "mesh.example.com") {
		t.Fatalf("Image = %+v, %v", info, err)
	}
	// What the destination reads (the sealed configuration takes the info file).
	if got := panelmove.ReadHeadscaleInfo(h.dataDir); got == nil || !slices.Equal(got.LoopbackHosts, []string{"mesh.example.com"}) || got.Spec.ImageID != "sha256:hs" {
		t.Fatalf("recorded info: %+v", got)
	}
}

// Names the helper already found are kept, in order, and nothing is rewritten for nothing new.
func TestMoveKeepsTheHelpersLoopbackNames(t *testing.T) {
	agent := &helperAgent{info: panelmove.HeadscaleInfo{Container: "berth-headscale", Spec: panelmove.HeadscaleSpec{ImageID: "sha256:hs"},
		LoopbackHosts: []string{"mesh.example.com"}}}
	h := localViewMover(t, agent, "127.0.0.1 mesh.example.com\n")
	info, err := h.Image(context.Background(), core.Node{ID: "nod_dst"})
	if err != nil || !slices.Equal(info.LoopbackHosts, []string{"mesh.example.com"}) {
		t.Fatalf("Image = %+v, %v", info, err)
	}
	if _, err := os.Stat(panelmove.HeadscaleFile(h.dataDir, "info")); !os.IsNotExist(err) {
		t.Fatalf("the info file was rewritten although nothing was added: %v", err)
	}
}

// A forward from the ingress's backend address to the port the container publishes lives
// outside the container (a socket unit) and does not move: the move says so before the switch.
func TestMeshMoveWarnsAboutAForwardThatStaysBehind(t *testing.T) {
	desc := func(hostPort string) *panelmove.HeadscaleDescription {
		return &panelmove.HeadscaleDescription{Container: "berth-headscale", Found: true, Running: true, Spec: &panelmove.HeadscaleSpec{
			ImageID: "sha256:hs",
			Ports:   []panelmove.HeadscalePort{{HostIP: "127.0.0.1", HostPort: hostPort, Container: "8085/tcp"}, {HostPort: "3478", Container: "3478/udp"}}}}
	}
	mc := panelmove.MeshControl{URL: "https://mesh.example.com:8085", Passthrough: true, TLSBackend: "127.0.0.1:8085"}

	forwarded := meshMove{mc: mc, desc: desc("18085")}
	note := forwarded.tlsBackendNote()
	if !strings.Contains(note, "127.0.0.1:8085") || !strings.Contains(note, "127.0.0.1:18085") || !strings.Contains(note, "does not move") {
		t.Fatalf("note = %q", note)
	}
	if direct := (meshMove{mc: mc, desc: desc("8085")}); direct.tlsBackendNote() != "" {
		t.Fatalf("warned although the container publishes the backend: %q", direct.tlsBackendNote())
	}
	noPassthrough := mc
	noPassthrough.Passthrough = false
	if m := (meshMove{mc: noPassthrough, desc: desc("18085")}); m.tlsBackendNote() != "" {
		t.Fatalf("warned without a passthrough: %q", m.tlsBackendNote())
	}
}
