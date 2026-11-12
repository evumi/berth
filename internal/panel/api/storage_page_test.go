package api

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/nodecleanup"
	"github.com/evumi/berth/internal/panel/store"
)

type storageAgents struct {
	mu       sync.Mutex
	services []*agentpb.ServiceStorage
	cleanups []*agentpb.StorageCleanup
}

func (a *storageAgents) Connected(string) bool { return true }
func (a *storageAgents) Send(_ context.Context, _ string, p *agentpb.PanelMessage) (*agentpb.CommandResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c := p.GetStorageCleanup(); c != nil {
		a.cleanups = append(a.cleanups, c)
		r := &agentpb.StorageCleanupResult{DryRun: c.DryRun, Images: 1, ImageBytes: 500}
		if c.Volume != "" {
			r.VolumeRemoved, r.VolumeBytes = c.Volume, 64
		}
		return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_StorageCleanup{StorageCleanup: r}}, nil
	}
	return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_StorageReport{StorageReport: &agentpb.StorageReportResult{
		DiskTotalBytes: 100 << 30, DiskUsedBytes: 40 << 30, DiskFreeBytes: 60 << 30, MeasuredAtUnix: time.Now().Unix(),
		Categories: []*agentpb.StorageCategory{{Kind: "images_unused", Bytes: 900, ReclaimableBytes: 500}},
		Services:   a.services,
	}}}, nil
}

func storageHarness(t *testing.T) (*harness, *world, *storageAgents) {
	t.Helper()
	a := &storageAgents{}
	var m *nodecleanup.Manager
	h := newHarness(t, func(d *Deps) {
		m = nodecleanup.New(context.Background(), nodecleanup.Config{Store: d.Store.System(), Agents: a, Location: time.UTC})
		d.NodeCleanup = m
		d.SystemStorage = m
	})
	t.Cleanup(m.Close)
	w := setupWorld(t, h)
	must(t, h.db.System().UpsertNode(context.Background(), &core.Node{ID: "nod_disk", Name: "disk", Status: core.NodeOnline}))
	return h, w, a
}

type storagePage struct {
	Nodes    []nodecleanup.NodeStorage `json:"nodes"`
	Services []struct {
		OrgID       string `json:"org_id"`
		ServiceID   string `json:"service_id"`
		Visible     bool   `json:"visible"`
		Deleted     bool   `json:"deleted"`
		OrgName     string `json:"org_name"`
		ServiceName string `json:"service_name"`
		VolumeBytes int64  `json:"volume_bytes"`
	} `json:"services"`
	LogDays int `json:"log_days"`
}

func TestSystemStorageAdminOnlyAndNames(t *testing.T) {
	h, w, a := storageHarness(t)
	h.createUser("other@example.com", "other password")
	other := h.login("other@example.com", "other password")
	var org core.Org
	other.must(201, "POST", "/orgs", map[string]string{"name": "Other"}, &org)
	member := h.login("member@example.com", "member password")
	for _, c := range []*client{member, other} {
		for _, route := range []struct{ method, path string }{
			{"GET", "/platform/storage"}, {"POST", "/platform/storage/cleanup"}, {"POST", "/platform/storage/cleanup/preview"},
			{"POST", "/platform/storage/nodes/nod_disk/volumes/x/preview"}, {"DELETE", "/platform/storage/nodes/nod_disk/volumes/x"},
		} {
			c.must(403, route.method, route.path, map[string]string{}, nil)
		}
	}
	h.client().must(401, "GET", "/platform/storage", nil, nil)

	a.services = []*agentpb.ServiceStorage{
		{OrgId: w.orgA, ServiceId: w.svc, VolumeBytes: 10},
		{OrgId: w.orgA, ServiceId: "svc_gone1", VolumeBytes: 20},
		{OrgId: org.ID, ServiceId: "svc_hidden1", VolumeBytes: 30},
	}
	var v storagePage
	w.owner.must(200, "GET", "/platform/storage", nil, &v)
	if len(v.Nodes) != 1 || v.Nodes[0].Status != "ok" || v.Nodes[0].DiskFreeBytes != 60<<30 || v.LogDays != 30 {
		t.Fatalf("%+v", v)
	}
	rows := map[string]int{}
	for i, s := range v.Services {
		rows[s.ServiceID] = i
	}
	mine, gone, hidden := v.Services[rows[w.svc]], v.Services[rows["svc_gone1"]], v.Services[rows["svc_hidden1"]]
	if !mine.Visible || mine.ServiceName == "" || mine.OrgName != "Acme Inc" || mine.Deleted {
		t.Errorf("own service %+v", mine)
	}
	if !gone.Visible || !gone.Deleted || gone.ServiceName != "" {
		t.Errorf("deleted service %+v", gone)
	}
	// An organization the admin is not a member of: bytes, but no names.
	if hidden.Visible || hidden.ServiceName != "" || hidden.OrgName != "" || hidden.VolumeBytes != 30 {
		t.Errorf("other org's service %+v", hidden)
	}
	if v.Services[0].ServiceID != "svc_hidden1" {
		t.Errorf("rows are not biggest first: %+v", v.Services)
	}
}

func TestSystemStorageCleanupAndAudit(t *testing.T) {
	h, w, a := storageHarness(t)
	w.owner.must(422, "POST", "/platform/storage/cleanup", map[string]any{}, nil)
	w.owner.must(422, "POST", "/platform/storage/cleanup", map[string]any{"build_cache": true, "org_id": w.orgA, "service_id": w.svc}, nil)
	var preview nodecleanup.CleanupView
	// Which one runs is the path's choice: a dry-run flag in the body, spelled right or wrong,
	// is refused, never taken as a cleanup.
	for _, body := range []map[string]any{{"dry_run": true, "images": true}, {"dryRun": true, "images": true}, {"dry_run": false, "images": true}} {
		w.owner.must(422, "POST", "/platform/storage/cleanup", body, nil)
		w.owner.must(422, "POST", "/platform/storage/cleanup/preview", body, nil)
	}
	if len(a.cleanups) != 0 {
		t.Fatalf("a refused request reached the agent: %+v", a.cleanups)
	}
	w.owner.must(200, "POST", "/platform/storage/cleanup/preview", map[string]any{"images": true, "logs": true}, &preview)
	for _, c := range a.cleanups {
		if !c.DryRun {
			t.Fatal("a preview pruned")
		}
	}
	if !preview.DryRun || preview.TotalBytes != 500 || len(preview.Results) != 1 {
		t.Fatalf("preview %+v", preview)
	}
	var done nodecleanup.CleanupView
	w.owner.must(200, "POST", "/platform/storage/cleanup", map[string]any{"node_id": "nod_disk", "images": true, "org_id": w.orgA, "service_id": w.svc}, &done)
	if done.DryRun || done.TotalBytes != 500 {
		t.Fatalf("cleanup %+v", done)
	}
	last := a.cleanups[len(a.cleanups)-1]
	if last.DryRun || last.OrgId != w.orgA || last.ServiceId != w.svc || len(last.KnownVolumePrefixes) == 0 {
		t.Fatalf("command %+v", last)
	}

	const name = "berth-org_gone-svc_gone-env_gone-data"
	path := "/platform/storage/nodes/nod_disk/volumes/" + name
	var vr nodecleanup.VolumeResult
	w.owner.must(200, "POST", path+"/preview", map[string]string{}, &vr)
	if vr.Removed || vr.SizeBytes != 64 {
		t.Fatalf("volume preview %+v", vr)
	}
	w.owner.must(422, "DELETE", path, map[string]string{"confirm": "wrong"}, nil)
	w.owner.must(404, "DELETE", "/platform/storage/nodes/nod_missing/volumes/"+name, map[string]string{"confirm": name}, nil)
	// The world's own service volume is never an orphan.
	own := "berth-" + strings.ToLower(w.orgA+"-"+w.svc+"-"+w.prod) + "-data"
	w.owner.must(409, "DELETE", "/platform/storage/nodes/nod_disk/volumes/"+own, map[string]string{"confirm": own}, nil)
	w.owner.must(200, "DELETE", path, map[string]string{"confirm": name}, &vr)
	if !vr.Removed {
		t.Fatalf("delete %+v", vr)
	}

	entries, err := h.db.Org(w.orgA).AuditLog(context.Background(), 100, store.AuditCursor{})
	must(t, err)
	seen := map[string]int{}
	for _, e := range entries {
		seen[e.Action]++
		if e.Action == "platform.storage.volume_delete" && strings.Contains(e.Meta, "size_bytes") && !strings.Contains(e.Meta, name) {
			t.Error("audit missing the volume name")
		}
	}
	// Previews are not audited; the cleanup and the deletion are, once each.
	// Intent before dispatch, outcome after; refused requests (bad body or confirmation)
	// never reach dispatch. The volume delete on an unknown node and on a protected volume
	// were attempted, so they are recorded with their error.
	if seen["platform.storage.cleanup.requested"] != 1 || seen["platform.storage.cleanup"] != 1 ||
		seen["platform.storage.volume_delete.requested"] != 3 || seen["platform.storage.volume_delete"] != 3 {
		t.Fatalf("audit %v", seen)
	}
}

type panicStorage struct{}

func (panicStorage) Storage(context.Context, bool) (*nodecleanup.StorageView, error) { return nil, nil }
func (panicStorage) StorageCleanup(context.Context, nodecleanup.CleanupRequest) (*nodecleanup.CleanupView, error) {
	panic("boom")
}
func (panicStorage) StorageDeleteVolume(context.Context, string, string, string, bool) (*nodecleanup.VolumeResult, error) {
	return &nodecleanup.VolumeResult{SizeBytes: -1, Removed: true}, nil
}

// The outcome record is written even when the cleanup panics, an unknown size is not written
// as -1, and a decode error names the field without echoing the body.
func TestSystemStorageAuditEdgeCases(t *testing.T) {
	h := newHarness(t, func(d *Deps) { d.SystemStorage = panicStorage{} })
	w := setupWorld(t, h)
	r := w.owner.do("POST", "/platform/storage/cleanup", map[string]any{"dryRun": "secret-ish value"})
	if r.status != 422 || !strings.Contains(string(r.body), `"field":"dryRun"`) || strings.Contains(string(r.body), "secret-ish") {
		t.Fatalf("%d %s", r.status, r.body)
	}
	r = w.owner.do("POST", "/platform/storage/cleanup", map[string]any{"images": "yes please"})
	if r.status != 422 || strings.Contains(string(r.body), "yes please") {
		t.Fatalf("%d %s", r.status, r.body)
	}
	if r := w.owner.do("POST", "/platform/storage/cleanup", map[string]any{"images": true}); r.status < 500 {
		t.Fatalf("a panicking cleanup answered %d", r.status)
	}
	const name = "berth-org_gone-svc_gone-env_gone-data"
	w.owner.must(200, "DELETE", "/platform/storage/nodes/nod_any/volumes/"+name, map[string]string{"confirm": name}, nil)
	entries, err := h.db.Org(w.orgA).AuditLog(context.Background(), 100, store.AuditCursor{})
	must(t, err)
	var cleanup, volume string
	for _, e := range entries {
		switch e.Action {
		case "platform.storage.cleanup":
			cleanup = e.Meta
		case "platform.storage.volume_delete":
			volume = e.Meta
		}
	}
	if !strings.Contains(cleanup, `"error":"panic"`) {
		t.Fatalf("cleanup outcome %q", cleanup)
	}
	if !strings.Contains(volume, `"size_unknown":true`) || strings.Contains(volume, "-1") {
		t.Fatalf("volume outcome %q", volume)
	}
}
