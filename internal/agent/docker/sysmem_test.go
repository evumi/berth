package docker

import (
	"testing"

	"github.com/moby/moby/api/types/container"
)

func TestSystemMemoryAdd(t *testing.T) {
	var m SystemMemory
	for _, c := range []struct {
		kind string
		mem  uint64
	}{{labelBuildkit, 300}, {labelBuildkit, 1}, {"traefik", 40}, {"envproxy", 6}, {"envproxy", 6}, {"registry", 20}, {"something-new", 5}} {
		m.add(c.kind, c.mem)
	}
	want := SystemMemory{Buildkit: 301, Ingress: 40, Proxies: 12, Registry: 20, Other: 5}
	if m != want {
		t.Fatalf("got %+v want %+v", m, want)
	}
}

func TestUsedMemory(t *testing.T) {
	for _, c := range []struct {
		name  string
		usage uint64
		stats map[string]uint64
		want  uint64
	}{
		{"cgroup v2", 1000, map[string]uint64{"inactive_file": 300}, 700},
		{"cgroup v1", 1000, map[string]uint64{"total_inactive_file": 200}, 800},
		{"cache over usage", 100, map[string]uint64{"inactive_file": 300}, 100},
		{"no stats", 500, nil, 500},
	} {
		var s container.StatsResponse
		s.MemoryStats.Usage, s.MemoryStats.Stats = c.usage, c.stats
		if got := usedMemory(&s); got != c.want {
			t.Errorf("%s: %d want %d", c.name, got, c.want)
		}
	}
}
