package deploy

import (
	"testing"

	"github.com/evumi/berth/internal/core"
)

// A service's stop grace reaches its containers, database members and proxies included, so a
// host shutdown (which sends no StopContainer) waits as long as a stop by the panel.
func TestRunCarriesTheStopGrace(t *testing.T) {
	e := newTestEnv(t, 1)
	e.service("svc_web", func(s *core.Service) { s.StopGrace = 60 })
	pg := pgCluster(e, "svc_pg", 1)
	pg.StopGrace = 45
	if err := e.st.Org(e.org).UpdateService(t.Context(), pg); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]int32{"svc_web": 60, "svc_pg": 45} {
		e.agents.reset()
		e.wait(e.queue(id, nil).ID, core.DeployLive)
		runs := e.agents.cmds("run")
		if len(runs) == 0 {
			t.Fatalf("%s: no container was started", id)
		}
		for _, r := range runs {
			if got := r.msg.GetRun().GetStopGraceSeconds(); got != want {
				t.Errorf("%s: stop_grace_seconds %d, want %d", id, got, want)
			}
		}
	}
}
