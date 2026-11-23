package api

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/backups"
	"github.com/evumi/berth/internal/panel/databases"
	"github.com/evumi/berth/internal/panel/store"
)

// pitrAgent answers the PITR commands of the API tests like a healthy node.
type pitrAgent struct {
	mu   sync.Mutex
	cmds []*agentpb.PanelMessage
}

func (a *pitrAgent) Send(_ context.Context, _ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	a.mu.Lock()
	a.cmds = append(a.cmds, m)
	a.mu.Unlock()
	now := time.Now()
	switch {
	case m.GetPitrArchive() != nil:
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PitrArchive{PitrArchive: &agentpb.PitrArchiveStatus{Running: true, State: "streaming", Timeline: 1,
			ArchivedLsn: "0/5000000", ServerLsn: "0/5000000", RecoverableUntilUnix: now.Add(time.Hour).Unix()}}}, nil
	case m.GetPitrBaseBackup() != nil:
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_PitrBase{PitrBase: &agentpb.PitrBaseResult{ObjectKey: m.GetPitrBaseBackup().GetObjectKey(),
			SizeBytes: 100, StartLsn: "0/3000028", EndLsn: "0/3000138", Timeline: 1, ServerVersion: "17", StartedUnix: now.Add(-2 * time.Minute).Unix(), FinishedUnix: now.Add(-time.Minute).Unix()}}}, nil
	}
	return &agentpb.CommandResult{Error: "unexpected"}, nil
}

func pitrHarness(t *testing.T) (*harness, *world, *pitrAgent) {
	h := newHarness(t)
	dbs := &databases.Manager{Store: h.db, Secrets: h.box}
	ag := &pitrAgent{}
	h.s.d.P2 = P2Deps{
		Databases: dbs,
		Backups:   backups.New(backups.Config{LookupIP: publicDNS, S3: func(*store.BackupTarget, string) (backups.ObjectStore, error) { return noObjects{}, nil }}, h.db, h.box, dbs, ag, nil),
	}
	return h, setupWorld(t, h), ag
}

func TestPitrAPI(t *testing.T) {
	h, w, ag := pitrHarness(t)
	ctx := context.Background()
	owner := w.owner
	oa := "/orgs/" + w.orgA
	var db databaseView
	owner.must(201, "POST", oa+"/projects/"+w.project+"/services", map[string]any{"name": "main-db", "source": map[string]any{"type": "database", "database_kind": "postgres"}}, &db)
	pitr := oa + "/services/" + db.ID + "/pitr"

	// Off by default; no target and no running database yet.
	var v struct {
		Enabled bool            `json:"enabled"`
		Status  string          `json:"status"`
		Ranges  []backups.Range `json:"ranges"`
	}
	owner.must(200, "GET", pitr, nil, &v)
	if v.Enabled || v.Status != "disabled" || v.Ranges == nil {
		t.Fatalf("initial view = %+v", v)
	}
	if r := owner.do("PUT", pitr, map[string]any{}); r.status != 422 || !strings.Contains(string(r.body), "backup target") {
		t.Fatalf("enable without a target: %d %s", r.status, r.body)
	}
	owner.must(200, "PUT", oa+"/backup-target", map[string]any{"endpoint": "https://s3.example.com", "bucket": "acme-backups", "access_key": "AKIA", "secret_key": "s3-very-secret-key-1234"}, nil)
	if r := owner.do("PUT", pitr, map[string]any{}); r.status != 422 || !strings.Contains(string(r.body), `"code":"pitr_unavailable"`) {
		t.Fatalf("enable of a stopped database: %d %s", r.status, r.body)
	}
	osA := h.db.Org(w.orgA)
	dep := &core.Deployment{ServiceID: db.ID, EnvironmentID: w.prod, Trigger: "manual"}
	must(t, osA.CreateDeployment(ctx, dep))
	must(t, osA.CreateInstance(ctx, &core.Instance{DeploymentID: dep.ID, ServiceID: db.ID, EnvironmentID: w.prod, NodeID: "nod_1", ContainerID: "ctr_1", State: core.InstanceHealthy}))

	// Members run base backups but only owners switch the feature or restore.
	member := h.login("member@example.com", "member password")
	member.must(403, "PUT", pitr, map[string]any{}, nil)
	member.must(403, "DELETE", pitr, nil, nil)
	member.must(403, "POST", pitr+"/restore", map[string]any{"target_time": time.Now().Format(time.RFC3339)}, nil)
	member.must(200, "GET", pitr, nil, nil)

	r := owner.must(200, "PUT", pitr, map[string]any{"window_days": 3}, &v)
	if !v.Enabled || v.Status != "streaming" {
		t.Fatalf("enabled view = %s", r.body)
	}
	for _, secret := range []string{"s3-very-secret-key", "AKIA"} {
		if strings.Contains(string(r.body), secret) {
			t.Fatalf("the view carries %q: %s", secret, r.body)
		}
	}
	owner.must(422, "PUT", pitr, map[string]any{"window_days": 9999}, nil)
	waitBases(t, h, w, db.ID, 1)
	member.must(201, "POST", pitr+"/base-backups", nil, nil)
	waitBases(t, h, w, db.ID, 2)

	// The restore: a target before the archive's first base backup finished is refused with the ranges.
	rr := owner.do("POST", pitr+"/restore", map[string]any{"target_time": time.Now().Add(-24 * time.Hour).Format(time.RFC3339)})
	if rr.status != 422 || !strings.Contains(string(rr.body), `"code":"pitr_out_of_range"`) {
		t.Fatalf("out of range restore: %d %s", rr.status, rr.body)
	}
	owner.must(422, "POST", pitr+"/restore", map[string]any{"target_time": "yesterday"}, nil)

	// The audit trail holds the actions without values.
	l, err := osA.AuditLog(ctx, 50, store.AuditCursor{})
	must(t, err)
	seen := map[string]bool{}
	for _, e := range l {
		seen[e.Action] = true
	}
	for _, a := range []string{"database.pitr.enable", "database.pitr.base_backup"} {
		if !seen[a] {
			t.Errorf("no audit record %q (have %v)", a, seen)
		}
	}
	owner.must(200, "DELETE", pitr, nil, &v)
	if v.Enabled {
		t.Fatal("still enabled")
	}
	ag.mu.Lock()
	last := ag.cmds[len(ag.cmds)-1].GetPitrArchive()
	ag.mu.Unlock()
	if last.GetOp() != "stop" || !last.GetDropSlot() {
		t.Fatalf("disable did not stop the archiver: %+v", last)
	}

	// Not PostgreSQL: refused with a code.
	var my databaseView
	owner.must(201, "POST", oa+"/projects/"+w.project+"/services", map[string]any{"name": "my", "source": map[string]any{"type": "database", "database_kind": "mysql"}}, &my)
	if r := owner.do("GET", oa+"/services/"+my.ID+"/pitr", nil); r.status != 422 || !strings.Contains(string(r.body), "pitr_unsupported") {
		t.Fatalf("mysql: %d %s", r.status, r.body)
	}
}

func waitBases(t *testing.T, h *harness, w *world, svc string, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		bs, err := h.db.Org(w.orgA).PitrBases(context.Background(), svc, w.prod, 10)
		must(t, err)
		done := 0
		for _, b := range bs {
			if b.Status == store.PitrBaseSucceeded {
				done++
			}
		}
		if done >= n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("base backups did not reach %d", n)
}

// TestPitrCrossOrg: org B's owner uses org A's ids on org B's routes; every call is "not
// found" and nothing of A changes (hard rule 2).
func TestPitrCrossOrg(t *testing.T) {
	h, w, ag := pitrHarness(t)
	ctx := context.Background()
	a := w.owner
	oa := "/orgs/" + w.orgA
	var dbA databaseView
	a.must(201, "POST", oa+"/projects/"+w.project+"/services", map[string]any{"name": "main-db", "source": map[string]any{"type": "database", "database_kind": "postgres"}}, &dbA)
	a.must(200, "PUT", oa+"/backup-target", map[string]any{"endpoint": "https://s3.example.com", "bucket": "acme-backups", "access_key": "AKIA", "secret_key": "s3-very-secret-key-1234"}, nil)
	osA := h.db.Org(w.orgA)
	dep := &core.Deployment{ServiceID: dbA.ID, EnvironmentID: w.prod, Trigger: "manual"}
	must(t, osA.CreateDeployment(ctx, dep))
	must(t, osA.CreateInstance(ctx, &core.Instance{DeploymentID: dep.ID, ServiceID: dbA.ID, EnvironmentID: w.prod, NodeID: "nod_1", ContainerID: "ctr_1", State: core.InstanceHealthy}))
	a.must(200, "PUT", oa+"/services/"+dbA.ID+"/pitr", map[string]any{}, nil)
	waitBases(t, h, w, dbA.ID, 1)
	before := len(ag.cmds)

	h.createUser("b@example.com", "b password!")
	b := h.login("b@example.com", "b password!")
	var orgB core.Org
	b.must(201, "POST", "/orgs", map[string]string{"name": "Bravo"}, &orgB)
	ob := "/orgs/" + orgB.ID
	pa := ob + "/services/" + dbA.ID + "/pitr"
	b.must(404, "GET", pa, nil, nil)
	b.must(404, "PUT", pa, map[string]any{}, nil)
	b.must(404, "DELETE", pa, nil, nil)
	b.must(404, "POST", pa+"/base-backups", nil, nil)
	b.must(404, "POST", pa+"/restore", map[string]any{"target_time": time.Now().Format(time.RFC3339)}, nil)
	b.must(404, "GET", pa+"/restores/prs_whatever", nil, nil)
	// A's environment id on B's own service is not found either.
	var projB struct {
		Project core.Project `json:"project"`
	}
	b.must(201, "POST", ob+"/projects", map[string]string{"name": "B"}, &projB)
	var dbB databaseView
	b.must(201, "POST", ob+"/projects/"+projB.Project.ID+"/services", map[string]any{"name": "pg", "source": map[string]any{"type": "database", "database_kind": "postgres"}}, &dbB)
	b.must(404, "GET", ob+"/services/"+dbB.ID+"/pitr?environment="+w.prod, nil, nil)
	b.must(404, "PUT", ob+"/services/"+dbB.ID+"/pitr", map[string]any{"environment_id": w.prod}, nil)
	// An A restore id on B's own database is not found.
	rs := &store.PitrRestore{SourceServiceID: dbA.ID, SourceEnvironmentID: w.prod, TargetTime: time.Now()}
	must(t, osA.CreatePitrRestore(ctx, rs))
	b.must(404, "GET", ob+"/services/"+dbB.ID+"/pitr/restores/"+rs.ID, nil, nil)
	a.must(404, "GET", oa+"/services/"+w.svc+"/pitr/restores/"+rs.ID, nil, nil) // another service of the same org

	if len(ag.cmds) != before {
		t.Fatalf("org B's calls reached A's node: %d commands", len(ag.cmds)-before)
	}
	var v struct {
		Enabled bool `json:"enabled"`
	}
	a.must(200, "GET", oa+"/services/"+dbA.ID+"/pitr", nil, &v)
	if !v.Enabled {
		t.Fatal("A's configuration changed")
	}
}
