package databases

import (
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

func TestProbePasswordDeployed(t *testing.T) {
	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	pw := core.Variable{ServiceID: "svc_r", Key: "REDIS_PASSWORD", UpdatedAt: t0}
	member := func(at time.Time, st core.InstanceState) core.Instance {
		return core.Instance{ServiceID: "svc_r", Member: 0, State: st, CreatedAt: at}
	}
	proxy := core.Instance{ServiceID: "svc_r", Member: ProxyMember, State: core.InstanceHealthy, CreatedAt: t0.Add(-time.Hour)}
	cases := []struct {
		name  string
		vars  []core.Variable
		insts []core.Instance
		want  bool
	}{
		{"members started after the change", []core.Variable{pw}, []core.Instance{member(t0.Add(time.Minute), core.InstanceHealthy), proxy}, true},
		{"a member from before the change", []core.Variable{pw}, []core.Instance{member(t0.Add(time.Minute), core.InstanceHealthy), member(t0.Add(-time.Minute), core.InstanceHealthy)}, false},
		{"stopped old members do not count", []core.Variable{pw}, []core.Instance{member(t0.Add(-time.Minute), core.InstanceStopped)}, true},
		{"no variable", nil, []core.Instance{member(t0.Add(-time.Minute), core.InstanceHealthy)}, true},
		{"another service's variable", []core.Variable{{ServiceID: "svc_x", Key: "REDIS_PASSWORD", UpdatedAt: t0}}, []core.Instance{member(t0.Add(-time.Minute), core.InstanceHealthy)}, true},
	}
	for _, c := range cases {
		if got := ProbePasswordDeployed(c.vars, c.insts, "svc_r"); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}
