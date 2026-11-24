package capabilities

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/store"
)

// regionalFixture is a project whose Valkey is ready on nodeA (region nrt), with an online
// worker in nrt and in sgp (and a second one in sgp).
func regionalFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	f := setup(t)
	for _, n := range []core.Node{
		{ID: "nodeA", Name: "a", Region: "nrt", Worker: true, Status: core.NodeOnline},
		{ID: "nodeB", Name: "b", Region: "sgp", Worker: true, Status: core.NodeOnline},
		{ID: "nodeC", Name: "c", Region: "sgp", Worker: true, Status: core.NodeOnline},
		{ID: "nodeD", Name: "d", Region: "fra", Worker: true, Status: core.NodeOnline},
	} {
		if err := f.st.System().UpsertNode(ctx, &n); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "kv", true, "", "usr_1"); err != nil {
		t.Fatal(err)
	}
	f.live(t, "nodeA")
	return f
}

// liveCell makes the cell's deployment live on node, like fixture.live does for the home cell.
func (f *fixture) liveCell(t *testing.T, region, node, backend string) {
	t.Helper()
	ctx := context.Background()
	os := f.st.Org("org1")
	c, err := os.ProjectValkeyCell(ctx, "prj1", region)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.CreateInstance(ctx, &core.Instance{ID: "ins_cell_" + region + node, ServiceID: c.ServiceID, EnvironmentID: f.prod.ID, NodeID: node,
		ContainerID: "ctr_" + region + node, BackendAddr: backend, State: core.InstanceHealthy, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	svc, err := os.Service(ctx, c.ServiceID)
	if err != nil {
		t.Fatal(err)
	}
	f.m.DeploymentFinished("org1", core.Deployment{}, *svc, *f.prod, core.DeployLive, "")
	f.m.Wait()
}

func (f *fixture) cell(t *testing.T, region string) *store.ProjectValkeyCell {
	t.Helper()
	c, err := f.st.Org("org1").ProjectValkeyCell(context.Background(), "prj1", region)
	if err != nil {
		t.Fatalf("cell %s: %v", region, err)
	}
	return c
}

func (f *fixture) regional(t *testing.T, regions ...string) *ModeChange {
	t.Helper()
	ch, err := f.m.SetMode(context.Background(), "org1", "prj1", ModeInput{Mode: core.ValkeyRegional, Regions: regions}, "usr_1")
	if err != nil {
		t.Fatalf("SetMode(%v): %v", regions, err)
	}
	return ch
}

func TestSetModeRefusals(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	for _, n := range []core.Node{
		{ID: "nodeA", Name: "a", Region: "nrt", Worker: true, Status: core.NodeOnline},
		{ID: "nodeB", Name: "b", Region: "sgp", Worker: true, Status: core.NodeOnline},
		{ID: "nodeX", Name: "x", Worker: true, Status: core.NodeOnline}, // no region label
		{ID: "nodeOff", Name: "off", Region: "fra", Worker: true, Status: core.NodeOffline},
	} {
		if err := f.st.System().UpsertNode(ctx, &n); err != nil {
			t.Fatal(err)
		}
	}
	regional := func(in ModeInput) error {
		in.Mode = core.ValkeyRegional
		_, err := f.m.SetMode(ctx, "org1", "prj1", in, "usr_1")
		return err
	}
	// Before kv exists, and while its Valkey is not ready.
	if err := regional(ModeInput{Regions: []string{"nrt", "sgp"}}); status(err) != http.StatusConflict {
		t.Fatalf("no KV store: %v", err)
	}
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "kv", true, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := regional(ModeInput{Regions: []string{"nrt", "sgp"}}); status(err) != http.StatusConflict {
		t.Fatalf("not ready: %v", err)
	}
	pv := f.live(t, "nodeA")

	tests := []struct {
		name   string
		org    string
		in     ModeInput
		status int
		field  string
	}{
		{"unknown mode", "org1", ModeInput{Mode: "global"}, 422, "mode"},
		{"one region", "org1", ModeInput{Mode: core.ValkeyRegional, Regions: []string{"nrt"}}, 422, "regions"},
		{"repeats collapse to one", "org1", ModeInput{Mode: core.ValkeyRegional, Regions: []string{"nrt", "nrt"}}, 422, "regions"},
		{"five regions", "org1", ModeInput{Mode: core.ValkeyRegional, Regions: []string{"a", "b", "c", "d", "nrt"}}, 422, "regions"},
		{"malformed region", "org1", ModeInput{Mode: core.ValkeyRegional, Regions: []string{"nrt", "Not A Region"}}, 422, "regions"},
		{"members", "org1", ModeInput{Mode: core.ValkeyRegional, Regions: []string{"nrt", "sgp"}, MembersPerCell: 2}, 422, "members_per_cell"},
		{"home region missing", "org1", ModeInput{Mode: core.ValkeyRegional, Regions: []string{"sgp", "fra"}}, 409, ""},
		{"region without a worker", "org1", ModeInput{Mode: core.ValkeyRegional, Regions: []string{"nrt", "fra"}}, 409, ""},
		{"another org's project", "org2", ModeInput{Mode: core.ValkeyRegional, Regions: []string{"nrt", "sgp"}}, 404, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := f.m.SetMode(ctx, tt.org, "prj1", tt.in, "usr_1")
			if tt.org == "org2" {
				if !errors.Is(err, core.ErrNotFound) {
					t.Fatalf("err = %v, want not found", err)
				}
				return
			}
			var ce *Error
			if !errors.As(err, &ce) || ce.Status != tt.status || ce.Field != tt.field {
				t.Fatalf("err = %v, want status %d field %q", err, tt.status, tt.field)
			}
		})
	}
	// Nothing was created or changed by any refusal.
	os := f.st.Org("org1")
	if cells, _ := os.ProjectValkeyCells(ctx, "prj1"); len(cells) != 0 {
		t.Fatalf("cells after refusals: %+v", cells)
	}
	if got, _ := os.ProjectValkey(ctx, "prj1"); got.Mode != core.ValkeySingle || got.ServiceID != pv.ServiceID {
		t.Fatalf("row changed: %+v", got)
	}

	// The panel can turn regional mode off.
	f.m.MaxRegions = 1
	if err := regional(ModeInput{Regions: []string{"nrt", "sgp"}}); status(err) != http.StatusConflict {
		t.Fatalf("regional off: %v", err)
	}
	f.m.MaxRegions = 2
	if err := regional(ModeInput{Regions: []string{"nrt", "sgp", "fra"}}); status(err) != http.StatusUnprocessableEntity {
		t.Fatalf("over the panel's limit: %v", err)
	}
}

// A home node without a region label cannot make the project regional: the home cell's region
// is where its node is.
func TestHomeNodeWithoutRegion(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	for _, n := range []core.Node{
		{ID: "nodeX", Name: "x", Worker: true, Status: core.NodeOnline},
		{ID: "nodeB", Name: "b", Region: "sgp", Worker: true, Status: core.NodeOnline},
		{ID: "nodeC", Name: "c", Region: "fra", Worker: true, Status: core.NodeOnline},
	} {
		if err := f.st.System().UpsertNode(ctx, &n); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "kv", true, "", ""); err != nil {
		t.Fatal(err)
	}
	f.live(t, "nodeX")
	_, err := f.m.SetMode(ctx, "org1", "prj1", ModeInput{Mode: core.ValkeyRegional, Regions: []string{"sgp", "fra"}}, "usr_1")
	if status(err) != http.StatusConflict || !strings.Contains(err.Error(), "region label") {
		t.Fatalf("unlabelled home node: %v", err)
	}
	if v, err := f.m.Get(ctx, "org1", "prj1"); err != nil || v.Valkey.HomeRegion != "" || v.Valkey.Cells[0].Region != "" {
		t.Fatalf("an unlabelled node has no region to show: %+v %v", v.Valkey, err)
	}
}

func TestRegionalCellLifecycle(t *testing.T) {
	ctx := context.Background()
	f := regionalFixture(t)
	os := f.st.Org("org1")
	home, _ := os.ProjectValkey(ctx, "prj1")
	kicks := f.kick.n

	ch := f.regional(t, "nrt", "sgp")
	if ch.Mode != core.ValkeyRegional || ch.Previous != core.ValkeySingle || ch.HomeRegion != "nrt" || !slices.Equal(ch.Added, []string{"sgp"}) || len(ch.Removed) != 0 {
		t.Fatalf("change %+v", ch)
	}
	if f.kick.n != kicks+1 {
		t.Fatalf("the orchestrator was kicked %d times", f.kick.n-kicks)
	}
	pv, _ := os.ProjectValkey(ctx, "prj1")
	if pv.Mode != core.ValkeyRegional || pv.HomeRegion != "nrt" || !slices.Equal(pv.Regions, []string{"nrt", "sgp"}) || pv.ServiceID != home.ServiceID || pv.Status != store.ValkeyReady {
		t.Fatalf("home row %+v", pv)
	}
	cell := f.cell(t, "sgp")
	if cell.Status != store.ValkeyProvisioning || cell.MemoryLimitMB != pv.MemoryLimitMB || cell.ServiceID == pv.ServiceID {
		t.Fatalf("cell %+v", cell)
	}
	svc, err := os.Service(ctx, cell.ServiceID)
	if err != nil {
		t.Fatal(err)
	}
	// The cell is a hidden Valkey service pinned to its region, like the home one otherwise.
	if svc.Platform != core.PlatformValkey || !slices.Equal(svc.DeploymentRegions, []string{"sgp"}) || svc.Replicas != 1 || !svc.Stateful ||
		svc.Source.Image != Image || svc.Public || len(svc.Volumes) != 1 || !strings.Contains(strings.Join(svc.Command, " "), "--maxmemory 64mb") {
		t.Fatalf("cell service %+v", svc)
	}
	if hs, _ := os.Service(ctx, pv.ServiceID); len(hs.DeploymentRegions) != 0 {
		t.Fatalf("the home service was pinned: %v", hs.DeploymentRegions)
	}
	if ds, _ := os.Deployments(ctx, svc.ID, f.prod.ID, 5); len(ds) != 1 || ds[0].Status != core.DeployQueued {
		t.Fatalf("cell deployments %+v", ds)
	}

	// Idempotent: the same regions create nothing more.
	f.regional(t, "nrt", "sgp")
	if cells, _ := os.ProjectValkeyCells(ctx, "prj1"); len(cells) != 1 {
		t.Fatalf("cells after repeating %+v", cells)
	}

	// The view lists the home cell first, then the new one provisioning.
	v, err := f.m.Get(ctx, "org1", "prj1")
	if err != nil {
		t.Fatal(err)
	}
	if v.Valkey.Mode != core.ValkeyRegional || v.Valkey.HomeRegion != "nrt" || len(v.Valkey.Cells) != 2 ||
		!v.Valkey.Cells[0].Home || v.Valkey.Cells[0].Region != "nrt" || v.Valkey.Cells[0].Status != store.ValkeyReady ||
		v.Valkey.Cells[1].Home || v.Valkey.Cells[1].Region != "sgp" || v.Valkey.Cells[1].Status != store.ValkeyProvisioning || v.Valkey.Cells[1].Members != 1 {
		t.Fatalf("view %+v", v.Valkey)
	}

	// The cell deployment goes live: the production user is applied there, the preview's is not,
	// and the cell is ready while the home cell is untouched.
	f.liveCell(t, "sgp", "nodeB", "100.64.0.5:31000")
	if c := f.cell(t, "sgp"); c.Status != store.ValkeyReady || c.Error != "" {
		t.Fatalf("cell after deployment %+v", c)
	}
	prodUser := UserName(f.prod.ID)
	// All previews share one capability scope and one user (CAPABILITY-SCOPES.md).
	previewUser, err := os.ValkeyUser(ctx, "env_resources_prj1")
	if err != nil {
		t.Fatal(err)
	}
	setUsers := func(node string) map[string][]string {
		out := map[string][]string{}
		for _, c := range f.agents.commands(node) {
			if c[0] == "ACL" && c[1] == "SETUSER" {
				out[c[2]] = c[3:]
			}
		}
		return out
	}
	if cu := setUsers("nodeB"); cu[prodUser] == nil || cu[previewUser.Username] != nil {
		t.Fatalf("users on the sgp cell: %v", cu)
	}
	if hu := setUsers("nodeA"); hu[prodUser] == nil || hu[previewUser.Username] == nil {
		t.Fatalf("users on the home cell: %v", hu)
	}
	// The same password in both cells: the rules carry its hash, which is the same.
	prodHash := func(node string) string {
		for _, r := range setUsers(node)[prodUser] {
			if strings.HasPrefix(r, "#") {
				return r
			}
		}
		return ""
	}
	if a, b := prodHash("nodeA"), prodHash("nodeB"); a == "" || a != b {
		t.Fatalf("password hashes differ across cells: %q vs %q", a, b)
	}

	// Reconcile records memory per cell.
	f.m.Reconcile(ctx)
	if c := f.cell(t, "sgp"); c.UsedBytes != 4242 {
		t.Fatalf("cell used bytes %d", c.UsedBytes)
	}
	if h, _ := os.ProjectValkey(ctx, "prj1"); h.UsedBytes != 4242 {
		t.Fatalf("home used bytes %d", h.UsedBytes)
	}
	if v, _ := f.m.Get(ctx, "org1", "prj1"); v.Valkey.Cells[1].UsedBytes != 4242 || len(v.Valkey.Cells[1].NodeIDs) != 0 {
		t.Fatalf("cell view %+v", v.Valkey.Cells[1])
	}
}

func TestCellFailureIsIsolatedAndRetried(t *testing.T) {
	ctx := context.Background()
	f := regionalFixture(t)
	os := f.st.Org("org1")
	f.regional(t, "nrt", "sgp")
	cell := f.cell(t, "sgp")
	svc, _ := os.Service(ctx, cell.ServiceID)

	// The cell's deployment fails: only the cell is failed, the home cell stays ready.
	f.m.DeploymentFinished("org1", core.Deployment{}, *svc, *f.prod, core.DeployFailed, "no room on the node")
	f.m.Wait()
	if c := f.cell(t, "sgp"); c.Status != store.ValkeyFailed || c.Error != "no room on the node" {
		t.Fatalf("cell %+v", c)
	}
	if h, _ := os.ProjectValkey(ctx, "prj1"); h.Status != store.ValkeyReady {
		t.Fatalf("the home cell followed: %s", h.Status)
	}
	// A reconcile pass does not drag the home cell down either, and keeps the failure visible.
	f.m.Reconcile(ctx)
	if h, _ := os.ProjectValkey(ctx, "prj1"); h.Status != store.ValkeyReady {
		t.Fatalf("reconcile failed the home cell: %s", h.Status)
	}
	if c := f.cell(t, "sgp"); c.Status != store.ValkeyFailed {
		t.Fatalf("cell after reconcile %+v", c)
	}

	// Retrying (the same call) queues a deployment and goes back to provisioning.
	kicks := f.kick.n
	f.regional(t, "nrt", "sgp")
	if c := f.cell(t, "sgp"); c.Status != store.ValkeyProvisioning || c.Error != "" || c.ServiceID != cell.ServiceID {
		t.Fatalf("cell after retry %+v", c)
	}
	ds, _ := os.Deployments(ctx, cell.ServiceID, f.prod.ID, 10)
	queued := 0
	for _, d := range ds {
		if d.Status == core.DeployQueued {
			queued++
		}
	}
	if queued != 1 || f.kick.n <= kicks {
		t.Fatalf("queued %d kicks %d->%d", queued, kicks, f.kick.n)
	}
	// "Turn it on again" retries a failed cell too.
	f.m.DeploymentFinished("org1", core.Deployment{}, *svc, *f.prod, core.DeployFailed, "again")
	f.m.Wait()
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "queues", true, "", "usr_1"); err != nil {
		t.Fatal(err)
	}
	if c := f.cell(t, "sgp"); c.Status != store.ValkeyProvisioning {
		t.Fatalf("cell after enabling a capability %+v", c)
	}

	// A cell that loses its instance after being ready fails alone.
	f.liveCell(t, "sgp", "nodeB", "100.64.0.5:31000")
	if c := f.cell(t, "sgp"); c.Status != store.ValkeyReady {
		t.Fatalf("cell %+v", c)
	}
	ds, _ = os.Deployments(ctx, cell.ServiceID, f.prod.ID, 10)
	for _, d := range ds {
		if !d.Status.Terminal() {
			if err := os.UpdateDeploymentStatus(ctx, d.ID, d.Status, core.DeployCancelled, "test", time.Now()); err != nil {
				t.Fatal(err)
			}
		}
	}
	insts, _ := os.ServiceInstances(ctx, cell.ServiceID, f.prod.ID)
	for _, i := range insts {
		if err := os.UpdateInstanceRouting(ctx, i.ID, core.InstanceHealthy, core.InstanceStopped, 0); err != nil {
			t.Fatal(err)
		}
	}
	f.m.Reconcile(ctx)
	if c := f.cell(t, "sgp"); c.Status != store.ValkeyFailed || !strings.Contains(c.Error, "no healthy instance") {
		t.Fatalf("cell without an instance %+v", c)
	}
	if h, _ := os.ProjectValkey(ctx, "prj1"); h.Status != store.ValkeyReady {
		t.Fatalf("home %s", h.Status)
	}
}

func TestRegionalRoundTrip(t *testing.T) {
	ctx := context.Background()
	f := regionalFixture(t)
	os := f.st.Org("org1")
	f.regional(t, "nrt", "sgp", "fra")
	f.liveCell(t, "sgp", "nodeB", "100.64.0.5:31000")
	f.liveCell(t, "fra", "nodeD", "100.64.0.6:31000")
	sgp, fra := f.cell(t, "sgp"), f.cell(t, "fra")
	if cells, _ := os.ProjectValkeyCells(ctx, "prj1"); len(cells) != 2 || cells[0].Region != "fra" || cells[1].Region != "sgp" {
		t.Fatalf("cells %+v", cells)
	}

	// Dropping a region needs the project's name; nothing changes without it.
	_, err := f.m.SetMode(ctx, "org1", "prj1", ModeInput{Mode: core.ValkeyRegional, Regions: []string{"nrt", "sgp"}}, "usr_1")
	if status(err) != http.StatusUnprocessableEntity || !errors.Is(err, errConfirmCells) && !strings.Contains(err.Error(), "confirm") {
		t.Fatalf("no confirmation: %v", err)
	}
	if c := f.cell(t, "fra"); c.Status != store.ValkeyReady {
		t.Fatalf("cell dropped without confirmation: %+v", c)
	}
	ch, err := f.m.SetMode(ctx, "org1", "prj1", ModeInput{Mode: core.ValkeyRegional, Regions: []string{"nrt", "sgp"}, Confirm: "shop"}, "usr_1")
	if err != nil || !slices.Equal(ch.Removed, []string{"fra"}) {
		t.Fatalf("drop fra: %+v %v", ch, err)
	}
	f.m.Wait()
	if _, err := os.ProjectValkeyCell(ctx, "prj1", "fra"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("the fra cell row stays: %v", err)
	}
	if !slices.Contains(f.td.deleted, fra.ServiceID) || slices.Contains(f.td.deleted, sgp.ServiceID) {
		t.Fatalf("deleted services %v", f.td.deleted)
	}
	if pv, _ := os.ProjectValkey(ctx, "prj1"); !slices.Equal(pv.Regions, []string{"nrt", "sgp"}) {
		t.Fatalf("regions %v", pv.Regions)
	}

	// Back to single: the project's name is required, then every cell goes and the mode flips
	// first so agents are sent the home backend before a cell disappears.
	if _, err := f.m.SetMode(ctx, "org1", "prj1", ModeInput{Mode: core.ValkeySingle}, "usr_1"); status(err) != http.StatusUnprocessableEntity {
		t.Fatalf("single without confirmation: %v", err)
	}
	if _, err := f.m.SetMode(ctx, "org1", "prj1", ModeInput{Mode: core.ValkeySingle, Confirm: "wrong"}, "usr_1"); status(err) != http.StatusUnprocessableEntity {
		t.Fatalf("single with the wrong name: %v", err)
	}
	f.push.mu.Lock()
	pushed := len(f.push.envs)
	f.push.mu.Unlock()
	ch, err = f.m.SetMode(ctx, "org1", "prj1", ModeInput{Mode: core.ValkeySingle, Confirm: "shop"}, "usr_1")
	if err != nil || ch.Mode != core.ValkeySingle || ch.Previous != core.ValkeyRegional || !slices.Equal(ch.Removed, []string{"sgp"}) {
		t.Fatalf("to single: %+v %v", ch, err)
	}
	f.m.Wait()
	f.push.mu.Lock()
	if len(f.push.envs) <= pushed {
		t.Fatal("agents were not told about the mode change")
	}
	f.push.mu.Unlock()
	pv, _ := os.ProjectValkey(ctx, "prj1")
	if pv.Mode != core.ValkeySingle || len(pv.Regions) != 0 || pv.HomeRegion != "nrt" || pv.Status != store.ValkeyReady {
		t.Fatalf("home after single %+v", pv)
	}
	if cells, _ := os.ProjectValkeyCells(ctx, "prj1"); len(cells) != 0 {
		t.Fatalf("cells remain: %+v", cells)
	}
	if !slices.Contains(f.td.deleted, sgp.ServiceID) {
		t.Fatalf("deleted services %v", f.td.deleted)
	}
	if _, err := os.Service(ctx, sgp.ServiceID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("the sgp service remains: %v", err)
	}
	// Idempotent once single.
	if ch, err := f.m.SetMode(ctx, "org1", "prj1", ModeInput{Mode: core.ValkeySingle}, "usr_1"); err != nil || len(ch.Removed) != 0 {
		t.Fatalf("single again: %+v %v", ch, err)
	}
	// The home region is remembered: regional again creates fresh, empty cells.
	f.regional(t, "nrt", "fra")
	if c := f.cell(t, "fra"); c.Status != store.ValkeyProvisioning || c.ServiceID == fra.ServiceID {
		t.Fatalf("new fra cell %+v", c)
	}
}

func TestTurningKVOffDeletesTheCells(t *testing.T) {
	ctx := context.Background()
	f := regionalFixture(t)
	os := f.st.Org("org1")
	f.regional(t, "nrt", "sgp")
	f.liveCell(t, "sgp", "nodeB", "100.64.0.5:31000")
	home, _ := os.ProjectValkey(ctx, "prj1")
	sgp := f.cell(t, "sgp")

	if _, _, err := f.m.Set(ctx, "org1", "prj1", "kv", false, "", "usr_1"); !errors.Is(err, ErrConfirm) {
		t.Fatalf("off without confirmation: %v", err)
	}
	v, ch, err := f.m.Set(ctx, "org1", "prj1", "kv", false, "shop", "usr_1")
	if err != nil || ch.Valkey != store.ValkeyDeleting {
		t.Fatalf("off: %+v %v", ch, err)
	}
	if v.Valkey.Status != store.ValkeyDeleting || v.Valkey.Cells[1].Status != store.ValkeyDeleting {
		t.Fatalf("view %+v", v.Valkey)
	}
	f.m.Wait()
	for _, id := range []string{home.ServiceID, sgp.ServiceID} {
		if !slices.Contains(f.td.deleted, id) {
			t.Fatalf("service %s not deleted: %v", id, f.td.deleted)
		}
	}
	if _, err := os.ProjectValkey(ctx, "prj1"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("home row remains: %v", err)
	}
	if cells, _ := os.ProjectValkeyCells(ctx, "prj1"); len(cells) != 0 {
		t.Fatalf("cell rows remain: %+v", cells)
	}
	// Turning it on again is a fresh single Valkey.
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "kv", true, "", "usr_1"); err != nil {
		t.Fatal(err)
	}
	if pv, _ := os.ProjectValkey(ctx, "prj1"); pv.Mode != core.ValkeySingle || pv.HomeRegion != "" || len(pv.Regions) != 0 {
		t.Fatalf("fresh row %+v", pv)
	}
}

func TestTeardownRetriesUntilCellServicesAreGone(t *testing.T) {
	ctx := context.Background()
	f := regionalFixture(t)
	os := f.st.Org("org1")
	f.regional(t, "nrt", "sgp")
	f.liveCell(t, "sgp", "nodeB", "100.64.0.5:31000")
	sgp := f.cell(t, "sgp")
	f.m.Teardown = &failingTeardown{inner: f.td, failService: sgp.ServiceID}
	if _, _, err := f.m.Set(ctx, "org1", "prj1", "kv", false, "shop", "usr_1"); err != nil {
		t.Fatal(err)
	}
	f.m.Wait()
	// The cell's service could not be deleted: no row goes, nothing is orphaned.
	if _, err := os.ProjectValkey(ctx, "prj1"); err != nil {
		t.Fatalf("home row removed while a cell service remains: %v", err)
	}
	if _, err := os.Service(ctx, sgp.ServiceID); err != nil {
		t.Fatalf("the cell service: %v", err)
	}
	f.m.Teardown = f.td
	f.m.Reconcile(ctx) // the reconcile finishes an interrupted delete
	f.m.Wait()
	if _, err := os.ProjectValkey(ctx, "prj1"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("home row remains: %v", err)
	}
	if _, err := os.Service(ctx, sgp.ServiceID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("the cell service remains: %v", err)
	}
}

type failingTeardown struct {
	inner       *fakeTeardown
	failService string
}

func (f *failingTeardown) DeleteService(ctx context.Context, orgID, serviceID string) (*core.TeardownReport, error) {
	if serviceID == f.failService {
		return nil, errors.New("node unreachable")
	}
	return f.inner.DeleteService(ctx, orgID, serviceID)
}

func TestKVBrowserTakesACell(t *testing.T) {
	ctx := context.Background()
	f := regionalFixture(t)
	f.regional(t, "nrt", "sgp")
	f.liveCell(t, "sgp", "nodeB", "100.64.0.5:31000")

	put := func(region, key, val string) {
		t.Helper()
		if err := f.m.KVPut(ctx, "org1", "prj1", f.prod.ID, region, key, []byte(val), 0); err != nil {
			t.Fatalf("put %s/%s: %v", region, key, err)
		}
	}
	put("", "k", "home")         // the home cell by default
	put("sgp", "k", "singapore") // the same key in the other cell: a different dataset
	put("nrt", "only-home", "x") // the home region names the home cell too

	for _, tt := range []struct{ region, key, want string }{
		{"", "k", "home"}, {"nrt", "k", "home"}, {"sgp", "k", "singapore"},
	} {
		v, err := f.m.KVGet(ctx, "org1", "prj1", f.prod.ID, tt.region, tt.key)
		if err != nil || v.Value != tt.want {
			t.Fatalf("get %q/%s = %+v %v, want %s", tt.region, tt.key, v, err, tt.want)
		}
	}
	if _, err := f.m.KVGet(ctx, "org1", "prj1", f.prod.ID, "sgp", "only-home"); status(err) != http.StatusNotFound {
		t.Fatalf("a home key is visible in another cell: %v", err)
	}
	page, err := f.m.KVList(ctx, "org1", "prj1", f.prod.ID, "sgp", "", "", 10)
	if err != nil || len(page.Items) != 1 || page.Items[0].Key != "k" {
		t.Fatalf("list sgp %+v %v", page, err)
	}
	if err := f.m.KVDelete(ctx, "org1", "prj1", f.prod.ID, "sgp", "k"); err != nil {
		t.Fatal(err)
	}
	if v, err := f.m.KVGet(ctx, "org1", "prj1", f.prod.ID, "", "k"); err != nil || v.Value != "home" {
		t.Fatalf("deleting in sgp touched home: %+v %v", v, err)
	}

	// Unknown region, and another org's project, are not found.
	if _, err := f.m.KVGet(ctx, "org1", "prj1", f.prod.ID, "fra", "k"); status(err) != http.StatusNotFound {
		t.Fatalf("no cell in fra: %v", err)
	}
	if _, err := f.m.KVGet(ctx, "org2", "prj1", f.prod.ID, "sgp", "k"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("another org: %v", err)
	}
	// A preview with its own user lives in the home cell only.
	if err := f.m.KVPut(ctx, "org1", "prj1", f.prev.ID, "sgp", "k", []byte("x"), 0); status(err) != http.StatusUnprocessableEntity {
		t.Fatalf("preview in a regional cell: %v", err)
	}
	put2 := f.m.KVPut(ctx, "org1", "prj1", f.prev.ID, "", "k", []byte("preview"), 0)
	if put2 != nil {
		t.Fatalf("preview in the home cell: %v", put2)
	}
	// While a cell is not ready its browser is unavailable, the others are not affected.
	if err := f.st.Org("org1").SetProjectValkeyCellStatus(ctx, "prj1", "sgp", f.cell(t, "sgp").ServiceID, nil, store.ValkeyFailed, "x", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.KVGet(ctx, "org1", "prj1", f.prod.ID, "sgp", "k"); !errors.Is(err, ErrNotReady) {
		t.Fatalf("failed cell: %v", err)
	}
	if v, err := f.m.KVGet(ctx, "org1", "prj1", f.prod.ID, "", "k"); err != nil || v.Value != "home" {
		t.Fatalf("home while sgp failed: %+v %v", v, err)
	}
}

func TestSingleProjectKnowsNoCells(t *testing.T) {
	ctx := context.Background()
	f := regionalFixture(t)
	// A region on a project that is not regional is not found, except its own home region
	// once known (still the home cell).
	if _, err := f.m.KVGet(ctx, "org1", "prj1", f.prod.ID, "sgp", "k"); status(err) != http.StatusNotFound {
		t.Fatalf("region on a single project: %v", err)
	}
	if err := f.m.KVPut(ctx, "org1", "prj1", f.prod.ID, "", "k", []byte("v"), 0); err != nil {
		t.Fatal(err)
	}
	v, err := f.m.Get(ctx, "org1", "prj1")
	if err != nil {
		t.Fatal(err)
	}
	// One home cell mirrors the top-level fields; its region is the node's label.
	if v.Valkey.Mode != core.ValkeySingle || len(v.Valkey.Cells) != 1 || !v.Valkey.Cells[0].Home || v.Valkey.Cells[0].Region != "nrt" ||
		v.Valkey.HomeRegion != "nrt" || v.Valkey.Cells[0].Status != v.Valkey.Status || v.Valkey.Cells[0].NodeID != "nodeA" {
		t.Fatalf("view %+v", v.Valkey)
	}
	// A project without a Valkey has no cells to show but the same shape.
	f2 := setup(t)
	v2, err := f2.m.Get(ctx, "org1", "prj1")
	if err != nil || v2.Valkey.Mode != core.ValkeySingle || v2.Valkey.Cells == nil || len(v2.Valkey.Cells) != 0 {
		t.Fatalf("no valkey: %+v %v", v2.Valkey, err)
	}
	// SetRegions of the single-mode feature is refused once regional.
	f.regional(t, "nrt", "sgp")
	_, _, err = f.m.SetRegions(ctx, "org1", "prj1", func(context.Context, store.Store, *core.Service) ([]string, bool, error) {
		return []string{"nrt"}, false, nil
	}, "usr_1")
	if status(err) != http.StatusConflict {
		t.Fatalf("regions of a regional project: %v", err)
	}
}

func TestCellMembers(t *testing.T) {
	ctx := context.Background()
	f := regionalFixture(t)
	os := f.st.Org("org1")
	ch, err := f.m.SetMode(ctx, "org1", "prj1", ModeInput{Mode: core.ValkeyRegional, Regions: []string{"nrt", "sgp"}, MembersPerCell: 3}, "usr_1")
	if err != nil || !slices.Equal(ch.Added, []string{"sgp"}) {
		t.Fatalf("regional with three members: %+v %v", ch, err)
	}
	cell := f.cell(t, "sgp")
	svc, _ := os.Service(ctx, cell.ServiceID)
	if svc.Replicas != 3 || !slices.Equal(svc.DeploymentRegions, []string{"sgp"}) {
		t.Fatalf("cell service %+v", svc)
	}
	// The home cell keeps its own member count: members_per_cell is for the cells created.
	pv, _ := os.ProjectValkey(ctx, "prj1")
	if hs, _ := os.Service(ctx, pv.ServiceID); hs.Replicas != 1 {
		t.Fatalf("the home cell's members changed: %d", hs.Replicas)
	}

	// SetMembers addresses a cell by region; the home cell by "" or its region.
	if _, err := f.m.SetMembers(ctx, "org1", "prj1", "sgp", 5, "usr_1"); err != nil {
		t.Fatal(err)
	}
	if s, _ := os.Service(ctx, cell.ServiceID); s.Replicas != 5 {
		t.Fatalf("cell replicas %d", s.Replicas)
	}
	if _, err := f.m.SetMembers(ctx, "org1", "prj1", "sgp", 1, "usr_1"); status(err) != http.StatusConflict {
		t.Fatalf("a cell cannot go back to one member: %v", err)
	}
	if _, err := f.m.SetMembers(ctx, "org1", "prj1", "fra", 3, "usr_1"); status(err) != http.StatusNotFound {
		t.Fatalf("members of a missing cell: %v", err)
	}
	if prev, err := f.m.SetMembers(ctx, "org1", "prj1", "nrt", 3, "usr_1"); err != nil || prev != 1 {
		t.Fatalf("home by its region: %d %v", prev, err)
	}
	if _, err := f.m.SetMembers(ctx, "org2", "prj1", "sgp", 3, "usr_1"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("another org: %v", err)
	}
}

func TestCellRoutesPickByRegion(t *testing.T) {
	ctx := context.Background()
	f := regionalFixture(t)
	f.regional(t, "nrt", "sgp", "fra")
	f.liveCell(t, "sgp", "nodeB", "100.64.0.5:31000")
	// fra is still provisioning: it has no route yet.
	r, err := f.m.CellRoutes(ctx, "org1", "prj1")
	if err != nil {
		t.Fatal(err)
	}
	regions := func(r *CellRoutes) []string {
		var out []string
		for _, c := range r.Cells {
			out = append(out, c.Region)
		}
		return out
	}
	if r.Mode != core.ValkeyRegional || r.Home != "nrt" || !slices.Equal(r.Order, []string{"nrt", "sgp", "fra"}) || !slices.Equal(regions(r), []string{"nrt", "sgp"}) {
		t.Fatalf("routes %+v", r)
	}
	if h := r.HomeRoute(); h == nil || h.Region != "nrt" || h.Backend != "100.64.0.9:31000" || len(h.ReadMembers) != 1 || h.ReadMembers[0].Region != "nrt" {
		t.Fatalf("home route %+v", h)
	}
	if s := r.Pick("sgp"); s == nil || s.Region != "sgp" || s.Backend != "100.64.0.5:31000" || s.Home || s.ReadMembers[0].GetNodeId() != "nodeB" || s.ReadMembers[0].GetRegion() != "sgp" {
		t.Fatalf("sgp pick %+v", s)
	}
	for _, tt := range []struct{ node, want string }{
		{"nrt", "nrt"}, {"sgp", "sgp"},
		{"fra", "nrt"}, // fra has no ready cell: the project's order falls to nrt first
		{"", "nrt"},    // a node without a region label uses the order's first ready cell
		{"mars", "nrt"},
	} {
		if p := r.Pick(tt.node); p == nil || p.Region != tt.want {
			t.Fatalf("Pick(%q) = %+v, want %s", tt.node, p, tt.want)
		}
	}

	// Once fra is ready, a node there uses it; with sgp ahead of nrt in the order, a node in an
	// unlisted region falls to sgp.
	f.liveCell(t, "fra", "nodeD", "100.64.0.6:31000")
	r, _ = f.m.CellRoutes(ctx, "org1", "prj1")
	if p := r.Pick("fra"); p == nil || p.Region != "fra" {
		t.Fatalf("fra pick %+v", p)
	}
	if _, err := f.m.SetMode(ctx, "org1", "prj1", ModeInput{Mode: core.ValkeyRegional, Regions: []string{"sgp", "nrt", "fra"}}, "usr_1"); err != nil {
		t.Fatal(err)
	}
	r, _ = f.m.CellRoutes(ctx, "org1", "prj1")
	if !slices.Equal(r.Order, []string{"sgp", "nrt", "fra"}) {
		t.Fatalf("order %v", r.Order)
	}
	if p := r.Pick("mars"); p == nil || p.Region != "sgp" {
		t.Fatalf("Pick(mars) = %+v, want sgp (first in the order)", p)
	}
	if h := r.HomeRoute(); h == nil || h.Region != "nrt" || !h.Home {
		t.Fatalf("alarms stay on the home cell whatever the order: %+v", h)
	}

	// A single project has one route, whatever the node's region.
	if _, err := f.m.SetMode(ctx, "org1", "prj1", ModeInput{Mode: core.ValkeySingle, Confirm: "shop"}, "usr_1"); err != nil {
		t.Fatal(err)
	}
	r, _ = f.m.CellRoutes(ctx, "org1", "prj1")
	if len(r.Cells) != 1 || r.Pick("sgp").Region != "nrt" || r.Mode != core.ValkeySingle {
		t.Fatalf("single routes %+v", r)
	}
	if _, err := f.m.CellRoutes(ctx, "org2", "prj1"); !errors.Is(err, ErrNotReady) {
		t.Fatalf("another org: %v", err)
	}
	var none *CellRoutes
	if none.Pick("nrt") != nil || none.HomeRoute() != nil {
		t.Fatal("a nil route set picks nothing")
	}
}

func TestNewEnvironmentUserReachesEveryCell(t *testing.T) {
	ctx := context.Background()
	f := regionalFixture(t)
	os := f.st.Org("org1")
	f.regional(t, "nrt", "sgp")
	f.liveCell(t, "sgp", "nodeB", "100.64.0.5:31000")
	setFor := func(node, user string) bool {
		return slices.ContainsFunc(f.agents.commands(node), func(c []string) bool { return c[0] == "ACL" && c[1] == "SETUSER" && c[2] == user })
	}
	countSet := func(node string) int {
		n := 0
		for _, c := range f.agents.commands(node) {
			if c[0] == "ACL" && c[1] == "SETUSER" {
				n++
			}
		}
		return n
	}

	// An environment user created while the Valkey runs is applied to every ready cell at once:
	// the production user to both, the preview scope's to the home cell only.
	for _, id := range []string{f.prod.ID, "env_resources_prj1"} {
		if err := os.DeleteValkeyUser(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	prodBefore, homeBefore := countSet("nodeB"), countSet("nodeA")
	if _, err := f.m.EnvKV(ctx, "org1", "prj1", f.prod.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.EnvKV(ctx, "org1", "prj1", f.prev.ID); err != nil {
		t.Fatal(err)
	}
	prodUser, err := os.ValkeyUser(ctx, f.prod.ID)
	if err != nil {
		t.Fatal(err)
	}
	previewUser, err := os.ValkeyUser(ctx, "env_resources_prj1")
	if err != nil {
		t.Fatal(err)
	}
	if !setFor("nodeA", prodUser.Username) || !setFor("nodeB", prodUser.Username) || !setFor("nodeA", previewUser.Username) {
		t.Fatalf("home %v\ncell %v", f.agents.commands("nodeA"), f.agents.commands("nodeB"))
	}
	if setFor("nodeB", previewUser.Username) {
		t.Fatal("the preview user went to a regional cell")
	}
	if countSet("nodeB") <= prodBefore || countSet("nodeA") <= homeBefore {
		t.Fatal("the cells were not updated")
	}

	// A quiet reconcile re-applies nothing to a cell: its fingerprint is its own, and the
	// preview environments (which have no user of their own) do not make it look stale. (The
	// home cell compares every environment, as it always did.)
	f.m.Reconcile(ctx)
	b := countSet("nodeB")
	f.m.Reconcile(ctx)
	if countSet("nodeB") != b {
		t.Fatalf("users applied again to a cell on a quiet reconcile: %d->%d", b, countSet("nodeB"))
	}
}
