package agentsrv

import (
	"context"
	"io"
	"log/slog"
	"maps"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

func TestEdgeCheckIngest(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2027, 1, 2, 11, 30, 0, 0, time.UTC)
	hour := now.Truncate(time.Hour)
	for _, tt := range []struct {
		name  string
		node  string
		delta func(env string) *agentpb.EdgeCheckDelta
		want  map[string]int64
	}{
		{"counted", "ingress", func(env string) *agentpb.EdgeCheckDelta {
			return &agentpb.EdgeCheckDelta{OrgId: "org", EnvironmentId: env, HourUnix: hour.Unix(), Counts: map[string]uint64{core.CheckPages: 7, core.CheckLight: 2, "people": 9, core.CheckFull: 0}}
		}, map[string]int64{core.CheckPages: 14, core.CheckLight: 4}},
		{"clamped", "ingress", func(env string) *agentpb.EdgeCheckDelta {
			return &agentpb.EdgeCheckDelta{OrgId: "org", EnvironmentId: env, HourUnix: hour.Unix(), Counts: map[string]uint64{core.CheckPages: 1 << 63}}
		}, map[string]int64{core.CheckPages: maxEdgeCheckCount}},
		{"not an ingress node", "worker", func(env string) *agentpb.EdgeCheckDelta {
			return &agentpb.EdgeCheckDelta{OrgId: "org", EnvironmentId: env, HourUnix: hour.Unix(), Counts: map[string]uint64{core.CheckPages: 1}}
		}, nil},
		{"another org", "ingress", func(env string) *agentpb.EdgeCheckDelta {
			return &agentpb.EdgeCheckDelta{OrgId: "other", EnvironmentId: env, HourUnix: hour.Unix(), Counts: map[string]uint64{core.CheckPages: 1}}
		}, nil},
		{"an old hour", "ingress", func(env string) *agentpb.EdgeCheckDelta {
			return &agentpb.EdgeCheckDelta{OrgId: "org", EnvironmentId: env, HourUnix: hour.Add(-72 * time.Hour).Unix(), Counts: map[string]uint64{core.CheckPages: 1}}
		}, nil},
		{"not an hour", "ingress", func(env string) *agentpb.EdgeCheckDelta {
			return &agentpb.EdgeCheckDelta{OrgId: "org", EnvironmentId: env, HourUnix: hour.Unix() + 1, Counts: map[string]uint64{core.CheckPages: 1}}
		}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			st, env := httpFixture(t, "svc")
			if err := st.System().UpsertNode(ctx, &core.Node{ID: "worker"}); err != nil {
				t.Fatal(err)
			}
			m := newMetricsAgg(st, slog.New(slog.NewTextHandler(io.Discard, nil)))
			// A deleted environment beside it does not lose the rest.
			es := &agentpb.EdgeStatus{CheckDeltas: []*agentpb.EdgeCheckDelta{tt.delta(env), tt.delta("env_gone")}}
			m.addEdgeCheck(tt.node, now, es)
			m.addEdgeCheck(tt.node, now, es)
			if err := m.flushEdgeCheck(ctx); err != nil {
				t.Fatal(err)
			}
			rows, err := st.Org("org").BrowserCheckCounts(ctx, "project", core.EnvProduction, hour.Add(-100*time.Hour), hour.Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]int64{}
			for _, r := range rows {
				got[r.Kind] += r.Count
			}
			if !maps.Equal(got, tt.want) {
				t.Fatalf("stored %v, want %v", got, tt.want)
			}
			if len(m.edgeCheck) != 0 {
				t.Fatalf("still pending: %v", m.edgeCheck)
			}
		})
	}
}

func TestEdgeCheckPendingIsBounded(t *testing.T) {
	now := time.Date(2027, 1, 2, 11, 30, 0, 0, time.UTC)
	m := newMetricsAgg(nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	var ds []*agentpb.EdgeCheckDelta
	for i := range maxPendingEdgeCheckBuckets + 10 {
		ds = append(ds, &agentpb.EdgeCheckDelta{OrgId: "org", EnvironmentId: "env_" + time.Duration(i).String(), HourUnix: now.Truncate(time.Hour).Unix(), Counts: map[string]uint64{core.CheckPages: 1}})
	}
	m.addEdgeCheck("ingress", now, &agentpb.EdgeStatus{CheckDeltas: ds})
	if len(m.edgeCheck) != maxPendingEdgeCheckBuckets {
		t.Fatalf("%d pending", len(m.edgeCheck))
	}
}
