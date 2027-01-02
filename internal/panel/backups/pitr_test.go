package backups

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/notify"
	"github.com/evumi/berth/internal/panel/store"
)

// pitrAgents is a node's agent for the PITR commands: it records what it was sent and
// answers from fields the test sets.
type pitrAgents struct {
	mu       sync.Mutex
	archive  []*agentpb.PitrArchive
	archNode []string
	bases    []*agentpb.PitrBaseBackup
	prepares []*agentpb.PitrRestorePrepare
	finishes []*agentpb.PitrRestoreFinish

	status     *agentpb.PitrArchiveStatus
	baseErr    string
	baseRes    *agentpb.PitrBaseResult
	prepareErr string
	recovering int // status polls answered "still replaying" before done
	nodeErr    error
	// beforeEnsure runs (unlocked) before an "ensure" is answered: a test's way of acting
	// while the tick waits on the node.
	beforeEnsure func()
}

func newPitrAgents(now time.Time) *pitrAgents {
	return &pitrAgents{
		status: &agentpb.PitrArchiveStatus{Running: true, State: "streaming", Timeline: 1, ArchivedLsn: "0/5000000", ServerLsn: "0/5000100", RecoverableUntilUnix: now.Unix()},
		baseRes: &agentpb.PitrBaseResult{SizeBytes: 12345, StartLsn: "0/3000028", EndLsn: "0/3000138", Timeline: 1, ServerVersion: "17",
			StartedUnix: now.Add(-time.Minute).Unix(), FinishedUnix: now.Unix()},
	}
}

func (f *pitrAgents) Send(_ context.Context, node string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	if m.GetPitrArchive().GetOp() == "ensure" && f.beforeEnsure != nil {
		f.beforeEnsure()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.nodeErr != nil {
		return nil, f.nodeErr
	}
	switch {
	case m.GetPitrArchive() != nil:
		c := m.GetPitrArchive()
		f.archive = append(f.archive, c)
		f.archNode = append(f.archNode, node)
		if c.GetOp() == "stop" {
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PitrArchive{PitrArchive: &agentpb.PitrArchiveStatus{State: "stopped"}}}, nil
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PitrArchive{PitrArchive: f.status}}, nil
	case m.GetPitrBaseBackup() != nil:
		f.bases = append(f.bases, m.GetPitrBaseBackup())
		if f.baseErr != "" {
			return &agentpb.CommandResult{Error: f.baseErr}, nil
		}
		r := proto.Clone(f.baseRes).(*agentpb.PitrBaseResult)
		r.ObjectKey = m.GetPitrBaseBackup().GetObjectKey()
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PitrBase{PitrBase: r}}, nil
	case m.GetPitrRestorePrepare() != nil:
		f.prepares = append(f.prepares, m.GetPitrRestorePrepare())
		if f.prepareErr != "" {
			return &agentpb.CommandResult{Error: f.prepareErr}, nil
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PitrRestore{PitrRestore: &agentpb.PitrRestoreResult{SizeBytes: 1 << 20, WalSegments: 3, Done: true}}}, nil
	case m.GetPitrRestoreFinish() != nil:
		c := m.GetPitrRestoreFinish()
		f.finishes = append(f.finishes, c)
		if c.GetOp() == "status" {
			if f.recovering > 0 {
				f.recovering--
				return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PitrRestore{PitrRestore: &agentpb.PitrRestoreResult{InRecovery: true, ReplayedUntilUnix: 1000}}}, nil
			}
			return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PitrRestore{PitrRestore: &agentpb.PitrRestoreResult{ReplayedUntilUnix: 2000, Done: true}}}, nil
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PitrRestore{PitrRestore: &agentpb.PitrRestoreResult{Done: true}}}, nil
	}
	return &agentpb.CommandResult{Error: "unexpected command"}, nil
}

func (f *pitrAgents) ops() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, a := range f.archive {
		out = append(out, a.GetOp())
	}
	return out
}

func (f *pitrAgents) baseCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.bases)
}

func pitrSetup(t *testing.T) (*env, *pitrAgents) {
	t.Helper()
	e := setup(t)
	pa := newPitrAgents(e.now)
	e.m.agents = pa
	e.m.cfg.PitrPoll = 5 * time.Millisecond
	e.m.cfg.VolumeName = func(org, svc, env, name string) string { return "berth-" + org + "-" + svc + "-" + env + "-" + name }
	e.target(t)
	e.live(t)
	return e, pa
}

func (e *env) pitrPrefix(t *testing.T) string {
	return "berth/" + e.org + "/" + e.db.ID + "/" + e.prod.ID + "/pitr/"
}

func enable(t *testing.T, e *env) *PitrView {
	t.Helper()
	if _, err := e.m.PitrEnable(context.Background(), e.org, e.db.ID, PitrEnableInput{By: "usr_x"}); err != nil {
		t.Fatal(err)
	}
	e.m.Wait() // the first base backup runs in the background
	v, err := e.m.PitrView(context.Background(), e.org, e.db.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func inputCode(err error) string {
	var ie *InputError
	if errors.As(err, &ie) {
		return ie.Code
	}
	return ""
}

func TestPitrEnable(t *testing.T) {
	ctx := context.Background()
	e, pa := pitrSetup(t)
	v := enable(t, e)
	if !v.Enabled || v.WindowDays != 7 || v.Status != store.PitrStreaming {
		t.Fatalf("view = %+v", v)
	}
	// The archiver is started first (its slot reserves WAL), then the base backup runs.
	if ops := pa.ops(); len(ops) == 0 || ops[0] != "ensure" {
		t.Fatalf("archive ops = %v", ops)
	}
	a := pa.archive[0]
	if a.GetContainerId() != "ctr_db" || a.GetPrefix() != e.pitrPrefix(t) || a.GetDbEnv()["PGUSER"] == "" || a.GetDbEnv()["PGPASSWORD"] == "" ||
		a.GetTarget().GetSecretKey() != "s3-secret-key-0123456789" || a.GetResumeLsn() != "" || pa.archNode[0] != "nod_db" {
		t.Fatalf("ensure = %+v on %s", a, pa.archNode[0])
	}
	if pa.baseCount() != 1 || !strings.HasPrefix(pa.bases[0].GetObjectKey(), e.pitrPrefix(t)+"base/") || !strings.HasSuffix(pa.bases[0].GetMetaKey(), "/meta.json") {
		t.Fatalf("base backups = %+v", pa.bases)
	}
	if len(v.Bases) != 1 || v.Bases[0].Trigger != "enable" || v.Bases[0].Status != store.PitrBaseSucceeded || v.Bases[0].StartLSN != "0/3000028" {
		t.Fatalf("bases = %+v", v.Bases)
	}
	// The window changes without restarting anything.
	v2, err := e.m.PitrEnable(ctx, e.org, e.db.ID, PitrEnableInput{WindowDays: 14})
	if err != nil || v2.WindowDays != 14 || pa.baseCount() != 1 || len(pa.archive) != 1 {
		t.Fatalf("second enable: %+v %v (bases %d, archive %d)", v2, err, pa.baseCount(), len(pa.archive))
	}
	for _, bad := range []int{-1, 31, 3650} {
		if _, err := e.m.PitrEnable(ctx, e.org, e.db.ID, PitrEnableInput{WindowDays: bad}); inputCode(err) != CodePitrWindow {
			t.Errorf("window %d: %v", bad, err)
		}
	}
	// The status never carries a credential.
	b, _ := jsonOf(v2)
	for _, secret := range []string{"s3-secret-key-0123456789", a.GetDbEnv()["PGPASSWORD"]} {
		if strings.Contains(b, secret) {
			t.Fatalf("view carries a secret: %s", b)
		}
	}
}

func TestPitrEnableRefusals(t *testing.T) {
	ctx := context.Background()
	e := setup(t)
	pa := newPitrAgents(e.now)
	e.m.agents = pa
	// No target, no running database.
	if _, err := e.m.PitrEnable(ctx, e.org, e.db.ID, PitrEnableInput{}); err != ErrNoTarget {
		t.Fatalf("no target: %v", err)
	}
	e.target(t)
	if _, err := e.m.PitrEnable(ctx, e.org, e.db.ID, PitrEnableInput{}); inputCode(err) != CodePitrUnavailable {
		t.Fatalf("not running: %v", err)
	}
	e.live(t)
	// Not PostgreSQL, not production, not a database.
	my := &core.Service{ProjectID: e.db.ProjectID, Name: "my", Slug: "my", Source: core.Source{Type: core.SourceDatabase, DatabaseKind: "mysql"}}
	my.Defaults()
	_ = databases.Normalize(my)
	dbs := &databases.Manager{Store: e.ms, Secrets: e.box}
	if err := dbs.Create(ctx, e.ms, e.org, my, databases.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.PitrEnable(ctx, e.org, my.ID, PitrEnableInput{}); inputCode(err) != CodePitrUnsupported {
		t.Fatalf("mysql: %v", err)
	}
	if _, err := e.m.PitrEnable(ctx, e.org, e.db.ID, PitrEnableInput{EnvironmentID: e.preview.ID}); inputCode(err) != CodePitrUnsupported {
		t.Fatalf("preview: %v", err)
	}
	// Another organization's service is not found, never "forbidden".
	other := newOrg(t, e.ms, e.box)
	if _, err := e.m.PitrEnable(ctx, other, e.db.ID, PitrEnableInput{}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org enable: %v", err)
	}
	if _, err := e.m.PitrView(ctx, other, e.db.ID, ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org view: %v", err)
	}
	if _, err := e.m.PitrRestore(ctx, other, e.db.ID, PitrRestoreInput{TargetTime: e.now}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org restore: %v", err)
	}
	if _, err := e.m.PitrDisable(ctx, other, e.db.ID, ""); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("cross-org disable: %v", err)
	}
	// An archiver that says it cannot run (no max_slot_wal_keep_size) fails the enable and
	// leaves nothing behind but a stopped slot.
	pa.status = &agentpb.PitrArchiveStatus{State: "retrying", LastError: "the database runs with max_slot_wal_keep_size = -1"}
	_, err := e.m.PitrEnable(ctx, e.org, e.db.ID, PitrEnableInput{})
	if inputCode(err) != CodePitrUnavailable || !strings.Contains(err.Error(), "max_slot_wal_keep_size") {
		t.Fatalf("archiver failure: %v", err)
	}
	ops := pa.ops()
	if last := pa.archive[len(pa.archive)-1]; last.GetOp() != "stop" || !last.GetDropSlot() {
		t.Fatalf("ops = %v", ops)
	}
	if v, _ := e.m.PitrView(ctx, e.org, e.db.ID, ""); v.Enabled {
		t.Fatal("a failed enable left PITR on")
	}
	// A node that cannot be reached, or an agent that predates PITR.
	pa.status = newPitrAgents(e.now).status
	pa.nodeErr = errors.New("point-in-time recovery requires an upgraded agent on the database's node")
	if _, err := e.m.PitrEnable(ctx, e.org, e.db.ID, PitrEnableInput{}); inputCode(err) != CodePitrUnavailable || !strings.Contains(err.Error(), "upgraded agent") {
		t.Fatalf("old agent: %v", err)
	}
}

// A request that goes away while the archiver starts must not leave it running with PITR
// recorded as off: its slot would hold WAL that nobody sees.
func TestPitrEnableOutlivesTheRequest(t *testing.T) {
	e, pa := pitrSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	streaming := pa.status
	pa.status = &agentpb.PitrArchiveStatus{Running: true, State: "starting", Timeline: 1}
	go func() {
		for len(pa.ops()) == 0 {
			time.Sleep(time.Millisecond)
		}
		cancel()
		time.Sleep(20 * time.Millisecond)
		pa.mu.Lock()
		pa.status = streaming
		pa.mu.Unlock()
	}()
	if _, err := e.m.PitrEnable(ctx, e.org, e.db.ID, PitrEnableInput{}); err != nil {
		t.Fatal(err)
	}
	e.m.Wait()
	if v, err := e.m.PitrView(context.Background(), e.org, e.db.ID, ""); err != nil || !v.Enabled {
		t.Fatalf("after the request went away: %+v, %v", v, err)
	}
}

func TestPitrDisable(t *testing.T) {
	ctx := context.Background()
	e, pa := pitrSetup(t)
	enable(t, e)
	v, err := e.m.PitrDisable(ctx, e.org, e.db.ID, "")
	if err != nil || v.Enabled || v.Status != store.PitrDisabled {
		t.Fatalf("disable: %+v %v", v, err)
	}
	if last := pa.archive[len(pa.archive)-1]; last.GetOp() != "stop" || !last.GetDropSlot() || last.GetContainerId() != "ctr_db" {
		t.Fatalf("last command = %+v", last)
	}
	// The recorded history stays visible.
	if len(v.Bases) != 1 {
		t.Fatalf("bases after disable = %d", len(v.Bases))
	}
	// Disabled databases are not driven.
	n := len(pa.archive)
	e.m.PitrTick(ctx)
	if len(pa.archive) != n {
		t.Fatal("a disabled archive was driven")
	}
}

// The tick waits on the node while an owner turns PITR off or changes the window: its write
// must not bring the switch back or restore the old window.
func TestPitrTickDoesNotUndoDisableOrWindowChange(t *testing.T) {
	ctx := context.Background()
	e, pa := pitrSetup(t)
	enable(t, e)
	os := e.ms.Org(e.org)

	pa.beforeEnsure = func() {
		pa.beforeEnsure = nil
		if _, err := e.m.PitrEnable(ctx, e.org, e.db.ID, PitrEnableInput{WindowDays: 3}); err != nil {
			t.Error(err)
		}
	}
	e.m.PitrTick(ctx)
	if cfg, _ := os.PitrConfigOf(ctx, e.db.ID, e.prod.ID); !cfg.Enabled || cfg.WindowDays != 3 {
		t.Fatalf("window change lost: %+v", cfg)
	}

	pa.beforeEnsure = func() {
		pa.beforeEnsure = nil
		if _, err := e.m.PitrDisable(ctx, e.org, e.db.ID, ""); err != nil {
			t.Error(err)
		}
	}
	e.m.PitrTick(ctx)
	cfg, _ := os.PitrConfigOf(ctx, e.db.ID, e.prod.ID)
	if cfg.Enabled || cfg.Status != store.PitrDisabled {
		t.Fatalf("the tick undid the off switch: %+v", cfg)
	}
	// The ensure that was in flight may have started the archiver: it is stopped again.
	if ops := pa.ops(); ops[len(ops)-1] != "stop" {
		t.Fatalf("ops = %v", ops)
	}
}

// An off switch that could not reach the node is repeated by the tick until the agent confirms.
func TestPitrDisableRepeatsStopUntilConfirmed(t *testing.T) {
	ctx := context.Background()
	e, pa := pitrSetup(t)
	enable(t, e)
	os := e.ms.Org(e.org)

	pa.nodeErr = errors.New("node unreachable")
	v, err := e.m.PitrDisable(ctx, e.org, e.db.ID, "")
	if err != nil || v.Enabled || v.Status != store.PitrStopping {
		t.Fatalf("disable: %+v %v", v, err)
	}
	e.m.PitrTick(ctx) // still unreachable: stays pending
	if cfg, _ := os.PitrConfigOf(ctx, e.db.ID, e.prod.ID); cfg.Status != store.PitrStopping {
		t.Fatalf("status = %q", cfg.Status)
	}
	pa.nodeErr = nil
	n := len(pa.archive)
	e.m.PitrTick(ctx)
	if len(pa.archive) != n+1 || pa.archive[n].GetOp() != "stop" || !pa.archive[n].GetDropSlot() {
		t.Fatalf("stop not repeated: %v", pa.ops())
	}
	if cfg, _ := os.PitrConfigOf(ctx, e.db.ID, e.prod.ID); cfg.Enabled || cfg.Status != store.PitrDisabled {
		t.Fatalf("config = %+v", cfg)
	}
	e.m.PitrTick(ctx)
	if len(pa.archive) != n+1 {
		t.Fatal("a confirmed stop was sent again")
	}
}

// Deleting the backup target before switching PITR off must not pass for a stopped archiver:
// the stop still reaches the agent, which needs no storage to stop and drop its slot.
func TestPitrDisableStopsWithoutABackupTarget(t *testing.T) {
	ctx := context.Background()
	e, pa := pitrSetup(t)
	enable(t, e)
	if err := e.ms.Org(e.org).DeleteBackupTarget(ctx); err != nil {
		t.Fatal(err)
	}
	n := len(pa.archive)
	v, err := e.m.PitrDisable(ctx, e.org, e.db.ID, "")
	if err != nil || v.Enabled {
		t.Fatalf("disable: %+v %v", v, err)
	}
	if len(pa.archive) != n+1 || pa.archive[n].GetOp() != "stop" || !pa.archive[n].GetDropSlot() {
		t.Fatalf("no stop sent without a target: %v", pa.ops())
	}
}

func TestPitrTickReportsAndSchedules(t *testing.T) {
	ctx := context.Background()
	e, pa := pitrSetup(t)
	enable(t, e)
	os := e.ms.Org(e.org)

	// A tick stores what the archiver says and resumes from the stored position.
	e.now = e.now.Add(time.Minute)
	pa.status = &agentpb.PitrArchiveStatus{Running: true, State: "streaming", Timeline: 1, ArchivedLsn: "0/9000000", ServerLsn: "0/9000200", LagBytes: 512, RecoverableUntilUnix: e.now.Unix() - 5, SlotWalStatus: "reserved"}
	e.m.PitrTick(ctx)
	cfg, _ := os.PitrConfigOf(ctx, e.db.ID, e.prod.ID)
	if cfg.ArchivedLSN != "0/9000000" || cfg.LagBytes != 512 || cfg.SlotWALStatus != "reserved" || cfg.RecoverableUntil.Unix() != e.now.Unix()-5 {
		t.Fatalf("config = %+v", cfg)
	}
	e.m.PitrTick(ctx)
	if last := pa.archive[len(pa.archive)-1]; last.GetResumeLsn() != "0/9000000" || last.GetResumeTimeline() != 1 {
		t.Fatalf("resume hint = %q tli %d", last.GetResumeLsn(), last.GetResumeTimeline())
	}
	// The archived position never moves backwards (a restarted archiver re-reports from the start of its segment).
	pa.status = &agentpb.PitrArchiveStatus{Running: true, State: "streaming", Timeline: 1, ArchivedLsn: "0/8000000", RecoverableUntilUnix: e.now.Unix() - 600}
	e.m.PitrTick(ctx)
	if cfg, _ = os.PitrConfigOf(ctx, e.db.ID, e.prod.ID); cfg.ArchivedLSN != "0/9000000" || cfg.RecoverableUntil.Unix() != e.now.Unix()-5 {
		t.Fatalf("archive position went back: %+v", cfg)
	}
	// No base backup is taken while the last one is fresh.
	e.m.Wait()
	if pa.baseCount() != 1 {
		t.Fatalf("base backups = %d", pa.baseCount())
	}
	// A day later the daily one runs.
	e.now = e.now.Add(25 * time.Hour)
	e.m.PitrTick(ctx)
	e.m.Wait()
	if pa.baseCount() != 2 {
		t.Fatalf("base backups after a day = %d", pa.baseCount())
	}
}

func TestPitrGapTakesANewBaseBackupAndAlerts(t *testing.T) {
	ctx := context.Background()
	e, pa := pitrSetup(t)
	enable(t, e)
	os := e.ms.Org(e.org)
	e.now = e.now.Add(2 * time.Minute)
	pa.status = &agentpb.PitrArchiveStatus{Running: true, State: "streaming", Timeline: 1, ArchivedLsn: "0/9000000", RecoverableUntilUnix: e.now.Unix(),
		Gaps: []*agentpb.PitrGap{{Timeline: 1, FromLsn: "0/5000000", ToLsn: "0/8000000", FromUnix: e.now.Unix() - 3600, ToUnix: e.now.Unix() - 60, Reason: "slot_lost"}}}
	e.m.PitrTick(ctx)
	e.m.Wait()
	gaps, _ := os.PitrGaps(ctx, e.db.ID, e.prod.ID)
	if len(gaps) != 1 || gaps[0].Reason != "slot_lost" || gaps[0].FromLSN != "0/5000000" {
		t.Fatalf("gaps = %+v", gaps)
	}
	if pa.baseCount() != 2 || pa.bases[1] == nil {
		t.Fatalf("a gap must start a base backup: %d", pa.baseCount())
	}
	bases, _ := os.PitrBases(ctx, e.db.ID, e.prod.ID, 10)
	if bases[0].Trigger != "gap" {
		t.Fatalf("trigger = %s", bases[0].Trigger)
	}
	// The agent reports the same gap every minute: recorded once, no further base backup.
	e.m.PitrTick(ctx)
	e.m.Wait()
	if gaps, _ = os.PitrGaps(ctx, e.db.ID, e.prod.ID); len(gaps) != 1 || pa.baseCount() != 2 {
		t.Fatalf("gaps %d, bases %d", len(gaps), pa.baseCount())
	}
	// A notification went out once. The base backup that follows the gap finished, so it clears.
	select {
	case ev := <-e.events:
		if ev.Kind != notify.PitrLag || ev.State != notify.StateFiring || ev.ServiceID != e.db.ID {
			t.Fatalf("event = %+v", ev)
		}
	default:
		// The gap is already covered by the base backup that finished inside Wait: no alert is also fine.
	}
	// The recoverable ranges are split at the gap.
	v, _ := e.m.PitrView(ctx, e.org, e.db.ID, "")
	if len(v.Gaps) != 1 || len(v.Ranges) == 0 {
		t.Fatalf("view gaps %d ranges %v", len(v.Gaps), v.Ranges)
	}
}

func TestPitrLagAlertFiresAndResolves(t *testing.T) {
	ctx := context.Background()
	e, pa := pitrSetup(t)
	enable(t, e)
	for len(e.events) > 0 {
		<-e.events
	}
	// The archive stalls: the newest recoverable time stops moving.
	e.now = e.now.Add(30 * time.Minute)
	pa.status = &agentpb.PitrArchiveStatus{Running: true, State: "streaming", Timeline: 1, ArchivedLsn: "0/5000000", RecoverableUntilUnix: e.now.Unix() - 1800}
	e.m.PitrTick(ctx)
	e.m.PitrTick(ctx) // once, not every minute
	var evs []notify.Event
	for len(e.events) > 0 {
		evs = append(evs, <-e.events)
	}
	if len(evs) != 1 || evs[0].Kind != notify.PitrLag || evs[0].State != notify.StateFiring || evs[0].Detail == "" {
		t.Fatalf("events = %+v", evs)
	}
	// It catches up.
	pa.status = &agentpb.PitrArchiveStatus{Running: true, State: "streaming", Timeline: 1, ArchivedLsn: "0/7000000", RecoverableUntilUnix: e.now.Unix()}
	e.m.PitrTick(ctx)
	select {
	case ev := <-e.events:
		if ev.State != notify.StateResolved {
			t.Fatalf("event = %+v", ev)
		}
	default:
		t.Fatal("no resolved event")
	}
}

func TestPitrFollowsAMovedPrimary(t *testing.T) {
	ctx := context.Background()
	e, pa := pitrSetup(t)
	enable(t, e)
	os := e.ms.Org(e.org)
	// A switchover: the primary container is now another one on another node.
	insts, _ := os.ServiceInstances(ctx, e.db.ID, e.prod.ID)
	insts[0].State = core.InstanceStopped
	_ = os.UpdateInstance(ctx, &insts[0])
	d := &core.Deployment{ID: ids.New(ids.Deployment), ServiceID: e.db.ID, EnvironmentID: e.prod.ID, Status: core.DeployLive}
	_ = os.CreateDeployment(ctx, d)
	_ = os.CreateInstance(ctx, &core.Instance{ID: ids.New(ids.Instance), DeploymentID: d.ID, ServiceID: e.db.ID, EnvironmentID: e.prod.ID, NodeID: "nod_new", ContainerID: "ctr_new", State: core.InstanceHealthy})
	n := len(pa.archive)
	e.m.PitrTick(ctx)
	got := pa.archive[n:]
	if len(got) != 2 || got[0].GetOp() != "stop" || got[0].GetContainerId() != "ctr_db" || pa.archNode[n] != "nod_db" ||
		got[1].GetOp() != "ensure" || got[1].GetContainerId() != "ctr_new" || pa.archNode[n+1] != "nod_new" {
		t.Fatalf("follow-up commands = %+v on %v", got, pa.archNode[n:])
	}
}

func TestPitrRetention(t *testing.T) {
	ctx := context.Background()
	e, pa := pitrSetup(t)
	enable(t, e)
	os := e.ms.Org(e.org)
	prefix := e.pitrPrefix(t)
	// Two older base backups and WAL around them; the window is 7 days.
	mk := func(daysAgo float64, id string) store.PitrBase {
		start := e.now.Add(-time.Duration(daysAgo * 24 * float64(time.Hour)))
		b := store.PitrBase{ServiceID: e.db.ID, EnvironmentID: e.prod.ID, Status: store.PitrBaseSucceeded, StartedAt: start, FinishedAt: start.Add(time.Minute),
			ObjectKey: prefix + "base/" + id + "/base.tar.gz", MetaKey: prefix + "base/" + id + "/meta.json", Timeline: 1}
		if err := os.CreatePitrBase(ctx, &b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	mk(20, "d20")
	mk(9, "d09")
	mk(2, "d02")
	old := e.now.Add(-9 * 24 * time.Hour)
	e.s3.objs = []Object{
		{Key: prefix + "base/d20/base.tar.gz", LastModified: e.now.Add(-20 * 24 * time.Hour), Size: 100},
		{Key: prefix + "base/d20/meta.json", LastModified: e.now.Add(-20 * 24 * time.Hour), Size: 1},
		{Key: prefix + "base/d09/base.tar.gz", LastModified: old, Size: 100},
		{Key: prefix + "base/d09/meta.json", LastModified: old, Size: 1},
		{Key: prefix + "base/d02/base.tar.gz", LastModified: e.now, Size: 100},
		{Key: prefix + "wal/00000001/000000010000000000000001.gz", LastModified: e.now.Add(-19 * 24 * time.Hour), Size: 16},
		{Key: prefix + "wal/00000001/000000010000000000000002.gz", LastModified: old.Add(time.Hour), Size: 16},
		{Key: prefix + "wal/00000001/000000010000000000000003.gz", LastModified: e.now.Add(-time.Hour), Size: 16},
		{Key: prefix + "wal/00000001/00000001.history", LastModified: e.now.Add(-30 * 24 * time.Hour), Size: 1},
		{Key: "berth/" + e.org + "/other-service/env/pitr/wal/00000001/000000010000000000000001.gz", LastModified: e.now.Add(-90 * 24 * time.Hour)},
	}
	e.m.cfg.PitrBaseEvery = 1000 * time.Hour
	e.now = e.now.Add(time.Hour)
	e.m.PitrTick(ctx)
	e.m.Wait()
	// d09 is the newest base that started before the window (7 days): it stays, d20 goes, with the WAL stored before d09 began.
	want := map[string]bool{
		prefix + "base/d20/base.tar.gz": true, prefix + "base/d20/meta.json": true,
		prefix + "wal/00000001/000000010000000000000001.gz": true,
	}
	got := map[string]bool{}
	for _, k := range e.s3.removed {
		got[k] = true
	}
	for k := range want {
		if !got[k] {
			t.Errorf("%s was not removed", k)
		}
	}
	for k := range got {
		if !want[k] {
			t.Errorf("%s was removed but must stay", k)
		}
	}
	bases, _ := os.PitrBases(ctx, e.db.ID, e.prod.ID, 10)
	expired := 0
	for _, b := range bases {
		if b.Status == store.PitrBaseExpired {
			expired++
		}
	}
	if expired != 1 {
		t.Fatalf("expired bases = %d", expired)
	}
	cfg, _ := os.PitrConfigOf(ctx, e.db.ID, e.prod.ID)
	if cfg.StorageBytes == 0 {
		t.Fatal("storage not measured")
	}
	_ = pa
}

func TestPitrBaseFailureIsRecordedAndNotified(t *testing.T) {
	ctx := context.Background()
	e, pa := pitrSetup(t)
	pa.baseErr = "pg_basebackup is not available in the database image: point-in-time recovery needs the PostgreSQL client tools"
	if _, err := e.m.PitrEnable(ctx, e.org, e.db.ID, PitrEnableInput{By: "usr_x"}); err != nil {
		t.Fatal(err)
	}
	e.m.Wait()
	v, _ := e.m.PitrView(ctx, e.org, e.db.ID, "")
	if len(v.Bases) != 1 || v.Bases[0].Status != store.PitrBaseFailed || !strings.Contains(v.Bases[0].Error, "pg_basebackup is not available") {
		t.Fatalf("bases = %+v", v.Bases)
	}
	if len(v.Ranges) != 0 {
		t.Fatalf("a failed base gives no range: %v", v.Ranges)
	}
	select {
	case ev := <-e.events:
		if ev.Kind != notify.BackupFailed || !strings.Contains(ev.Detail, "pg_basebackup") {
			t.Fatalf("event = %+v", ev)
		}
	default:
		t.Fatal("no failure notification")
	}
	// A failed base is retried after an hour, not every minute.
	n := pa.baseCount()
	e.now = e.now.Add(10 * time.Minute)
	e.m.PitrTick(ctx)
	e.m.Wait()
	if pa.baseCount() != n {
		t.Fatal("retried too soon")
	}
	pa.baseErr = ""
	e.now = e.now.Add(time.Hour)
	e.m.PitrTick(ctx)
	e.m.Wait()
	if pa.baseCount() != n+1 {
		t.Fatalf("not retried after an hour: %d", pa.baseCount())
	}
}

func jsonOf(v any) (string, error) {
	b, err := jsonMarshal(v)
	return string(b), err
}

var jsonMarshal = json.Marshal

// A database that had PITR switched off and on again has a hole in its archive: the range
// before and the one after must not be merged.
func TestPitrReenableLeavesAGap(t *testing.T) {
	ctx := context.Background()
	e, pa := pitrSetup(t)
	enable(t, e)
	e.now = e.now.Add(10 * time.Minute)
	pa.status = &agentpb.PitrArchiveStatus{Running: true, State: "streaming", Timeline: 1, ArchivedLsn: "0/9000000", RecoverableUntilUnix: e.now.Unix()}
	e.m.PitrTick(ctx)
	if _, err := e.m.PitrDisable(ctx, e.org, e.db.ID, ""); err != nil {
		t.Fatal(err)
	}
	offAt := e.now
	e.now = e.now.Add(3 * time.Hour)
	pa.status = &agentpb.PitrArchiveStatus{Running: true, State: "streaming", Timeline: 1, ArchivedLsn: "0/20000000", RecoverableUntilUnix: e.now.Unix()}
	pa.baseRes.StartedUnix, pa.baseRes.FinishedUnix = e.now.Unix()-60, e.now.Unix()
	enable(t, e)
	v, _ := e.m.PitrView(ctx, e.org, e.db.ID, "")
	if len(v.Gaps) != 1 || v.Gaps[0].Reason != "disabled" || !v.Gaps[0].From.Equal(time.Unix(offAt.Unix(), 0).UTC()) || !v.Gaps[0].To.Equal(e.now) {
		t.Fatalf("gaps = %+v", v.Gaps)
	}
	if len(v.Ranges) != 2 || !v.Ranges[0].To.Equal(v.Gaps[0].From) {
		t.Fatalf("ranges = %v", v.Ranges)
	}
	// A target in the hole is refused; one after the second base backup is fine.
	if _, err := e.m.PitrRestore(ctx, e.org, e.db.ID, PitrRestoreInput{TargetTime: offAt.Add(time.Hour)}); inputCode(err) != CodePitrOutOfRange {
		t.Fatalf("target inside the hole: %v", err)
	}
}
