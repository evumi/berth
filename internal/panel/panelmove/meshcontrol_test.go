package panelmove

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/disaster"
)

// Headscale stays on the old machine: what the new panel can do about the mesh depends on
// which of its addresses another machine reaches.
func TestMeshPlan(t *testing.T) {
	for name, tc := range map[string]struct {
		in   MeshControl
		want MeshPlan
	}{
		"no mesh":                        {MeshControl{}, MeshPlan{Kind: MeshNone}},
		"an address every machine uses":  {MeshControl{URL: "https://hs.example.com"}, MeshPlan{MeshUnchanged, "https://hs.example.com"}},
		"a mesh address":                 {MeshControl{URL: "http://100.64.0.1:8085", LoginServer: "https://mesh.example.com"}, MeshPlan{MeshUnchanged, "http://100.64.0.1:8085"}},
		"loopback, public login":         {MeshControl{URL: "http://127.0.0.1:8085", LoginServer: "https://mesh.example.com/"}, MeshPlan{MeshRemote, "https://mesh.example.com"}},
		"localhost, login on the mesh":   {MeshControl{URL: "http://localhost:8085", LoginServer: "http://100.64.0.1:8085"}, MeshPlan{MeshRemote, "http://100.64.0.1:8085"}},
		"loopback only":                  {MeshControl{URL: "http://127.0.0.1:8085"}, MeshPlan{Kind: MeshUnmanaged}},
		"login is loopback too":          {MeshControl{URL: "http://127.0.0.1:8085", LoginServer: "https://127.0.0.1:8443"}, MeshPlan{Kind: MeshUnmanaged}},
		"login in the clear, public":     {MeshControl{URL: "http://127.0.0.1:8085", LoginServer: "http://mesh.example.com"}, MeshPlan{Kind: MeshUnmanaged}},
		"login with a credential":        {MeshControl{URL: "http://127.0.0.1:8085", LoginServer: "https://u:p@mesh.example.com"}, MeshPlan{Kind: MeshUnmanaged}},
		"passed through to loopback":     {MeshControl{URL: "https://127.0.0.1:8443", LoginServer: "https://mesh.example.com", Passthrough: true}, MeshPlan{Kind: MeshStranded}},
		"passed through, named backend":  {MeshControl{URL: "https://hs.internal:8443", Passthrough: true, TLSBackend: "127.0.0.1:8443"}, MeshPlan{Kind: MeshStranded}},
		"passed through to another host": {MeshControl{URL: "https://127.0.0.1:8443", LoginServer: "https://mesh.example.com", Passthrough: true, TLSBackend: "10.0.0.5:8443"}, MeshPlan{MeshRemote, "https://mesh.example.com"}},
		"passed through, remote API":     {MeshControl{URL: "https://10.0.0.5:8443", Passthrough: true}, MeshPlan{MeshUnchanged, "https://10.0.0.5:8443"}},
	} {
		if got := tc.in.Plan(); got != tc.want {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
	}
}

// The target's panel calls Headscale where the nodes log in when the old panel called it on
// loopback; the nodes' login server stays what it was, and nothing changes otherwise.
func TestTargetArgsReachHeadscaleFromTheTarget(t *testing.T) {
	args := func(b *Bundle) []string {
		t.Helper()
		got, err := b.TargetArgs("/d")
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	val := func(a []string, name string) string { v, _ := flagValue(a, name); return v }
	// Flags.
	got := args(&Bundle{DataDir: "/d", Args: []string{"--http", "0.0.0.0:7000", "--headscale-url=http://127.0.0.1:8085", "--headscale-login-server", "https://mesh.example.com"}})
	if val(got, "headscale-url") != "https://mesh.example.com" || val(got, "headscale-login-server") != "https://mesh.example.com" {
		t.Fatalf("%v", got)
	}
	// The environment the flags default to: the flag is added, and wins over the variable.
	b := &Bundle{DataDir: "/d", Args: []string{"--http", "0.0.0.0:7000"},
		Env: map[string]string{"BERTH_HEADSCALE_URL": "http://127.0.0.1:8085", "BERTH_HEADSCALE_LOGIN_SERVER": "https://mesh.example.com", "BERTH_HEADSCALE_API_KEY": "hs-key"}}
	got = args(b)
	if val(got, "headscale-url") != "https://mesh.example.com" || val(got, "headscale-login-server") != "https://mesh.example.com" {
		t.Fatalf("%v", got)
	}
	if strings.Contains(strings.Join(got, " "), "hs-key") {
		t.Fatal("the API key was written into the arguments")
	}
	// The key travels in the sealed configuration, never in the clear.
	sealed, err := sealBundle(b, TokenKey("a-move-token"))
	if err != nil || strings.Contains(string(sealed), "hs-key") {
		t.Fatalf("sealed: %v", err)
	}
	if open, err := OpenBundle(sealed, TokenKey("a-move-token")); err != nil || open.Env["BERTH_HEADSCALE_API_KEY"] != "hs-key" {
		t.Fatalf("%v", err)
	}
	// Left as they are: an address the target reaches already, no mesh, no usable login
	// server, and the stranded setup (a forced switch must not invent an address).
	for name, b := range map[string]*Bundle{
		"reachable": {DataDir: "/d", Args: []string{"--http", "0.0.0.0:7000", "--headscale-url", "http://100.64.0.1:8085", "--headscale-login-server", "https://mesh.example.com"}},
		"no mesh":   {DataDir: "/d", Args: []string{"--http", "0.0.0.0:7000"}},
		"unmanaged": {DataDir: "/d", Args: []string{"--http", "0.0.0.0:7000", "--headscale-url", "http://127.0.0.1:8085"}},
		"stranded": {DataDir: "/d", Args: []string{"--http", "0.0.0.0:7000", "--headscale-url", "https://127.0.0.1:8443", "--headscale-login-server", "https://mesh.example.com"},
			Env: map[string]string{"BERTH_HEADSCALE_PUBLIC_HOST": "mesh.example.com"}},
	} {
		before := val(b.Args, "headscale-url")
		if got := args(b); val(got, "headscale-url") != before {
			t.Errorf("%s: headscale-url became %q", name, val(got, "headscale-url"))
		}
	}
}

// A setup in which the switch would cut the mesh's control plane off is said before a move
// is started and refuses the switch; so does a target that cannot reach Headscale.
func TestSwitchRefusedWhenTheMeshWouldBeCutOff(t *testing.T) {
	ctx := context.Background()
	agent := &statusAgent{json: `{"step":"waiting","running":true}`}
	lists := &memList{}
	stranded := []string{"the mesh's public names are served by this machine's ingress"}
	blockers := stranded
	m := New(Config{DataDir: t.TempDir(), Epoch: 1, Settings: memSettings{}, Endpoints: lists, Backends: lists, Agents: agent,
		Nodes: func(context.Context) ([]core.Node, error) { return nil, nil }, Connected: func(string) bool { return true },
		Probe: func(context.Context, string) string { return "standby" }, MoveBlockers: func(context.Context, *State) []string { return blockers }})
	// Before a move exists: the admin sees it when choosing a node.
	if st, err := m.Status(ctx); err != nil || st.Move != nil || len(st.Blockers) != 1 || st.Blockers[0] != stranded[0] {
		t.Fatalf("%+v %v", st, err)
	}
	s := &State{ID: "pmv_1", TargetNodeID: "nod_hk", TargetNodeName: "hk-1", GRPCEndpoint: "100.64.0.9:7001", HTTPBackend: "http://100.64.0.9:7000", Phase: PhasePrepared, SourceEpoch: 1}
	if err := m.save(ctx, s); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Switch(ctx, false); !errors.Is(err, core.ErrConflict) || !strings.Contains(err.Error(), stranded[0]) {
		t.Fatalf("switch: %v", err)
	}
	if r, _ := disaster.Retired(m.cfg.DataDir); r != nil {
		t.Fatal("the refused switch retired the panel")
	}
	// The target reports that Headscale does not answer from there.
	blockers = nil
	agent.json = `{"step":"waiting","running":true,"mesh":{"url":"https://mesh.example.com","error":"connection refused"}}`
	st, _ := m.Status(ctx)
	if len(st.Blockers) != 1 || !strings.Contains(st.Blockers[0], "https://mesh.example.com") || !strings.Contains(st.Blockers[0], "connection refused") {
		t.Fatalf("%+v", st.Blockers)
	}
	agent.json = `{"step":"waiting","running":true,"mesh":{"url":"https://mesh.example.com"}}`
	if st, _ = m.Status(ctx); len(st.Blockers) != 0 {
		t.Fatalf("%+v", st.Blockers)
	}
	// The new panel does not repeat the old machine's reasons.
	blockers = stranded
	dest := New(Config{DataDir: t.TempDir(), Epoch: 2, Settings: memSettings{}, Endpoints: lists, Backends: lists,
		Nodes: func(context.Context) ([]core.Node, error) { return nil, nil }, Connected: func(string) bool { return false }, MoveBlockers: func(context.Context, *State) []string { return blockers }})
	s.Phase = PhasePromoted
	_ = dest.save(ctx, s)
	if st, _ := dest.Status(ctx); len(st.Blockers) != 0 {
		t.Fatalf("%+v", st.Blockers)
	}
}
