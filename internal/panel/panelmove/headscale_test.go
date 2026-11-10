package panelmove

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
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
)

// Headscale's directories travel as one sealed archive: what is written on the target is what
// was on the old machine, under the same paths, and nothing outside them.
func TestHeadscaleArchiveRoundTrip(t *testing.T) {
	src := t.TempDir()
	conf, data, single := filepath.Join(src, "etc", "headscale"), filepath.Join(src, "var", "headscale"), filepath.Join(src, "etc", "derp.yaml")
	for path, body := range map[string]string{
		filepath.Join(conf, "config.yaml"):             "server_url: https://mesh.example.com\n",
		filepath.Join(conf, "tls.key"):                 "tls-private-key",
		filepath.Join(data, "db.sqlite"):               strings.Repeat("database", 4096),
		filepath.Join(data, "db.sqlite-wal"):           "",
		filepath.Join(data, "noise_private.key"):       "noise-private-key",
		filepath.Join(data, "sub", "derp_private.key"): "derp-private-key",
		single: "regions: {}\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(data, "noise_private.key"), 0o600); err != nil {
		t.Fatal(err)
	}
	roots := []string{conf, data, single}
	if size, err := HeadscaleDataSize(roots); err != nil || size < 8*4096 {
		t.Fatalf("size %d %v", size, err)
	}
	key := TokenKey("a-move-token")
	sealed, err := SealHeadscale(roots, key)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"noise-private-key", "tls-private-key", "derp-private-key"} {
		if bytes.Contains(sealed, []byte(secret)) {
			t.Fatalf("the sealed archive holds %q in the clear", secret)
		}
	}
	if _, err := OpenHeadscale(sealed, TokenKey("another-token")); err == nil {
		t.Fatal("opened with another move's key")
	}
	if _, err := OpenHeadscale(sealed[:8], key); err == nil {
		t.Fatal("opened a truncated archive")
	}
	plain, err := OpenHeadscale(sealed, key)
	if err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	if err := ExtractHeadscale(bytes.NewReader(plain), dst, roots, false); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"etc/headscale/config.yaml", "var/headscale/db.sqlite", "var/headscale/db.sqlite-wal", "var/headscale/sub/derp_private.key", "etc/derp.yaml"} {
		want, _ := os.ReadFile(filepath.Join(src, rel))
		got, err := os.ReadFile(filepath.Join(dst, src, rel))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s on the target: %v", rel, err)
		}
	}
	if st, err := os.Stat(filepath.Join(dst, data, "noise_private.key")); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("the noise key's mode: %v %v", st, err)
	}
	if st, err := os.Stat(filepath.Join(dst, data)); err != nil || st.Mode().Perm() != 0o750 {
		t.Fatalf("the data directory's mode: %v %v", st, err)
	}
	// An entry outside the directories the move names is refused, wherever it points.
	if err := ExtractHeadscale(bytes.NewReader(plain), t.TempDir(), []string{conf}, false); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("an archive with entries outside the roots: %v", err)
	}
	var evil bytes.Buffer
	tw := tar.NewWriter(&evil)
	_ = tw.WriteHeader(&tar.Header{Name: strings.TrimPrefix(conf, "/") + "/../../escape", Mode: 0o600, Size: 1, Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte("x"))
	_ = tw.Close()
	if err := ExtractHeadscale(&evil, t.TempDir(), roots, false); err == nil {
		t.Fatal("an entry with .. was written")
	}
	// A symbolic link could lead out of the directories: it is not carried, and said so
	// before anything is stopped.
	if err := os.Symlink("/etc/passwd", filepath.Join(conf, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := HeadscaleDataSize(roots); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("size with a symlink: %v", err)
	}
	if _, err := SealHeadscale(roots, key); err == nil {
		t.Fatal("sealed a directory with a symlink")
	}
}

// fakeMover records what a move asks of the Headscale next to the old panel.
type fakeMover struct {
	desc                *HeadscaleDescription
	descErr             error
	targetErr           error
	imageErr            error
	stopErr, startErr   error
	calls               []string
	dataDir             string
	retiredAtStop       bool
	retiredAtStopLooked bool
	// stopCtxErr is the error of the context Stop was called with; onStop runs inside Stop.
	stopCtxErr error
	onStop     func()
}

func (f *fakeMover) Describe(context.Context) (*HeadscaleDescription, error) {
	return f.desc, f.descErr
}
func (f *fakeMover) CheckTarget(context.Context, core.Node) error { return f.targetErr }
func (f *fakeMover) Image(context.Context, core.Node) (*HeadscaleInfo, error) {
	f.calls = append(f.calls, "image")
	if f.imageErr != nil {
		return nil, f.imageErr
	}
	return &HeadscaleInfo{Container: f.desc.Container, Spec: *f.desc.Spec}, nil
}
func (f *fakeMover) Stop(ctx context.Context) error {
	f.calls = append(f.calls, "stop")
	if f.onStop != nil {
		f.onStop()
	}
	// After onStop: a test's onStop is what makes the request go away while the stop runs.
	f.stopCtxErr = ctx.Err()
	r, _ := disaster.Retired(f.dataDir)
	f.retiredAtStop, f.retiredAtStopLooked = r != nil, true
	if f.stopErr == nil && f.desc != nil {
		f.desc.Running = false
	}
	if f.desc != nil && !f.desc.Running {
		f.desc.StoppedByMove = true // the stop cleared its restart policy
	}
	return f.stopErr
}
func (f *fakeMover) Start(context.Context) error {
	f.calls = append(f.calls, "start")
	if f.startErr == nil && f.desc != nil {
		f.desc.Running, f.desc.StoppedByMove = true, false
	}
	return f.startErr
}

func movableHeadscale() *HeadscaleDescription {
	return &HeadscaleDescription{Container: "berth-headscale", Found: true, Running: true,
		Spec: &HeadscaleSpec{Image: "headscale/headscale:0.29.6", ImageID: "sha256:abc", Mounts: []HeadscaleMount{{Source: "/etc/berth/headscale", Target: "/etc/headscale", ReadOnly: true}}}}
}

// The switch of a move that takes Headscale along stops it before this panel retires, so its
// data is copied after its last write and the target never starts a copy while the old one
// still serves. Whatever fails before the retirement starts it again, and so does giving the
// move up afterwards.
func TestSwitchStopsHeadscaleBeforeThePanelRetires(t *testing.T) {
	ctx := context.Background()
	agent := &statusAgent{json: `{"step":"waiting","running":true}`}
	lists := &memList{list: []string{"100.64.0.9:7001"}}
	mover := &fakeMover{desc: movableHeadscale()}
	m := New(Config{DataDir: t.TempDir(), Epoch: 1, Settings: memSettings{}, Endpoints: lists, Backends: &memList{}, Agents: agent, Headscale: mover,
		Nodes: func(context.Context) ([]core.Node, error) { return nil, nil }, Connected: func(string) bool { return true },
		Probe: func(context.Context, string) string { return "standby" }, RecoverEvery: -1})
	mover.dataDir = m.cfg.DataDir
	s := &State{ID: "pmv_1", TargetNodeID: "nod_hk", TargetNodeName: "hk-1", GRPCEndpoint: "100.64.0.9:7001", HTTPBackend: "http://100.64.0.9:7000", Phase: PhasePrepared, SourceEpoch: 1,
		Headscale: "berth-headscale"}
	if err := m.save(ctx, s); err != nil {
		t.Fatal(err)
	}

	// The target must have Headscale's image loaded, and nothing in its way, before the
	// switch is allowed: the switch stops Headscale here.
	if st, _ := m.Status(ctx); len(st.Blockers) != 1 || !strings.Contains(st.Blockers[0], "has not prepared Headscale") {
		t.Fatalf("blockers without the target's word on Headscale: %v", st.Blockers)
	}
	agent.json = `{"step":"waiting","running":true,"headscale":{"state":"image"}}`
	if st, _ := m.Status(ctx); len(st.Blockers) != 1 || !strings.Contains(st.Blockers[0], "still loading") {
		t.Fatalf("blockers while the image loads: %v", st.Blockers)
	}
	agent.json = `{"step":"waiting","running":true,"headscale":{"state":"failed","error":"a container named berth-headscale already exists"}}`
	if st, _ := m.Status(ctx); len(st.Blockers) != 1 || !strings.Contains(st.Blockers[0], "already exists") {
		t.Fatalf("blockers when the target cannot run it: %v", st.Blockers)
	}
	if _, err := m.Switch(ctx, false); !errors.Is(err, core.ErrConflict) || len(mover.calls) != 0 {
		t.Fatalf("switch while the target cannot run Headscale: %v %v", err, mover.calls)
	}
	agent.json = `{"step":"waiting","running":true,"headscale":{"state":"ready"}}`
	if st, _ := m.Status(ctx); len(st.Blockers) != 0 || st.Headscale == nil || st.Headscale.State != "ready" {
		t.Fatalf("ready: %+v %v", st.Headscale, st.Blockers)
	}

	// A destination (or this machine) that is on the mesh only through Headscale's DERP relay
	// would lose the other at the switch, before it has the final snapshot.
	relayed := []core.Node{{ID: "nod_hk", Name: "hk-1", MeshRelayed: true, OfflineState: core.NodeOfflineDone}}
	m.cfg.Nodes = func(context.Context) ([]core.Node, error) { return relayed, nil }
	if st, _ := m.Status(ctx); len(st.Blockers) != 1 || !strings.Contains(st.Blockers[0], "DERP relay") || !strings.Contains(st.Blockers[0], "hk-1") {
		t.Fatalf("blockers with a relayed destination: %v", st.Blockers)
	}
	m.cfg.Nodes = func(context.Context) ([]core.Node, error) { return nil, nil }

	// Headscale cannot be stopped (or its data not copied): this panel keeps running, the
	// move is prepared again, and Headscale was started again.
	mover.stopErr = errors.New("docker: permission denied")
	if _, err := m.Switch(ctx, false); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("switch when Headscale cannot be stopped: %v", err)
	}
	if r, _ := disaster.Retired(m.cfg.DataDir); r != nil {
		t.Fatal("the panel retired although Headscale could not be moved")
	}
	if cur, _ := m.load(ctx); cur.Phase != PhasePrepared || cur.HeadscaleStopped || !slices.Equal(mover.calls, []string{"stop", "start"}) {
		t.Fatalf("after the failed switch: %+v %v", cur, mover.calls)
	}

	// It cannot be started again either: the state keeps saying it is stopped, and a cancel
	// starts it before anything else is undone; while it cannot, the move stays.
	// (Docker stopped the container, then its data could not be sealed.)
	mover.startErr = errors.New("docker is not running")
	mover.onStop = func() { mover.desc.Running = false }
	if _, err := m.Switch(ctx, false); err == nil || !strings.Contains(err.Error(), "could not be started on this machine again") {
		t.Fatalf("switch: %v", err)
	}
	if cur, _ := m.load(ctx); cur.Phase != PhasePrepared || !cur.HeadscaleStopped {
		t.Fatalf("state after a rollback that could not start Headscale: %+v", cur)
	}
	if err := m.Cancel(ctx); err == nil || !strings.Contains(err.Error(), "docker is not running") {
		t.Fatalf("cancel while Headscale cannot be started: %v", err)
	}
	if cur, _ := m.load(ctx); cur == nil || !slices.Contains(lists.list, "100.64.0.9:7001") {
		t.Fatal("a cancel that could not start Headscale gave the move up")
	}
	// The agent is back: the panel starts it (in the background; asked here by hand).
	mover.startErr, mover.stopErr, mover.onStop = nil, nil, nil
	if pending, err := m.RecoverSwitch(ctx); pending || err != nil || !mover.desc.Running {
		t.Fatalf("recover after the rollback that could not start Headscale: %v %v", pending, err)
	}

	// The switch: Headscale stops while this panel is not yet retired, then the panel retires.
	mover.calls = nil
	if _, err := m.Switch(ctx, false); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(mover.calls, []string{"stop"}) || !mover.retiredAtStopLooked || mover.retiredAtStop {
		t.Fatalf("order of the switch: %v, retired when Headscale stopped: %v", mover.calls, mover.retiredAtStop)
	}
	if r, _ := disaster.Retired(m.cfg.DataDir); r == nil {
		t.Fatal("the panel did not retire")
	}
	// Retired: the move is the destination's; Headscale is not started here.
	if err := m.Cancel(ctx); !errors.Is(err, core.ErrConflict) || slices.Contains(mover.calls, "start") {
		t.Fatalf("cancel on the retired panel: %v %v", err, mover.calls)
	}
	// The move is given up before the new panel took over (retire --undo): the cancel on the
	// old panel starts Headscale here again.
	if err := disaster.Unretire(m.cfg.DataDir); err != nil {
		t.Fatal(err)
	}
	if err := m.Cancel(ctx); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(mover.calls, []string{"stop", "start"}) {
		t.Fatalf("calls after the cancel: %v", mover.calls)
	}
	if st, _ := m.Status(ctx); st.Move != nil {
		t.Fatal("the move is still stored")
	}

	// A move without Headscale never touches it.
	plain := &fakeMover{desc: movableHeadscale()}
	m2 := New(Config{DataDir: t.TempDir(), Epoch: 1, Settings: memSettings{}, Endpoints: &memList{}, Backends: &memList{}, Agents: agent, Headscale: plain,
		Nodes: func(context.Context) ([]core.Node, error) { return nil, nil }, Connected: func(string) bool { return true },
		Probe: func(context.Context, string) string { return "standby" }})
	s2 := *s
	s2.Headscale, s2.HeadscaleStopped = "", false
	_ = m2.save(ctx, &s2)
	if _, err := m2.Switch(ctx, false); err != nil || len(plain.calls) != 0 {
		t.Fatalf("switch of a move without Headscale: %v %v", err, plain.calls)
	}
}

// The target fetches Headscale's image before the switch and its data only after it: the
// data is what the stopped Headscale left, and a move without Headscale has neither.
func TestHandlerServesHeadscaleOnlyAfterTheSwitch(t *testing.T) {
	dir := t.TempDir()
	token := "a-move-token-of-sufficient-length-000000000"
	if err := WriteSidecarForTest(dir, "pmv_1", token, PhasePrepared); err != nil {
		t.Fatal(err)
	}
	get := func(stage, bearer string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, PathPrefix+stage, nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		Handler(dir, nil).ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	bearer := TokenBearer(token)
	for _, stage := range []string{"headscale", "headscale-image"} {
		if code, _ := get(stage, bearer); code != http.StatusNotFound {
			t.Fatalf("%s of a move without Headscale: HTTP %d", stage, code)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, archiveDir), 0o700); err != nil {
		t.Fatal(err)
	}
	for which, body := range map[string]string{"info": `{"container":"berth-headscale","spec":{"image_id":"sha256:abc"}}`, "image": "the image", "final": "sealed data"} {
		if err := os.WriteFile(HeadscaleFile(dir, which), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if code, _ := get("headscale-image", "wrong"); code != http.StatusNotFound {
		t.Fatalf("image without the move's bearer: HTTP %d", code)
	}
	if code, body := get("headscale-image", bearer); code != http.StatusOK || body != "the image" {
		t.Fatalf("image: HTTP %d %q", code, body)
	}
	if code, body := get("headscale", bearer); code != http.StatusConflict || strings.Contains(body, "sealed") {
		t.Fatalf("data before the switch: HTTP %d %q", code, body)
	}
	if err := WriteSidecarForTest(dir, "pmv_1", token, PhaseSwitching); err != nil {
		t.Fatal(err)
	}
	if code, body := get("headscale", bearer); code != http.StatusOK || body != "sealed data" {
		t.Fatalf("data after the switch: HTTP %d %q", code, body)
	}
	// The switch is under way and the data is not sealed yet: try again, not "none".
	if err := os.Remove(HeadscaleFile(dir, "final")); err != nil {
		t.Fatal(err)
	}
	if code, _ := get("headscale", bearer); code != http.StatusServiceUnavailable {
		t.Fatalf("data not sealed yet: HTTP %d", code)
	}
}

// A Headscale that moves with the panel answers on the target where it did on the old
// machine: the panel's arguments stay as they were. One that stays is still called where the
// nodes log in.
func TestTargetArgsWithHeadscaleTakenAlong(t *testing.T) {
	b := &Bundle{DataDir: "/d", Args: []string{"--http", "0.0.0.0:7000", "--headscale-url", "http://127.0.0.1:8085", "--headscale-login-server", "https://mesh.example.com"},
		Headscale: &HeadscaleInfo{Container: "berth-headscale"}}
	got, err := b.TargetArgs("/d")
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := flagValue(got, "headscale-url"); v != "http://127.0.0.1:8085" {
		t.Fatalf("headscale-url became %q", v)
	}
	b.Headscale = nil
	got, _ = b.TargetArgs("/d")
	if v, _ := flagValue(got, "headscale-url"); v != "https://mesh.example.com" {
		t.Fatalf("headscale-url of a Headscale that stays: %q", v)
	}
}

// The request that asks for the switch may go away while Docker still stops the container
// (a browser closed, a proxy timed out). The stop is not that request's to abandon: taken
// for failed, the panel would ask for a start while the stop still runs.
func TestSwitchDoesNotAbandonTheStopWithTheRequest(t *testing.T) {
	agent := &statusAgent{json: `{"step":"waiting","running":true,"headscale":{"state":"ready"}}`}
	mover := &fakeMover{desc: movableHeadscale()}
	m := New(Config{DataDir: t.TempDir(), Epoch: 1, Settings: memSettings{}, Endpoints: &memList{}, Backends: &memList{}, Agents: agent, Headscale: mover,
		Nodes: func(context.Context) ([]core.Node, error) { return nil, nil }, Connected: func(string) bool { return true },
		Probe: func(context.Context, string) string { return "standby" }})
	mover.dataDir = m.cfg.DataDir
	s := &State{ID: "pmv_1", TargetNodeID: "nod_hk", TargetNodeName: "hk-1", GRPCEndpoint: "100.64.0.9:7001", HTTPBackend: "http://100.64.0.9:7000", Phase: PhasePrepared, SourceEpoch: 1,
		Headscale: "berth-headscale"}
	if err := m.save(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	// The client disconnects the moment Headscale starts stopping.
	mover.onStop = cancel
	_, err := m.Switch(ctx, false)
	if mover.stopCtxErr != nil {
		t.Fatalf("the stop ran under the request's context: %v", mover.stopCtxErr)
	}
	if err != nil || !slices.Equal(mover.calls, []string{"stop"}) {
		t.Fatalf("switch after the client went away: %v, calls %v", err, mover.calls)
	}
	// One of the two holds: the old Headscale runs, or it is stopped and the panel retired
	// so the target takes over. Never stopped with a panel that thinks nothing happened.
	r, _ := disaster.Retired(m.cfg.DataDir)
	if mover.desc.Running == (r != nil) {
		t.Fatalf("Headscale running %v, panel retired %v", mover.desc.Running, r != nil)
	}
}

// A panel that stopped Headscale for a switch and then died before it retired comes back
// serving, with the move "switching" and no Headscale anywhere. It starts Headscale again by
// itself and prepares the move again. A retirement that was undone is not that: the target
// may run Headscale by then.
func TestPanelRecoversASwitchItDidNotSurvive(t *testing.T) {
	ctx := context.Background()
	newPanel := func() (*Manager, *fakeMover) {
		mover := &fakeMover{desc: movableHeadscale()}
		mover.desc.Running = false
		m := New(Config{DataDir: t.TempDir(), Epoch: 1, Settings: memSettings{}, Endpoints: &memList{}, Backends: &memList{}, Headscale: mover,
			Nodes: func(context.Context) ([]core.Node, error) { return nil, nil }, Connected: func(string) bool { return true }})
		mover.dataDir = m.cfg.DataDir
		s := &State{ID: "pmv_1", TargetNodeID: "nod_hk", TargetNodeName: "hk-1", GRPCEndpoint: "100.64.0.9:7001", Phase: PhaseSwitching, SourceEpoch: 1,
			SwitchedAt: time.Now(), Headscale: "berth-headscale", HeadscaleStopped: true}
		if err := m.save(ctx, s); err != nil {
			t.Fatal(err)
		}
		if err := m.writeSidecar(s); err != nil {
			t.Fatal(err)
		}
		return m, mover
	}
	// The agent on this machine is not back yet: asked again later, nothing changed.
	m, mover := newPanel()
	mover.startErr = errors.New("the agent on this panel's machine is not connected")
	if pending, err := m.RecoverSwitch(ctx); !pending || err == nil {
		t.Fatalf("recover without the agent: pending %v, %v", pending, err)
	}
	if cur, _ := m.load(ctx); cur.Phase != PhaseSwitching || !cur.HeadscaleStopped {
		t.Fatalf("state after a recovery that could not run: %+v", cur)
	}
	// It is: Headscale runs again, the move is prepared again and can be switched or cancelled.
	mover.startErr = nil
	if pending, err := m.RecoverSwitch(ctx); pending || err != nil {
		t.Fatalf("recover: pending %v, %v", pending, err)
	}
	cur, _ := m.load(ctx)
	if cur.Phase != PhasePrepared || cur.HeadscaleStopped || !cur.SwitchedAt.IsZero() || !mover.desc.Running {
		t.Fatalf("after the recovery: %+v, Headscale running %v", cur, mover.desc.Running)
	}
	if sc, _ := readSidecar(m.cfg.DataDir); sc == nil || sc.Phase != PhasePrepared {
		t.Fatalf("the target could still fetch as if switched: %+v", sc)
	}
	// Again: nothing to do, nothing done.
	calls := len(mover.calls)
	if pending, err := m.RecoverSwitch(ctx); pending || err != nil || len(mover.calls) != calls {
		t.Fatalf("a second recovery: pending %v, %v, calls %v", pending, err, mover.calls)
	}

	// Retired: the switch happened, the move is the target's.
	m, mover = newPanel()
	if err := disaster.Retire(m.cfg.DataDir, disaster.Retirement{At: time.Now(), Reason: "moved"}); err != nil {
		t.Fatal(err)
	}
	if pending, err := m.RecoverSwitch(ctx); pending || err != nil || len(mover.calls) != 0 {
		t.Fatalf("recover on a retired panel: %v %v %v", pending, err, mover.calls)
	}
	// The retirement was undone after the final snapshot existed: the target may run its
	// copy of Headscale. Nothing is started by itself.
	if err := disaster.Unretire(m.cfg.DataDir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(m.cfg.DataDir, archiveDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archivePath(m.cfg.DataDir, "final"), []byte("snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}
	if pending, err := m.RecoverSwitch(ctx); pending || err != nil || len(mover.calls) != 0 || mover.desc.Running {
		t.Fatalf("recover after an undone retirement: %v %v %v", pending, err, mover.calls)
	}
	// A move without Headscale is left as it was.
	m, mover = newPanel()
	plain, _ := m.load(ctx)
	plain.Headscale, plain.HeadscaleStopped = "", false
	_ = m.save(ctx, plain)
	if pending, err := m.RecoverSwitch(ctx); pending || err != nil || len(mover.calls) != 0 {
		t.Fatalf("recover a move without Headscale: %v %v %v", pending, err, mover.calls)
	}
}

// cancelAgent is the target's agent: it answers a cancel with or without saying that it
// removed its copy of Headscale (an agent from before that says nothing).
type cancelAgent struct {
	ack     string
	refuse  string
	cancels int
}

func (a *cancelAgent) Send(_ context.Context, _ string, cmd *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if cmd.GetPanelMoveIn().GetCancel() {
		a.cancels++
		if a.refuse != "" {
			return &agentpb.CommandResult{Error: a.refuse}, nil
		}
		if a.ack != "" {
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PanelMoveJson{PanelMoveJson: []byte(a.ack)}}, nil
		}
	}
	return &agentpb.CommandResult{Ok: true}, nil
}

// Giving a move up after the switch (the retirement was undone): the target may already run
// its copy of Headscale. The old one is started only after the target said that it removed
// its copy; otherwise the cancel is refused and both stay as they are. Two never serve.
func TestCancelStartsTheOldHeadscaleOnlyAfterTheTargetRemovedItsCopy(t *testing.T) {
	ctx := context.Background()
	setup := func(agent *cancelAgent, connected bool, final bool) (*Manager, *fakeMover, *memList) {
		mover := &fakeMover{desc: movableHeadscale()}
		mover.desc.Running = false
		lists := &memList{list: []string{"100.64.0.9:7001"}}
		m := New(Config{DataDir: t.TempDir(), Epoch: 1, Settings: memSettings{}, Endpoints: lists, Backends: &memList{}, Headscale: mover, Agents: agent,
			Nodes: func(context.Context) ([]core.Node, error) { return nil, nil }, Connected: func(string) bool { return connected }})
		mover.dataDir = m.cfg.DataDir
		s := &State{ID: "pmv_1", TargetNodeID: "nod_hk", TargetNodeName: "hk-1", GRPCEndpoint: "100.64.0.9:7001", Phase: PhaseSwitching, SourceEpoch: 1,
			Headscale: "berth-headscale", HeadscaleStopped: true}
		_ = m.save(ctx, s)
		_ = m.writeSidecar(s)
		if final {
			_ = os.MkdirAll(filepath.Join(m.cfg.DataDir, archiveDir), 0o700)
			_ = os.WriteFile(archivePath(m.cfg.DataDir, "final"), []byte("snapshot"), 0o600)
		}
		return m, mover, lists
	}
	kept := func(m *Manager, mover *fakeMover, lists *memList, why string) {
		t.Helper()
		cur, _ := m.load(ctx)
		if cur == nil || mover.desc.Running || slices.Contains(mover.calls, "start") || !slices.Contains(lists.list, "100.64.0.9:7001") {
			t.Fatalf("%s: move %+v, old Headscale running %v, calls %v, endpoints %v", why, cur, mover.desc.Running, mover.calls, lists.list)
		}
	}
	// The target cannot be asked.
	m, mover, lists := setup(&cancelAgent{}, false, true)
	if err := m.Cancel(ctx); !errors.Is(err, core.ErrConflict) || !strings.Contains(err.Error(), "may run its copy") {
		t.Fatalf("cancel with an unreachable target: %v", err)
	}
	kept(m, mover, lists, "unreachable target")
	// Its agent is from before this: it cancels, and says nothing about Headscale.
	m, mover, lists = setup(&cancelAgent{}, true, true)
	if err := m.Cancel(ctx); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("cancel with an agent that does not say: %v", err)
	}
	kept(m, mover, lists, "old agent")
	// It could not remove its copy: it refuses the cancel.
	agent := &cancelAgent{refuse: "the Headscale that moved to this node could not be removed"}
	m, mover, lists = setup(agent, true, true)
	if err := m.Cancel(ctx); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("cancel refused by the target: %v", err)
	}
	kept(m, mover, lists, "refusing target")
	// It removed it: the old one runs again, after the target answered, and the move is gone.
	agent = &cancelAgent{ack: `{"headscale_removed":true}`}
	m, mover, _ = setup(agent, true, true)
	if err := m.Cancel(ctx); err != nil {
		t.Fatal(err)
	}
	if !mover.desc.Running || agent.cancels != 1 || !slices.Equal(mover.calls, []string{"start"}) {
		t.Fatalf("after the cancel: running %v, cancels %d, calls %v", mover.desc.Running, agent.cancels, mover.calls)
	}
	if st, _ := m.Status(ctx); st.Move != nil {
		t.Fatal("the move is still stored")
	}
	// The operator started it by hand meanwhile: what the container does decides, and the
	// cancel goes through without the target's word (nothing is started that does not run).
	m, mover, _ = setup(&cancelAgent{}, false, true)
	mover.desc.Running = true
	if err := m.Cancel(ctx); err != nil || !mover.desc.Running {
		t.Fatalf("cancel with Headscale already running: %v %v", err, mover.calls)
	}
	// Before a final snapshot exists the target cannot have Headscale's data: no answer from
	// it is needed (a switch that failed before the panel retired).
	m, mover, _ = setup(&cancelAgent{}, false, false)
	if err := m.Cancel(ctx); err != nil || !mover.desc.Running {
		t.Fatalf("cancel before any final snapshot: %v, running %v", err, mover.desc.Running)
	}
	// A stop whose answer never reached the panel: the state says nothing was stopped, the
	// container says otherwise. The cancel starts it.
	m, mover, _ = setup(&cancelAgent{}, false, false)
	lost, _ := m.load(ctx)
	lost.Phase, lost.HeadscaleStopped = PhasePrepared, false
	_ = m.save(ctx, lost)
	if err := m.Cancel(ctx); err != nil || !mover.desc.Running {
		t.Fatalf("cancel of a move whose stop was lost: %v, running %v", err, mover.desc.Running)
	}
}

// Mounts of which one lies inside another cannot be written back one after the other: said
// when the move is looked at, not found out on the target after the switch.
func TestNestedHeadscaleMountsAreRefusedBeforeTheSwitch(t *testing.T) {
	base := t.TempDir()
	outer, inner := filepath.Join(base, "hs"), filepath.Join(base, "hs", "data")
	if err := os.MkdirAll(inner, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(outer, "config.yaml"), []byte("x"), 0o600)
	_ = os.WriteFile(filepath.Join(inner, "db.sqlite"), []byte("y"), 0o600)
	if a, b := NestedHeadscaleRoots([]string{inner, outer}); a != outer || b != inner {
		t.Fatalf("nested roots: %q %q", a, b)
	}
	if a, _ := NestedHeadscaleRoots([]string{outer, outer + "-other", filepath.Join(base, "hsx")}); a != "" {
		t.Fatalf("siblings taken for nested: %q", a)
	}
	if _, err := SealHeadscale([]string{outer, inner}, TokenKey("tok")); err == nil || !strings.Contains(err.Error(), "lies inside") {
		t.Fatalf("sealed nested mounts: %v", err)
	}
}

// Once the target runs Headscale and the panel, the retired old panel deletes what it kept
// for the move: the sealed copy of Headscale's data, the image and the key.
func TestRetiredPanelDeletesTheMovesHeadscaleFilesWhenTold(t *testing.T) {
	dir := t.TempDir()
	token := "a-move-token-of-sufficient-length-000000000"
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(WriteSidecarForTest(dir, "pmv_1", token, PhaseSwitching))
	must(os.MkdirAll(filepath.Join(dir, archiveDir), 0o700))
	files := []string{HeadscaleFile(dir, "final"), HeadscaleFile(dir, "image"), HeadscaleFile(dir, "probe"), filepath.Join(dir, keyFile)}
	for _, f := range append(files, HeadscaleFile(dir, "info"), HeadscaleFile(dir, "stopped")) {
		must(os.WriteFile(f, []byte(`{"container":"berth-headscale","spec":{"image_id":"sha256:abc"}}`), 0o600))
	}
	post := func(h http.Handler, bearer string) int {
		req := httptest.NewRequest(http.MethodPost, PathPrefix+"headscale-done", nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	retired := Handler(dir, nil)
	// Not without the move's bearer, not before the final snapshot exists, and never from a
	// panel that still runs.
	if code := post(retired, "wrong"); code != http.StatusNotFound {
		t.Fatalf("without the bearer: HTTP %d", code)
	}
	if code := post(retired, TokenBearer(token)); code != http.StatusConflict {
		t.Fatalf("before the final snapshot: HTTP %d", code)
	}
	must(os.WriteFile(archivePath(dir, "final"), []byte("snapshot"), 0o600))
	if code := post(Handler(dir, &Runtime{}), TokenBearer(token)); code != http.StatusConflict {
		t.Fatalf("on a running panel: HTTP %d", code)
	}
	for _, f := range files {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("%s was deleted by a refused request", filepath.Base(f))
		}
	}
	if code := post(retired, TokenBearer(token)); code != http.StatusNoContent {
		t.Fatalf("done: HTTP %d", code)
	}
	for _, f := range files {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Fatalf("%s is still there", filepath.Base(f))
		}
	}
	// What a move that is given up later still needs stays: how the old Headscale ran.
	if _, err := os.Stat(HeadscaleFile(dir, "stopped")); err != nil {
		t.Fatal("the record of the stopped Headscale was deleted")
	}
}

// A switch fails while this machine's agent is away for a moment: the stop reports an error
// although Docker stopped the container, and the start that should undo it fails too. Nobody
// is asked to notice: the panel keeps trying and Headscale runs again as soon as the agent
// is back. Meanwhile the node page says, as an alarm of its own, that the mesh has no
// control plane.
func TestHeadscaleIsStartedAgainAfterARollbackThatCouldNot(t *testing.T) {
	ctx := context.Background()
	agent := &statusAgent{json: `{"step":"waiting","running":true,"headscale":{"state":"ready"}}`}
	mover := &fakeMover{desc: movableHeadscale()}
	var mu sync.Mutex
	locked := func(f func()) { mu.Lock(); defer mu.Unlock(); f() }
	m := New(Config{DataDir: t.TempDir(), Epoch: 1, Settings: &lockedSettings{m: memSettings{}}, Endpoints: &memList{}, Backends: &memList{}, Agents: agent, Headscale: &lockedMover{fakeMover: mover, mu: &mu},
		Nodes: func(context.Context) ([]core.Node, error) { return nil, nil }, Connected: func(string) bool { return true },
		Probe: func(context.Context, string) string { return "standby" }, RecoverEvery: 10 * time.Millisecond})
	mover.dataDir = m.cfg.DataDir
	s := &State{ID: "pmv_1", TargetNodeID: "nod_hk", TargetNodeName: "hk-1", GRPCEndpoint: "100.64.0.9:7001", HTTPBackend: "http://100.64.0.9:7000", Phase: PhasePrepared, SourceEpoch: 1, Headscale: "berth-headscale"}
	if err := m.save(ctx, s); err != nil {
		t.Fatal(err)
	}
	locked(func() {
		mover.stopErr = errors.New("agent stream closed")
		mover.startErr = errors.New("agent not connected")
		mover.onStop = func() { mover.desc.Running = false }
	})
	if _, err := m.Switch(ctx, false); err == nil || !strings.Contains(err.Error(), "keeps trying") {
		t.Fatalf("switch: %v", err)
	}
	// While it is down: prepared, not retired, and said loudly.
	st, err := m.Status(ctx)
	if err != nil || st.Move.Phase != PhasePrepared || !strings.Contains(st.HeadscaleDown, "no control plane") || !strings.Contains(st.HeadscaleDown, "docker start berth-headscale") || len(st.Blockers) == 0 {
		t.Fatalf("status while Headscale is down: %+v %v", st, err)
	}
	if _, err := m.Switch(ctx, false); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("a second switch while Headscale is down: %v", err)
	}
	locked(func() { mover.startErr, mover.stopErr, mover.onStop = nil, nil, nil }) // the agent is back
	deadline := time.Now().Add(5 * time.Second)
	for {
		var running bool
		locked(func() { running = mover.desc.Running })
		cur, _ := m.load(ctx)
		if running && cur != nil && !cur.HeadscaleStopped {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Headscale was not started again by itself: running %v, state %+v", running, cur)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st, _ := m.Status(ctx); st.HeadscaleDown != "" || len(st.Blockers) != 0 {
		t.Fatalf("status after the recovery: %q %v", st.HeadscaleDown, st.Blockers)
	}
	if r, _ := disaster.Retired(m.cfg.DataDir); r != nil {
		t.Fatal("the panel retired")
	}
}

// lockedSettings is memSettings for a test in which the manager also works in the background.
type lockedSettings struct {
	mu sync.Mutex
	m  memSettings
}

func (l *lockedSettings) SystemSetting(ctx context.Context, k string) ([]byte, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.m.SystemSetting(ctx, k)
}
func (l *lockedSettings) PutSystemSetting(ctx context.Context, k string, v []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.m.PutSystemSetting(ctx, k, v)
}
func (l *lockedSettings) DeleteSystemSetting(ctx context.Context, k string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.m.DeleteSystemSetting(ctx, k)
}

// lockedMover serializes a fakeMover between a test and the manager's background recovery.
type lockedMover struct {
	*fakeMover
	mu *sync.Mutex
}

func (l *lockedMover) Describe(ctx context.Context) (*HeadscaleDescription, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	d, err := l.fakeMover.Describe(ctx)
	if d != nil {
		c := *d
		d = &c
	}
	return d, err
}
func (l *lockedMover) Stop(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fakeMover.Stop(ctx)
}
func (l *lockedMover) Start(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fakeMover.Start(ctx)
}

// The target cannot be asked, the cancel is refused, and the operator does what the refusal
// says: starts the old Headscale by hand and cancels again. The stop had cleared its restart
// policy; the cancel must put it back before the record of how it ran is deleted with the
// move, or the next reboot of the old machine leaves the mesh without a control plane.
func TestCancelGivesAHandStartedHeadscaleItsRestartPolicyBack(t *testing.T) {
	ctx := context.Background()
	mover := &fakeMover{desc: movableHeadscale()}
	mover.desc.Running, mover.desc.StoppedByMove = false, true
	m := New(Config{DataDir: t.TempDir(), Epoch: 1, Settings: memSettings{}, Endpoints: &memList{list: []string{"100.64.0.9:7001"}}, Backends: &memList{}, Headscale: mover, Agents: &cancelAgent{},
		Nodes: func(context.Context) ([]core.Node, error) { return nil, nil }, Connected: func(string) bool { return false }})
	mover.dataDir = m.cfg.DataDir
	s := &State{ID: "pmv_1", TargetNodeID: "nod_hk", TargetNodeName: "hk-1", GRPCEndpoint: "100.64.0.9:7001", Phase: PhaseSwitching, SourceEpoch: 1,
		Headscale: "berth-headscale", HeadscaleStopped: true}
	_ = m.save(ctx, s)
	_ = m.writeSidecar(s)
	_ = os.MkdirAll(filepath.Join(m.cfg.DataDir, archiveDir), 0o700)
	_ = os.WriteFile(archivePath(m.cfg.DataDir, "final"), []byte("snapshot"), 0o600)
	if err := m.Cancel(ctx); !errors.Is(err, core.ErrConflict) || !strings.Contains(err.Error(), "docker start berth-headscale") {
		t.Fatalf("cancel with an unreachable target: %v", err)
	}
	mover.desc.Running = true // docker start, by hand: it runs, its restart policy is still "no"
	if err := m.Cancel(ctx); err != nil {
		t.Fatal(err)
	}
	if !mover.desc.Running || mover.desc.StoppedByMove || !slices.Equal(mover.calls, []string{"start"}) {
		t.Fatalf("after the cancel: running %v, restart policy still cleared %v, calls %v", mover.desc.Running, mover.desc.StoppedByMove, mover.calls)
	}
	if st, _ := m.Status(ctx); st.Move != nil {
		t.Fatal("the move is still stored")
	}
	// The state lost track of the stop (its answer never arrived), the container did not:
	// the same holds.
	mover2 := &fakeMover{desc: movableHeadscale()}
	mover2.desc.StoppedByMove = true
	m2 := New(Config{DataDir: t.TempDir(), Epoch: 1, Settings: memSettings{}, Endpoints: &memList{}, Backends: &memList{}, Headscale: mover2,
		Nodes: func(context.Context) ([]core.Node, error) { return nil, nil }, Connected: func(string) bool { return false }})
	s2 := *s
	s2.Phase, s2.HeadscaleStopped = PhasePrepared, false
	_ = m2.save(ctx, &s2)
	if err := m2.Cancel(ctx); err != nil || mover2.desc.StoppedByMove {
		t.Fatalf("cancel of a move whose stop was lost: %v, restart policy still cleared %v", err, mover2.desc.StoppedByMove)
	}
	// A Headscale no move stopped is left alone.
	mover3 := &fakeMover{desc: movableHeadscale()}
	m3 := New(Config{DataDir: t.TempDir(), Epoch: 1, Settings: memSettings{}, Endpoints: &memList{}, Backends: &memList{}, Headscale: mover3,
		Nodes: func(context.Context) ([]core.Node, error) { return nil, nil }, Connected: func(string) bool { return false }})
	_ = m3.save(ctx, &s2)
	if err := m3.Cancel(ctx); err != nil || len(mover3.calls) != 0 {
		t.Fatalf("cancel of a move that never stopped Headscale: %v %v", err, mover3.calls)
	}
}

// What the checks around a switch look up over the network is looked up before the switch
// takes the manager's lock; under the lock only what is remembered is read.
func TestSwitchLooksNothingUpWhileItHoldsTheLock(t *testing.T) {
	ctx := context.Background()
	agent := &statusAgent{json: `{"step":"waiting","running":true}`}
	var m *Manager
	var order []string
	prefetchedUnlocked := true
	m = New(Config{DataDir: t.TempDir(), Epoch: 1, Settings: memSettings{}, Endpoints: &memList{}, Backends: &memList{}, Agents: agent,
		Nodes: func(context.Context) ([]core.Node, error) { return nil, nil }, Connected: func(string) bool { return true },
		Probe: func(context.Context, string) string { return "standby" },
		Prefetch: func(context.Context) {
			order = append(order, "prefetch")
			if m.mu.TryLock() {
				m.mu.Unlock()
			} else {
				prefetchedUnlocked = false
			}
		},
		MoveBlockers: func(context.Context, *State) []string {
			order = append(order, "blockers")
			return nil
		}})
	s := &State{ID: "pmv_1", TargetNodeID: "nod_hk", TargetNodeName: "hk-1", GRPCEndpoint: "100.64.0.9:7001", HTTPBackend: "http://100.64.0.9:7000", Phase: PhasePrepared, SourceEpoch: 1}
	_ = m.save(ctx, s)
	if _, err := m.Switch(ctx, false); err != nil {
		t.Fatal(err)
	}
	if !prefetchedUnlocked || !slices.Equal(order, []string{"prefetch", "blockers"}) {
		t.Fatalf("lookups ran under the lock: order %v, lock free at the lookup: %v", order, prefetchedUnlocked)
	}
}

// A move given up after the switch (the retirement was undone, the old panel runs again):
// the old panel shows why the target did not take over, which until then was only in the
// target's journal.
func TestGivenUpSwitchShowsWhyTheTargetFailed(t *testing.T) {
	ctx := context.Background()
	agent := &statusAgent{json: `{"step":"failed","error":"Headscale on this node: Headscale did not come up on this node: no healthy answer at https://127.0.0.1:8085","headscale":{"state":"failed","error":"no healthy answer"}}`}
	m := New(Config{DataDir: t.TempDir(), Epoch: 1, Settings: memSettings{}, Endpoints: &memList{}, Backends: &memList{}, Agents: agent,
		Nodes: func(context.Context) ([]core.Node, error) { return nil, nil }, Connected: func(string) bool { return true }})
	s := &State{ID: "pmv_1", TargetNodeID: "nod_hk", TargetNodeName: "hk-1", GRPCEndpoint: "100.64.0.9:7001", Phase: PhaseSwitching, SourceEpoch: 1, Headscale: "berth-headscale", HeadscaleStopped: true}
	_ = m.save(ctx, s)
	st, err := m.Status(ctx)
	if err != nil || st.TargetStep != "failed" || !strings.Contains(st.TargetError, "did not come up") || st.Headscale == nil || st.Headscale.State != "failed" {
		t.Fatalf("status: %+v %v", st, err)
	}
	if !slices.ContainsFunc(st.Warnings, func(w string) bool {
		return strings.Contains(w, "did not take the panel over") && strings.Contains(w, "did not come up")
	}) {
		t.Fatalf("warnings: %v", st.Warnings)
	}
}

// After "retire --undo" started the old Headscale (it runs), the old panel is in phase
// switching with HeadscaleStopped still true and a final snapshot: nothing retries.
func TestNoAlarmOnceAnUndoneRetirementStartedHeadscale(t *testing.T) {
	ctx := context.Background()
	mover := &fakeMover{desc: movableHeadscale()} // running
	m := New(Config{DataDir: t.TempDir(), Epoch: 1, Settings: memSettings{}, Endpoints: &memList{}, Backends: &memList{}, Headscale: mover,
		Nodes: func(context.Context) ([]core.Node, error) { return nil, nil }, Connected: func(string) bool { return false }})
	s := &State{ID: "pmv_1", TargetNodeID: "nod_hk", TargetNodeName: "hk-1", GRPCEndpoint: "100.64.0.9:7001", Phase: PhaseSwitching, SourceEpoch: 1, Headscale: "berth-headscale", HeadscaleStopped: true}
	_ = m.save(ctx, s)
	_ = os.MkdirAll(filepath.Join(m.cfg.DataDir, archiveDir), 0o700)
	_ = os.WriteFile(archivePath(m.cfg.DataDir, "final"), []byte("x"), 0o600)
	pending, err := m.RecoverSwitch(ctx)
	st, serr := m.Status(ctx)
	if err != nil || serr != nil || pending {
		t.Fatalf("recover pending=%v err=%v, status err=%v", pending, err, serr)
	}
	if st.HeadscaleDown != "" {
		t.Fatalf("alarm says Headscale is stopped and being restarted, while it runs and nothing retries")
	}
}
