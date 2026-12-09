package deploy

import (
	"context"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// A failing instance that is not routed (a background service with a health command, or one
// that was already withdrawn) still says why on the console.
func TestRuntimeHealthReasonOfAnInstanceNotRouted(t *testing.T) {
	for _, tc := range []struct {
		name string
		mut  func(*core.Service)
		prep func(t *testing.T, e *tenv, inst *core.Instance)
	}{
		{"background with a health command", func(s *core.Service) {
			s.Kind, s.Port, s.Public = core.ServiceBackground, 0, false
			s.Health.Command = []string{"/check"}
		}, func(t *testing.T, e *tenv, inst *core.Instance) {
			// A background service publishes no port: no backend address.
			if err := e.st.Org(e.org).UpdateInstanceAddr(context.Background(), inst.ID, "", ""); err != nil {
				t.Fatal(err)
			}
			inst.BackendAddr = ""
		}},
		{"already withdrawn", nil, func(t *testing.T, e *tenv, inst *core.Instance) {
			err := e.st.Org(e.org).UpdateInstanceRouting(context.Background(), inst.ID, core.InstanceHealthy, core.InstanceHealthy, 0)
			if err != nil {
				t.Fatal(err)
			}
			inst.Weight = 0
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, 1)
			_, d, inst := liveOne(t, e, "svc_nr_"+tc.name[:4], tc.mut)
			if tc.prep != nil {
				tc.prep(t, e, &inst)
			}
			e.agents.setHook(func(_ string, m *agentpb.PanelMessage) (*agentpb.CommandResult, error, bool) {
				if m.GetRecoverContainer() == nil {
					return nil, nil, false
				}
				return &agentpb.CommandResult{Ok: true, Result: &agentpb.CommandResult_RecoverContainer{RecoverContainer: &agentpb.RecoverContainerResult{Outcome: "unhealthy"}}}, nil, true
			})
			e.o.checkRuntimeHealth(context.Background(), inst)
			e.o.bg.Wait()
			if got := e.instances(d.ID)[0]; got.HealthReason == "" {
				t.Fatalf("a failing instance shows no reason: %+v", got)
			}
		})
	}
}
