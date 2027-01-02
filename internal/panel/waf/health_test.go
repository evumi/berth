package waf

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

type healthAgents struct {
	ruleAgents
	status map[string]core.WAFPluginStatus
}

func (a healthAgents) LastHeartbeat(n string) (*agentpb.Heartbeat, bool) {
	s, ok := a.status[n]
	if !ok {
		return nil, false
	}
	b, _ := json.Marshal(s)
	return &agentpb.Heartbeat{WafStatusJson: b}, true
}

// Nodes are added up by service and environment; another organization's or project's services are
// not told, and an agent that reports no timings is named.
func TestHealthAggregatesNodes(t *testing.T) {
	ctx, zero := context.Background(), uint64(0)
	row := func(org, svc string, ok, slow int) core.WAFHealthRow {
		r := core.WAFHealthRow{OrgID: org, EnvironmentID: "env", ServiceID: svc}
		r.Requests, r.Outcomes = uint64(ok+slow), map[string]uint64{core.WAFOutcomeOK: uint64(ok), core.WAFOutcomeEngineRun: uint64(slow)}
		for range ok {
			r.Total.Add(4)
		}
		for range slow {
			r.Total.Add(60)
		}
		r.Open = uint64(slow)
		return r
	}
	st := memstore.New()
	for _, n := range []string{"n1", "n2", "old"} {
		if err := st.System().UpsertNode(ctx, &core.Node{ID: n, Ingress: true}); err != nil {
			t.Fatal(err)
		}
	}
	m := New(Config{Store: st, Agents: healthAgents{status: map[string]core.WAFPluginStatus{
		"n1":  {State: "running", Canceled: &zero, Health: []core.WAFHealthRow{row("org", "svc", 90, 0), row("other", "svc", 5, 5), row("org", "svc_elsewhere", 1, 0)}},
		"n2":  {State: "running", Canceled: &zero, Health: []core.WAFHealthRow{row("org", "svc", 0, 10)}},
		"old": {State: "running"},
	}}})
	rows, silent, err := m.Health(ctx, "org", []string{"svc"})
	if err != nil || len(rows) != 1 || len(silent) != 1 || silent[0] != "old" {
		t.Fatalf("%+v %v %v", rows, silent, err)
	}
	r := rows[0]
	if r.Requests != 100 || r.Timeouts != 10 || r.FailedOpen != 10 || len(r.Nodes) != 2 || r.Total.P50 > 5 || r.Total.P95 < 50 {
		t.Fatalf("%+v %+v", r, r.Total)
	}
	v, err := m.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range v.Nodes {
		if n.Health != nil || n.Node == "n1" && (n.Timings == nil || n.Timings.Requests != 101) {
			t.Fatalf("%+v", n)
		}
	}
}
