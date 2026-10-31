package api

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy"
)

type fakeOfflineManager struct {
	offline, online string
	err             error
}

func (f *fakeOfflineManager) TakeNodeOffline(_ context.Context, id string) error {
	f.offline = id
	return f.err
}
func (f *fakeOfflineManager) BringNodeOnline(_ context.Context, id string) error {
	f.online = id
	return f.err
}
func (f *fakeOfflineManager) NodeOfflineReport(id string) (deploy.OfflineReport, bool) {
	return deploy.OfflineReport{NodeID: id, State: core.NodeOfflineMoving, Items: []deploy.OfflineItem{{DrainItem: deploy.DrainItem{ServiceID: "svc_one"}, Status: deploy.OfflineMoving}}}, true
}

func TestNodeOfflineAPI(t *testing.T) {
	h, w, _ := p2Harness(t)
	ctx := context.Background()
	must(t, h.db.System().UpsertNode(ctx, &core.Node{ID: "nod_off", Name: "Exact node", Worker: true, Status: core.NodeOnline}))
	member := h.login("member@example.com", "member password")
	for _, action := range []string{"offline", "online"} {
		member.must(403, "POST", "/nodes/nod_off/"+action, map[string]string{"confirm": "Exact node"}, nil)
	}
	c := w.owner
	c.must(404, "POST", "/nodes/missing/offline", map[string]string{"confirm": "Exact node"}, nil)
	for _, confirm := range []string{"", "exact node", "Exact node "} {
		r := c.must(422, "POST", "/nodes/nod_off/offline", map[string]string{"confirm": confirm}, nil)
		if r.errCode() != "invalid" {
			t.Fatalf("%s", r.body)
		}
	}
	c.must(503, "POST", "/nodes/nod_off/offline", map[string]string{"confirm": "Exact node"}, nil)
	f := &fakeOfflineManager{}
	h.s.d.NodeOffline = f
	c.noCSRF = true
	c.must(403, "POST", "/nodes/nod_off/offline", map[string]string{"confirm": "Exact node"}, nil)
	c.noCSRF = false
	var n nodeWithMemory
	c.must(200, "POST", "/nodes/nod_off/offline", map[string]string{"confirm": "Exact node"}, &n)
	if f.offline != "nod_off" || n.OfflineReport == nil || n.OfflineReport.Items[0].Status != deploy.OfflineMoving {
		t.Fatalf("%+v", n)
	}
	var list struct {
		Items []nodeWithMemory `json:"items"`
	}
	c.must(200, "GET", "/nodes", nil, &list)
	if len(list.Items) != 1 || list.Items[0].OfflineReport == nil {
		t.Fatalf("%+v", list)
	}
	c.must(200, "POST", "/nodes/nod_off/online", nil, nil)
	if f.online != "nod_off" {
		t.Fatal("online not called")
	}
	f.err = core.ErrConflict
	c.must(409, "POST", "/nodes/nod_off/offline", map[string]string{"confirm": "Exact node"}, nil)
}
