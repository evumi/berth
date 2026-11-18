package agentsrv

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
)

func newTestAgg() *metricsAgg {
	return newMetricsAgg(memstore.New(), slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestRecentUsage(t *testing.T) {
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	m := newTestAgg()
	cs := func(id string, cpu, mem int32) []*agentpb.ContainerStats {
		return []*agentpb.ContainerStats{{InstanceId: id, CpuMilli: cpu, MemoryMb: mem}}
	}
	m.add("n1", base, cs("i1", 100, 10))
	m.add("n1", base.Add(10*time.Second), cs("i1", 300, 30))
	m.add("n2", base.Add(10*time.Second), cs("i2", 50, 5))
	now := base.Add(20 * time.Second)

	got := m.RecentUsage(map[string]string{"i1": "n1", "i2": "n1", "i3": ""}, now, 60*time.Second)
	if u, ok := got["i1"]; !ok || u.CPUMilli != 200 || u.MemoryMB != 20 || u.Samples != 2 || u.NodeID != "n1" || !u.Last.Equal(base.Add(10*time.Second)) {
		t.Fatalf("i1 %+v", got["i1"])
	}
	if _, ok := got["i2"]; ok {
		t.Fatal("sample from another node used")
	}
	if _, ok := got["i3"]; ok {
		t.Fatal("unknown instance present")
	}
	if got := m.RecentUsage(map[string]string{"i2": ""}, now, time.Minute); got["i2"].CPUMilli != 50 {
		t.Fatalf("empty want %+v", got)
	}
	// A narrower window keeps only the newer sample.
	if u := m.RecentUsage(map[string]string{"i1": "n1"}, now, 15*time.Second)["i1"]; u.Samples != 1 || u.CPUMilli != 300 {
		t.Fatalf("narrow window %+v", u)
	}
	// Expiry: an add 100 s later drops everything older than 90 s.
	m.add("n1", base.Add(101*time.Second), cs("i4", 1, 1))
	if _, ok := m.usage["i1"]; ok || len(m.usage) != 1 {
		t.Fatalf("expired instances kept: %v", m.usage)
	}
}

func TestRecentUsageCap(t *testing.T) {
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	m := newTestAgg()
	for i := range 40 {
		m.add("n", base.Add(time.Duration(i)*time.Second), []*agentpb.ContainerStats{{InstanceId: "i", CpuMilli: int32(i)}})
	}
	if n := len(m.usage["i"]); n != 32 {
		t.Fatalf("cap: %d samples", n)
	}
	u := m.RecentUsage(map[string]string{"i": "n"}, base.Add(40*time.Second), time.Minute)["i"]
	if u.Samples != 32 || u.CPUMilli != 23.5 { // newest 32 of 0..39: 8..39
		t.Fatalf("%+v", u)
	}
}

func TestDomainRates(t *testing.T) {
	base := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	type rc = map[string]map[int32]int64
	scrape := func(m *metricsAgg, node string, sec int, started float64, routers rc) {
		at := base.Add(time.Duration(sec) * time.Second)
		hb := &agentpb.Heartbeat{RouterHttpAtUnixNano: at.UnixNano(), TraefikStartedAt: started}
		for r, c := range routers {
			hb.RouterHttp = append(hb.RouterHttp, &agentpb.RouterHTTPMetric{Router: r, StatusCounts: c})
		}
		m.addHTTP(node, at, hb)
	}
	at := func(sec int) time.Time { return base.Add(time.Duration(sec) * time.Second) }

	t.Run("rates and routers", func(t *testing.T) {
		m := newTestAgg()
		scrape(m, "a", 0, 1, rc{"dom-d1@file": {200: 100}, "dom-d1-read@file": {200: 10}, "dom-d2@file": {200: 5}, "wake-d3@file": {200: 1}, "notready-d4@file": {200: 1}, "dom-d5@file": {200: 50}})
		if _, ok := m.DomainRates(at(0), time.Minute); ok {
			t.Fatal("one scrape has a rate")
		}
		scrape(m, "a", 10, 1, rc{"dom-d1@file": {200: 120, 500: 10}, "dom-d1-read@file": {200: 20}, "dom-d2@file": {200: 5}, "wake-d3@file": {200: 99}, "notready-d4@file": {200: 99}, "dom-d5@file": {200: 3}})
		got, ok := m.DomainRates(at(10), time.Minute)
		if !ok || len(got) != 2 || got["d1"] != 4 || got["d2"] != 0 {
			t.Fatalf("%v %v", got, ok)
		}
		if _, present := got["d5"]; present {
			t.Fatal("reset router counted")
		}
	})
	t.Run("gap and restart", func(t *testing.T) {
		m := newTestAgg()
		scrape(m, "a", 0, 1, rc{"dom-d@file": {200: 1}})
		scrape(m, "a", 10, 1, rc{"dom-d@file": {200: 11}})
		scrape(m, "a", 50, 1, rc{"dom-d@file": {200: 1000}}) // 40 s gap
		if _, ok := m.DomainRates(at(50), time.Minute); ok {
			t.Fatal("gap kept a rate")
		}
		scrape(m, "a", 60, 2, rc{"dom-d@file": {200: 5}}) // restart
		if _, ok := m.DomainRates(at(60), time.Minute); ok {
			t.Fatal("restart has a rate")
		}
	})
	t.Run("stale and sum", func(t *testing.T) {
		m := newTestAgg()
		scrape(m, "a", 0, 1, rc{"dom-d@file": {200: 0}})
		scrape(m, "a", 10, 1, rc{"dom-d@file": {200: 10}})
		scrape(m, "b", 20, 1, rc{"dom-d@file": {200: 0}})
		scrape(m, "b", 30, 1, rc{"dom-d@file": {200: 30}})
		got, ok := m.DomainRates(at(30), time.Minute)
		if !ok || got["d"] != 4 {
			t.Fatalf("sum %v", got)
		}
		got, ok = m.DomainRates(at(35), 10*time.Second) // a's interval ended 25 s ago
		if !ok || got["d"] != 3 {
			t.Fatalf("stale %v", got)
		}
		if _, ok := m.DomainRates(at(100), 10*time.Second); ok {
			t.Fatal("all stale is not unknown")
		}
	})
}
