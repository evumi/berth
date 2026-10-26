package api

import (
	"encoding/json"
	"testing"

	"github.com/evumi/berth/internal/core"
)

// Images Berth built (panel registry, local berth/ prefix) cannot be named by a tenant: the
// registry has one credential for every org.
func TestReservedImagesRejected(t *testing.T) {
	h, w, _ := p2Harness(t)
	h.s.d.RegistryAddr = func() string { return "100.64.0.1:5000" }
	c := w.owner
	base := "/orgs/" + w.orgA + "/projects/" + w.project + "/services"
	reserved := []string{
		"100.64.0.1:5000/org_other/svc_x:dep_y",
		"100.64.0.1:5001/org_other/svc_x:dep_y", // same host, other port
		"berth/svc_x:dep_y",
		"docker.io/berth/svc_x:dep_y",
	}
	for _, img := range reserved {
		r := c.do("POST", base, map[string]any{"name": "a", "source": map[string]any{"type": "image", "image": img}})
		var e errorBody
		_ = json.Unmarshal(r.body, &e)
		if r.status != 422 || e.Error.Field != "source.image" {
			t.Errorf("create %s: %d %s", img, r.status, r.body)
		}
	}

	var svc core.Service
	c.must(201, "POST", base, map[string]any{"name": "ok", "source": map[string]any{"type": "image", "image": "ghcr.io/acme/berth:1"}}, &svc)
	for _, img := range reserved {
		if r := c.do("PATCH", "/orgs/"+w.orgA+"/services/"+svc.ID, map[string]any{"source": map[string]any{"type": "image", "image": img}}); r.status != 422 {
			t.Errorf("patch %s: %d %s", img, r.status, r.body)
		}
	}

	doc := "services:\n  api:\n    image: 100.64.0.1:5000/org_other/svc_x:dep_y\n"
	if r := c.do("POST", "/orgs/"+w.orgA+"/projects/"+w.project+"/compose", map[string]string{"compose_yaml": doc}); r.status != 422 {
		t.Errorf("compose import: %d %s", r.status, r.body)
	}
}

func TestReservedImage(t *testing.T) {
	for _, tc := range []struct {
		ref, reg string
		want     bool
	}{
		{"nginx:1.27", "100.64.0.1:5000", false},
		{"ghcr.io/berth/app:1", "100.64.0.1:5000", false},
		{"berthx/app:1", "", false},
		{"berth/app:1", "", true},
		{"100.64.0.1:5000/o/s:d", "", false}, // no registry configured
		{"100.64.0.1:5000/o/s:d", "100.64.0.1:5000", true},
		{"100.64.0.1/o/s:d", "100.64.0.1:5000", true},
		{"100.64.0.10:5000/o/s:d", "100.64.0.1:5000", false},
	} {
		if got := reservedImage(tc.ref, tc.reg); got != tc.want {
			t.Errorf("reservedImage(%q, %q) = %v", tc.ref, tc.reg, got)
		}
	}
}
