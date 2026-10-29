package api

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/panel/capabilities"
)

type resetRecorder struct {
	*capabilities.Manager
	calls []string
}

func (m *resetRecorder) ResetPreviewData(_ context.Context, org, project, kind string) error {
	m.calls = append(m.calls, org+"/"+project+"/"+kind)
	return nil
}

func TestPreviewResetRequiresOwnerAndExplicitScope(t *testing.T) {
	var mgr *resetRecorder
	h := newHarness(t, func(d *Deps) {
		mgr = &resetRecorder{Manager: &capabilities.Manager{Store: d.Store}}
		d.Capabilities = mgr
	})
	w := setupWorld(t, h)
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/capabilities/kv/reset-preview"
	for _, body := range []map[string]string{{}, {"confirm": "wrong", "scope": "preview"}, {"confirm": "Shop", "scope": "production"}} {
		w.owner.must(422, "POST", base, body, nil)
	}
	body := map[string]string{"confirm": "Shop", "scope": "preview"}
	w.owner.must(422, "POST", base+"?environment="+w.prod, body, nil)
	w.owner.must(404, "POST", "/orgs/"+w.orgA+"/projects/missing/capabilities/kv/reset-preview", body, nil)
	member := h.login("member@example.com", "member password")
	member.must(403, "POST", base, body, nil)
	if len(mgr.calls) != 0 {
		t.Fatal("unconfirmed reset reached manager")
	}
	w.owner.must(204, "POST", base, body, nil)
	if len(mgr.calls) != 1 || mgr.calls[0] != w.orgA+"/"+w.project+"/kv" {
		t.Fatalf("wrong scope: %v", mgr.calls)
	}
}
