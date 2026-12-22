package updates

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/evumi/berth/internal/selfupdate"
)

// guardFixture lays out a data dir after a swap from v0.0.1 to v0.0.2: the exe holds the new
// binary, .prev the old one, the DB has the new version's changes, the backup the old data,
// and the agent dir the new agents with the old ones kept aside.
type guardFixture struct {
	data, exe, db, backup, agents, agentPrev string
}

func newGuardFixture(t *testing.T) guardFixture {
	t.Helper()
	root := t.TempDir()
	f := guardFixture{
		data: filepath.Join(root, "data"), exe: filepath.Join(root, "bin", "berth-panel"),
	}
	f.db = filepath.Join(f.data, "berth.db")
	f.backup = filepath.Join(f.data, "backups", "pre-v0.0.2.db")
	f.agents = filepath.Join(f.data, "agent-binaries")
	f.agentPrev = filepath.Join(f.data, "updates", "agents-prev")
	for _, d := range []string{filepath.Dir(f.exe), filepath.Dir(f.backup), f.agents, f.agentPrev} {
		os.MkdirAll(d, 0o755)
	}
	os.WriteFile(f.exe, []byte("panel v0.0.2"), 0o755)
	os.WriteFile(f.exe+selfupdate.PrevSuffix, []byte("panel v0.0.1"), 0o755)
	os.WriteFile(f.db, []byte("db after v0.0.2 migrations"), 0o600)
	os.WriteFile(f.db+"-wal", []byte("wal"), 0o600)
	os.WriteFile(f.backup, []byte("db at v0.0.1"), 0o600)
	os.WriteFile(filepath.Join(f.agents, AgentBinary("amd64")), []byte("agent v0.0.2"), 0o755)
	os.WriteFile(filepath.Join(f.agentPrev, AgentBinary("amd64")), []byte("agent v0.0.1"), 0o755)
	p := Pending{From: "v0.0.1", To: "v0.0.2", Exe: f.exe, DBPath: f.db, DBBackup: f.backup,
		AgentDir: f.agents, AgentPrev: f.agentPrev, Agents: true, StartedAt: time.Now(), State: stateSwapped}
	if err := writeJSON(pendingPath(f.data), &p); err != nil {
		t.Fatal(err)
	}
	return f
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(b)
}

func (f guardFixture) assertRolledBack(t *testing.T) {
	t.Helper()
	if got := read(t, f.exe); got != "panel v0.0.1" {
		t.Errorf("exe = %q", got)
	}
	if got := read(t, f.db); got != "db at v0.0.1" {
		t.Errorf("db = %q", got)
	}
	if _, err := os.Stat(f.db + "-wal"); !os.IsNotExist(err) {
		t.Error("the failed run's WAL must go")
	}
	if got := read(t, filepath.Join(f.agents, AgentBinary("amd64"))); got != "agent v0.0.1" {
		t.Errorf("agent = %q", got)
	}
}

var quiet = slog.New(slog.DiscardHandler)

func TestGuardHealthy(t *testing.T) {
	f := newGuardFixture(t)
	g, err := StartGuard(f.data, "v0.0.2", quiet)
	if err != nil || !g.Trial() {
		t.Fatalf("trial: %v %v", g.Trial(), err)
	}
	waited := make(chan bool)
	go func() { waited <- g.WaitHealthy(context.Background()) }()
	if !g.Healthy() {
		t.Fatal("the update asked for the agents")
	}
	// The manager starts before the panel serves; it waits for the trial to end.
	if !<-waited {
		t.Fatal("WaitHealthy must report the requested agent rollout")
	}
	if g.Trial() || !g.AgentsRequested() {
		t.Fatal("after Healthy")
	}
	if _, err := os.Stat(pendingPath(f.data)); !os.IsNotExist(err) {
		t.Fatal("pending.json must go")
	}
	r := LastResult(f.data)
	if r == nil || !r.OK || r.To != "v0.0.2" {
		t.Fatalf("result %+v", r)
	}
	// A rollback after success does nothing.
	if err := g.Rollback(errors.New("late")); err != nil {
		t.Fatal(err)
	}
	if read(t, f.exe) != "panel v0.0.2" {
		t.Fatal("healthy update rolled back")
	}
}

func TestGuardRollbackOnFailure(t *testing.T) {
	f := newGuardFixture(t)
	g, _ := StartGuard(f.data, "v0.0.2", quiet)
	err := g.Rollback(errors.New("migration 0020 failed"))
	if !errors.Is(err, ErrRolledBack) {
		t.Fatalf("err = %v", err)
	}
	f.assertRolledBack(t)
	// The old binary starts next and records the outcome.
	g2, err := StartGuard(f.data, "v0.0.1", quiet)
	if err != nil || g2.Trial() {
		t.Fatalf("old binary: trial=%v err=%v", g2.Trial(), err)
	}
	r := LastResult(f.data)
	if r == nil || r.OK || !r.RolledBack || r.Error != "migration 0020 failed" {
		t.Fatalf("result %+v", r)
	}
	if _, err := os.Stat(pendingPath(f.data)); !os.IsNotExist(err) {
		t.Fatal("pending.json must go")
	}
}

func TestGuardTooManyStarts(t *testing.T) {
	f := newGuardFixture(t)
	// The new binary crashes before it can roll back by itself: each start counts.
	for i := 1; i <= MaxTrialStarts; i++ {
		g, err := StartGuard(f.data, "v0.0.2", quiet)
		if err != nil || !g.Trial() {
			t.Fatalf("start %d: %v", i, err)
		}
	}
	_, err := StartGuard(f.data, "v0.0.2", quiet)
	if !errors.Is(err, ErrRolledBack) {
		t.Fatalf("start %d: %v", MaxTrialStarts+1, err)
	}
	f.assertRolledBack(t)
}

func TestGuardInterruptedSwap(t *testing.T) {
	f := newGuardFixture(t)
	// pending.json written, but the old binary is what started (the swap never happened).
	os.WriteFile(f.exe, []byte("panel v0.0.1"), 0o755)
	g, err := StartGuard(f.data, "v0.0.1", quiet)
	if err != nil || g.Trial() {
		t.Fatalf("%v %v", g.Trial(), err)
	}
	if got := read(t, filepath.Join(f.agents, AgentBinary("amd64"))); got != "agent v0.0.1" {
		t.Errorf("agents not restored: %q", got)
	}
	if r := LastResult(f.data); r == nil || r.OK {
		t.Fatalf("result %+v", r)
	}
}

// A rollback killed after it put the old binary back, before or during the database restore:
// the old binary must not run on what the new version migrated.
func TestGuardInterruptedRollback(t *testing.T) {
	f := newGuardFixture(t)
	if g, err := StartGuard(f.data, "v0.0.2", quiet); err != nil || !g.Trial() {
		t.Fatalf("trial: %v", err)
	}
	os.WriteFile(f.exe, []byte("panel v0.0.1"), 0o755)
	g, err := StartGuard(f.data, "v0.0.1", quiet)
	if err != nil || g.Trial() {
		t.Fatalf("%v %v", g.Trial(), err)
	}
	f.assertRolledBack(t)
	if r := LastResult(f.data); r == nil || r.OK || !r.RolledBack {
		t.Fatalf("result %+v", r)
	}
}

// pending.json that outlived a successful trial is no reason to go back to the old data.
func TestGuardKeepsDatabaseAfterHealthyUpdate(t *testing.T) {
	f := newGuardFixture(t)
	g, err := StartGuard(f.data, "v0.0.2", quiet)
	if err != nil {
		t.Fatal(err)
	}
	left := read(t, pendingPath(f.data))
	g.Healthy()
	os.WriteFile(pendingPath(f.data), []byte(left), 0o600)
	if _, err := StartGuard(f.data, "v0.0.1", quiet); err != nil {
		t.Fatal(err)
	}
	if got := read(t, f.db); got != "db after v0.0.2 migrations" {
		t.Errorf("db = %q", got)
	}
}

func TestGuardNothingPending(t *testing.T) {
	g, err := StartGuard(t.TempDir(), "v0.0.1", quiet)
	if err != nil || g.Trial() || g.Healthy() || g.WaitHealthy(context.Background()) {
		t.Fatal("no pending update")
	}
	if err := g.Rollback(errors.New("x")); err != nil {
		t.Fatal(err)
	}
}

func TestGuardRollbackRemovesAddedBuilders(t *testing.T) {
	f := newGuardFixture(t)
	// Simulate upgrading from a pre-split panel (no builder in agentPrev) to a split release
	// (builder written into f.agents), then rolling back.
	builderPath := filepath.Join(f.agents, BuilderBinary("amd64"))
	if err := os.WriteFile(builderPath, []byte("builder v0.0.2"), 0o755); err != nil {
		t.Fatal(err)
	}
	g, err := StartGuard(f.data, "v0.0.2", quiet)
	if err != nil || !g.Trial() {
		t.Fatalf("trial: %v %v", g.Trial(), err)
	}
	if err := g.Rollback(errors.New("boom")); !errors.Is(err, ErrRolledBack) {
		t.Fatalf("rollback err = %v", err)
	}
	f.assertRolledBack(t)
	if _, err := os.Stat(builderPath); !os.IsNotExist(err) {
		t.Fatalf("newly added builder %s was not removed on rollback (err=%v)", builderPath, err)
	}
}
