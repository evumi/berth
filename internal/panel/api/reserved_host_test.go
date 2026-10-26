package api

import "testing"

// The panel's own hostname and the mesh hostnames cannot become tenant domains: their routes
// would take the panel's or Headscale's traffic.
func TestReservedHostnamesRejected(t *testing.T) {
	h := newHarness(t, func(d *Deps) {
		d.PanelHost = "Berth.Example.com"
		d.ReservedHosts = []string{"mesh.example.com", "derp.example.com"}
	})
	w := setupWorld(t, h)
	o := "/orgs/" + w.orgA
	for _, hn := range []string{"berth.example.com", "BERTH.example.com.", "mesh.example.com", "derp.example.com", "berth.test"} {
		r := w.owner.do("POST", o+"/services/"+w.svc+"/domains", map[string]string{"environment_id": w.prod, "hostname": hn})
		if r.status != 422 {
			t.Errorf("%s: %d %s", hn, r.status, r.body)
		}
	}
	w.owner.must(201, "POST", o+"/services/"+w.svc+"/domains", map[string]string{"environment_id": w.prod, "hostname": "app.example.com"}, nil)
}
