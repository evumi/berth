package routing

import (
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

// Every route served by the node's own agent waits while it restarts; one served by another
// machine or by the panel itself does not.
func TestRestartWait(t *testing.T) {
	for _, relay := range []bool{true, false} {
		opt := Options{PanelBackend: "http://127.0.0.1:7000", PanelHost: "berth.example.com"}
		opt.PanelRelay = relay
		r, err := Render(edgeInput(), opt)
		if err != nil {
			t.Fatal(err)
		}
		var d doc
		if err := yaml.Unmarshal(r.YAML, &d); err != nil {
			t.Fatal(err)
		}
		if mw := d.HTTP.Middlewares[restartMiddleware].Retry; mw == nil || *mw != restartWait {
			t.Fatalf("relay=%v: middleware %+v", relay, mw)
		}
		edge, panel := 0, 0
		for name, rt := range d.HTTP.Routers {
			local := rt.Service == EdgeService || rt.Service == panelService && relay
			at := slices.Index(rt.Middlewares, restartMiddleware)
			if local && at != len(rt.Middlewares)-1 || !local && at >= 0 {
				t.Errorf("relay=%v: router %s to %s has middlewares %v", relay, name, rt.Service, rt.Middlewares)
			}
			switch rt.Service {
			case EdgeService:
				edge++
			case panelService:
				panel++
			}
		}
		if edge == 0 || panel == 0 {
			t.Fatalf("relay=%v: %d edge and %d panel routers; the input proves nothing", relay, edge, panel)
		}
	}
}
