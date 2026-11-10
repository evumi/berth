package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/disaster"
	"github.com/evumi/berth/internal/panel/panelmove"
	"github.com/evumi/berth/internal/panel/store/sqlite"
)

// fakeBackends is the ingress relays' origin list.
type fakeBackends struct {
	mu   sync.Mutex
	list []string
}

func (f *fakeBackends) PanelBackends(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.list), nil
}

func (f *fakeBackends) SetPanelBackends(_ context.Context, origins []string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.list = slices.Clone(origins)
	return origins, nil
}

// serveHTTP runs h on addr ("127.0.0.1:0" picks a port) until the test or stop ends it.
func serveHTTP(t *testing.T, addr string, h http.Handler) (string, func()) {
	t.Helper()
	var ln net.Listener
	var err error
	for i := 0; i < 50; i++ { // the port was just released by the panel this one replaces
		if ln, err = net.Listen("tcp", addr); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: h}
	go func() { _ = hs.Serve(ln) }()
	var once sync.Once
	stop := func() { once.Do(func() { _ = hs.Close() }) }
	t.Cleanup(stop)
	return ln.Addr().String(), stop
}

// liveNode is an agent that stays connected: it answers every command, saves the endpoint
// lists it is pushed and keeps the newest panel epoch, as berth-agent does.
type liveNode struct {
	*testNode
	mu        sync.Mutex
	endpoints []string
	stop      context.CancelFunc
	done      chan struct{}
	err       error
}

func (p *testPanel) live(n *liveNode) {
	p.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	tc := &tls.Config{RootCAs: p.srv.CA().Pool(), Certificates: []tls.Certificate{n.cert}, ServerName: "127.0.0.1"}
	st, err := agentpb.NewAgentServiceClient(p.client(tc)).Connect(ctx)
	if err != nil {
		cancel()
		p.t.Fatal(err)
	}
	n.mu.Lock()
	hello := &agentpb.Hello{NodeId: n.id, Version: "test", BackendIp: "100.64.0.9", PanelEndpointsSupported: true, PanelEpochSupported: true,
		PanelEndpoints: slices.Clone(n.endpoints), PanelEpoch: n.seen}
	n.mu.Unlock()
	if err := st.Send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Hello{Hello: hello}}); err != nil {
		cancel()
		p.t.Fatal(err)
	}
	n.stop, n.done, n.err = cancel, make(chan struct{}), nil
	go func() {
		defer close(n.done)
		for {
			m, err := st.Recv()
			if err != nil {
				n.mu.Lock()
				n.err = err
				n.mu.Unlock()
				return
			}
			n.mu.Lock()
			if ack := m.GetHelloAck(); ack != nil && ack.GetPanelEpoch().GetEpoch() > n.seen.GetEpoch() {
				n.seen = ack.GetPanelEpoch()
			}
			if e := m.GetPanelEndpoints(); e != nil {
				n.endpoints = slices.Clone(e.GetAddrs())
			}
			n.mu.Unlock()
			if m.GetRequestId() != "" && m.GetHelloAck() == nil {
				_ = st.Send(&agentpb.AgentMessage{Msg: &agentpb.AgentMessage_Result{Result: &agentpb.CommandResult{RequestId: m.GetRequestId(), Ok: true}}})
			}
		}
	}()
}

func (p *testPanel) mover(backends *fakeBackends, db *sqlite.DB) *panelmove.Manager {
	return panelmove.New(panelmove.Config{
		DataDir: p.dir, Version: "test", Epoch: p.epoch, Settings: db.System(), Nodes: db.System().ListNodes,
		Connected: p.srv.Registry().Connected, IsControlNode: func(n core.Node) bool { return n.BackendIP == "127.0.0.1" },
		Endpoints: p.srv, Backends: backends, GRPCPort: 7001, HTTPPort: 7000,
		// The state names the target's mesh address; this test's standby listens on loopback.
		Probe: func(ctx context.Context, _ string) string {
			port, _ := standbyPort.Load().(string)
			if port == "" {
				return "unreachable"
			}
			resp, err := http_get(ctx, "http://127.0.0.1:"+port+healthzPath)
			if err != nil {
				return "unreachable"
			}
			return strings.TrimSpace(resp)
		},
	})
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// The move as the node page drives it: prepare, the target restores a standby, switch, the
// target restores the final snapshot and runs. What was written after the preparatory snapshot
// arrives, the old panel never serves again, and the nodes follow the new one.
func TestPanelMoveFlow(t *testing.T) {
	ctx := context.Background()
	standbyPort.Store("")
	oldDir := filepath.Join(t.TempDir(), "old")
	if err := mkdir(oldDir); err != nil {
		t.Fatal(err)
	}
	old := startTestPanel(t, oldDir)
	oldDB, err := sqlite.Open(filepath.Join(oldDir, "berth.db"))
	if err != nil {
		t.Fatal(err)
	}
	backends := &fakeBackends{}
	oldHTTP, stopOldHTTP := serveHTTP(t, "127.0.0.1:0", &healthz{move: panelmove.Handler(oldDir, nil), next: http.NotFoundHandler()})
	mgr := old.mover(backends, oldDB)

	// Two nodes: the one the panel moves to, and another that must follow it.
	target, other := &liveNode{testNode: old.enroll()}, &liveNode{testNode: old.enroll()}
	old.live(target)
	old.live(other)
	waitUntil(t, "nodes connected", func() bool {
		return old.srv.Registry().Connected(target.id) && old.srv.Registry().Connected(other.id)
	})

	// No move: nothing is served, whatever the bearer.
	if code := getStatus(t, "http://"+oldHTTP+panelmove.PathPrefix+"prep", "anything"); code != 404 {
		t.Fatalf("snapshot path without a move: %d", code)
	}
	if _, _, err := mgr.Start(ctx, "nod_missing", "usr"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unknown node: %v", err)
	}

	st, token, err := mgr.Start(ctx, target.id, "usr_admin")
	if err != nil {
		t.Fatal(err)
	}
	if st.Phase != panelmove.PhasePrepared || st.GRPCEndpoint != "100.64.0.9:7001" || st.HTTPBackend != "http://100.64.0.9:7000" || st.SourceEpoch != 1 || len(token) < 32 {
		t.Fatalf("%+v", st)
	}
	if _, _, err := mgr.Start(ctx, other.id, "usr_admin"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("a second move: %v", err)
	}
	if b, _ := backends.PanelBackends(ctx); !slices.Equal(b, []string{st.HTTPBackend}) {
		t.Fatalf("relay backends %v", b)
	}
	// The token is nowhere on the old panel: only hashes of what it derives.
	raw, _ := oldDB.System().SystemSetting(ctx, panelmove.SettingKey)
	side, _ := os.ReadFile(filepath.Join(oldDir, "panel-move.json"))
	if bytes.Contains(raw, []byte(token)) || bytes.Contains(side, []byte(token)) || bytes.Contains(raw, []byte(panelmove.TokenBearer(token))) {
		t.Fatal("the move token or its bearer is stored")
	}

	// Not ready to switch: the standby is not there yet.
	waitUntil(t, "nodes saved the new address", func() bool {
		s, _ := mgr.Status(ctx)
		return len(s.Nodes) == 2 && s.Nodes[0].KnowsNewPanel && s.Nodes[1].KnowsNewPanel
	})
	status, _ := mgr.Status(ctx)
	if status.Role != "source" || status.Standby == "standby" || len(status.Blockers) != 1 || !strings.Contains(status.Blockers[0], "standby") {
		t.Fatalf("%+v", status)
	}
	if _, err := mgr.Switch(ctx, false); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("switch without a standby: %v", err)
	}
	if r, _ := disaster.Retired(oldDir); r != nil {
		t.Fatal("a refused switch retired the panel")
	}

	// The target: wrong token, then the preparatory snapshot and a standby on it.
	tokenFile := filepath.Join(t.TempDir(), "token")
	must(t, os.WriteFile(tokenFile, []byte(strings.Repeat("x", 43)), 0o600))
	prepDir := filepath.Join(t.TempDir(), "panel-prep")
	var out bytes.Buffer
	if err := moveInCommand([]string{"--from", "http://" + oldHTTP, "--token-file", tokenFile, "--output", prepDir, "--stage", "prep"}, &out); err == nil || !strings.Contains(err.Error(), "wrong token") {
		t.Fatalf("wrong token: %v", err)
	}
	must(t, os.WriteFile(tokenFile, []byte(token+"\n"), 0o600))
	must(t, moveInCommand([]string{"--from", "http://" + oldHTTP, "--token-file", tokenFile, "--output", prepDir, "--stage", "prep"}, &out))
	must(t, disaster.Validate(ctx, prepDir))
	// It may run a standby and nothing else: started as the panel by mistake, it would take
	// the nodes with the preparation's data.
	if !disaster.StandbyOnly(prepDir) {
		t.Fatal("the preparatory restore can be started as the panel")
	}
	// The final snapshot is not offered before the switch.
	if code := getStatus(t, "http://"+oldHTTP+panelmove.PathPrefix+"final", panelmove.TokenBearer(token)); code != 409 {
		t.Fatalf("final snapshot before the switch: %d", code)
	}
	standbyAddr, stopStandby := serveHTTP(t, "127.0.0.1:0", &healthz{standby: true})
	_, sp, _ := net.SplitHostPort(standbyAddr)
	standbyPort.Store(sp)

	// Written after the preparatory snapshot: it must reach the new panel.
	must(t, oldDB.System().PutSystemSetting(ctx, "written_after_prep", []byte(`"kept"`)))
	status, _ = mgr.Status(ctx)
	if status.Standby != "standby" || len(status.Blockers) != 0 {
		t.Fatalf("ready to switch: %+v", status)
	}

	// The target waits for the final snapshot while the admin switches.
	finalDir := filepath.Join(t.TempDir(), "panel")
	fetched := make(chan error, 1)
	go func() {
		var out bytes.Buffer
		fetched <- moveInCommand([]string{"--from", "http://" + oldHTTP, "--token-file", tokenFile, "--output", finalDir, "--stage", "final", "--wait", "30s"}, &out)
	}()
	switched, err := mgr.Switch(ctx, false)
	if err != nil || switched.Phase != panelmove.PhaseSwitching {
		t.Fatalf("%+v %v", switched, err)
	}
	// The old panel sees its retirement and stops; systemd starts it again, retired.
	<-old.stopped
	must(t, oldDB.Close())
	stopOldHTTP()
	if r, _ := disaster.Retired(oldDir); r == nil || !strings.Contains(r.Reason, "moved to node") {
		t.Fatalf("retirement %+v", r)
	}
	// What runRetired does: serve the snapshot paths only, and take the final snapshot.
	serveHTTP(t, oldHTTP, &healthz{retired: true, move: panelmove.Handler(oldDir, nil)})
	retiredDone := make(chan error, 1)
	go func() {
		moved, err := panelmove.FinalizeRetired(ctx, oldDir, "test")
		if err == nil && !moved {
			err = errors.New("the retired panel does not know it was moved")
		}
		retiredDone <- err
	}()
	must(t, <-retiredDone)
	select {
	case err := <-fetched:
		must(t, err)
	case <-time.After(60 * time.Second):
		t.Fatal("the target never got the final snapshot")
	}
	// The retired panel answers nothing else.
	if body, _ := http_get(ctx, "http://"+oldHTTP+healthzPath); strings.TrimSpace(body) != "retired" {
		t.Fatalf("retired panel readiness %q", body)
	}

	// The target stops its standby and runs the restored final data.
	stopStandby()
	if disaster.StandbyOnly(finalDir) {
		t.Fatal("the final restore is marked standby-only")
	}
	next := startTestPanel(t, finalDir)
	newDB, err := sqlite.Open(filepath.Join(finalDir, "berth.db"))
	must(t, err)
	defer newDB.Close()
	if next.epoch != 2 {
		t.Fatalf("new panel epoch %d", next.epoch)
	}
	if v, err := newDB.System().SystemSetting(ctx, "written_after_prep"); err != nil || string(v) != `"kept"` {
		t.Fatalf("a write after the preparatory snapshot was lost: %q %v", v, err)
	}
	newMgr := next.mover(backends, newDB)
	if moved, err := newMgr.Promote(ctx); err != nil || !moved {
		t.Fatalf("promote: %v %v", moved, err)
	}
	status, _ = newMgr.Status(ctx)
	if status.Role != "destination" || status.Move.Phase != panelmove.PhasePromoted || status.Move.PromotedAt.IsZero() || len(status.Blockers) != 0 {
		t.Fatalf("%+v", status)
	}
	// The destination never cancels or switches the move it came from.
	if err := newMgr.Cancel(ctx); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("cancel on the destination: %v", err)
	}
	if _, err := newMgr.Switch(ctx, true); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("switch on the destination: %v", err)
	}

	// Both nodes reconnect with what they kept and follow the new panel.
	for _, n := range []*liveNode{target, other} {
		<-n.done // the old panel's stream ended with it
		next.live(n)
	}
	waitUntil(t, "nodes on the new panel", func() bool {
		target.mu.Lock()
		other.mu.Lock()
		defer target.mu.Unlock()
		defer other.mu.Unlock()
		return target.seen.GetEpoch() == 2 && other.seen.GetEpoch() == 2
	})
	must(t, newMgr.Complete(ctx))
	if s, _ := newMgr.Status(ctx); s.Move != nil {
		t.Fatal("the completed move is still there")
	}
}

// A prepared move that is cancelled leaves the lists as they were and serves nothing.
func TestPanelMoveCancel(t *testing.T) {
	ctx := context.Background()
	oldDir := filepath.Join(t.TempDir(), "old")
	must(t, mkdir(oldDir))
	old := startTestPanel(t, oldDir)
	db, err := sqlite.Open(filepath.Join(oldDir, "berth.db"))
	must(t, err)
	defer db.Close()
	backends := &fakeBackends{list: []string{"http://100.64.0.3:7000"}}
	httpAddr, _ := serveHTTP(t, "127.0.0.1:0", &healthz{move: panelmove.Handler(oldDir, nil), next: http.NotFoundHandler()})
	standbyPort.Store("1")
	mgr := old.mover(backends, db)
	target := &liveNode{testNode: old.enroll()}
	old.live(target)
	waitUntil(t, "node connected", func() bool { return old.srv.Registry().Connected(target.id) })
	_, err = old.srv.SetAgentEndpoints(ctx, []string{"panel.example.com:7001"})
	must(t, err)

	_, token, err := mgr.Start(ctx, target.id, "usr")
	must(t, err)
	if code := getStatus(t, "http://"+httpAddr+panelmove.PathPrefix+"prep", panelmove.TokenBearer(token)); code != 200 {
		t.Fatalf("prep snapshot: %d", code)
	}
	must(t, mgr.Cancel(ctx))
	if eps, _ := old.srv.AgentEndpoints(ctx); !slices.Equal(eps, []string{"panel.example.com:7001"}) {
		t.Fatalf("endpoints after cancel %v", eps)
	}
	if b, _ := backends.PanelBackends(ctx); !slices.Equal(b, []string{"http://100.64.0.3:7000"}) {
		t.Fatalf("backends after cancel %v", b)
	}
	if code := getStatus(t, "http://"+httpAddr+panelmove.PathPrefix+"prep", panelmove.TokenBearer(token)); code != 404 {
		t.Fatalf("snapshot after cancel: %d", code)
	}
	for _, f := range []string{"panel-move.key", "panel-move.json", "panel-move"} {
		if _, err := os.Stat(filepath.Join(oldDir, f)); !os.IsNotExist(err) {
			t.Fatalf("%s left behind", f)
		}
	}
	if s, _ := mgr.Status(ctx); s.Move != nil {
		t.Fatal("move still stored")
	}
	// The panel itself is not a destination for its own move.
	if _, _, err := mgr.Start(ctx, target.id, "usr"); err != nil {
		t.Fatalf("a new move after a cancel: %v", err)
	}
}

func TestMoveSourceURL(t *testing.T) {
	for raw, ok := range map[string]bool{
		"https://panel.example.com":      true,
		"https://panel.example.com/":     true,
		"http://100.64.0.1:7000":         true,
		"http://10.0.0.5:7000":           true,
		"http://127.0.0.1:7000":          true,
		"http://panel.example.com":       false, // a name could resolve anywhere
		"http://203.0.113.9:7000":        false,
		"https://panel.example.com/api":  false,
		"https://user@panel.example.com": false,
		"ftp://10.0.0.5":                 false,
		"":                               false,
	} {
		if _, err := moveSource(raw); (err == nil) != ok {
			t.Errorf("%q: %v", raw, err)
		}
	}
}

// standbyPort is where this test's standby listens (the state names the target's mesh address).
var standbyPort atomicValue

type atomicValue struct {
	mu sync.Mutex
	v  any
}

func (a *atomicValue) Store(v any) { a.mu.Lock(); a.v = v; a.mu.Unlock() }
func (a *atomicValue) Load() any   { a.mu.Lock(); defer a.mu.Unlock(); return a.v }

func http_get(ctx context.Context, url string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b := make([]byte, 64)
	n, _ := resp.Body.Read(b)
	return string(b[:n]), nil
}

func getStatus(t *testing.T, url, bearer string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
