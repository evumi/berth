package docker

import (
	"testing"

	"github.com/moby/moby/api/types/container"

	"github.com/evumi/berth/internal/core"
)

func TestSystemMemoryAdd(t *testing.T) {
	var m SystemMemory
	for _, c := range []struct {
		kind string
		mem  uint64
	}{{labelBuildkit, 300}, {labelBuildkit, 1}, {"traefik", 40}, {"envproxy", 6}, {"envproxy", 6}, {"registry", 20}, {"something-new", 5}, {kindHeadscale, 30}} {
		m.add(c.kind, c.mem)
	}
	want := SystemMemory{Buildkit: 301, Ingress: 40, Proxies: 12, Registry: 20, Other: 5, Headscale: 30, HasHeadscale: true}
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

func TestMemoryKindHeadscale(t *testing.T) {
	const official = "headscale/headscale:0.29.7"
	knownID := "sha256:11f81665e842809db9fe3006a38c56a66e968baa5abd4bac498e86445572b970"
	for _, c := range []struct {
		name   string
		custom string
		c      container.Summary
		want   string
	}{
		{"managed label", "", container.Summary{Names: []string{"/x"}, Labels: map[string]string{core.HeadscaleLabel: core.HeadscaleLabelManaged}}, kindHeadscale},
		{"moved label", "", container.Summary{Names: []string{"/x"}, Labels: map[string]string{core.HeadscaleMoveLabel: "m1"}}, kindHeadscale},
		{"name and image", "", container.Summary{Names: []string{"/berth-headscale"}, Image: official}, kindHeadscale},
		{"podman's full image name", "", container.Summary{Names: []string{"/berth-headscale"}, Image: "docker.io/" + official}, kindHeadscale},
		{"name and known id", "", container.Summary{Names: []string{"/berth-headscale"}, Image: "sha256:abc", ImageID: knownID}, kindHeadscale},
		{"name alone", "", container.Summary{Names: []string{"/berth-headscale"}, Image: "nginx:1"}, ""},
		{"image alone", "", container.Summary{Names: []string{"/hs"}, Image: official}, ""},
		{"custom name", "hs", container.Summary{Names: []string{"/hs"}, Image: official}, kindHeadscale},
		{"custom name, other image", "hs", container.Summary{Names: []string{"/hs"}, Image: "nginx:1"}, ""},
		{"a user's service", "", container.Summary{Names: []string{"/berth-headscale"}, Image: official,
			Labels: map[string]string{LabelInstance: "i1", core.HeadscaleLabel: core.HeadscaleLabelManaged}}, ""},
		{"system container keeps its class", "", container.Summary{Names: []string{"/berth-headscale"}, Image: official,
			Labels: map[string]string{LabelSystem: "registry"}}, "registry"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rt := &Runtime{}
			rt.SetHeadscaleContainer(c.custom)
			if got := rt.memoryKind(&c.c); got != c.want {
				t.Fatalf("got %q want %q", got, c.want)
			}
		})
	}
}
