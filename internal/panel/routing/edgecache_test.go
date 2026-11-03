package routing

import (
	"testing"

	"github.com/evumi/berth/internal/core"
)

// The platform cache setting, the per-host flag and the purge list travel in the edge table
// (docs/EDGE-CACHE.md "Configuration"); without a setting the message has none, so agents
// keep their defaults and the table hash does not change.
func TestRenderEdgeCache(t *testing.T) {
	in := edgeInput()
	plain, err := Render(in, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if plain.Edge.Cache != nil || len(plain.Edge.Purge) != 0 {
		t.Fatal("no setting: no message")
	}
	in.Edge.Cache = &core.EdgeCachePlatform{Enabled: true, MemoryMB: 64, DiskMB: 0, MaxObjectMB: 4}
	in.Edge.Purges = []EdgePurge{{ID: "p2", Host: "Shop.example.org", Prefix: "/img/"}, {ID: "p1", Host: "api.example.org"}}
	h := in.Edge.Hosts["dom_shop"]
	h.CacheOff = true
	in.Edge.Hosts["dom_shop"] = h
	r, err := Render(in, Options{})
	if err != nil {
		t.Fatal(err)
	}
	c := r.Edge.Cache
	if c == nil || !c.Enabled || c.MemoryMb != 64 || c.DiskMb != -1 || c.MaxObjectMb != 4 {
		t.Fatalf("cache config %v", c)
	}
	if len(r.Edge.Purge) != 2 || r.Edge.Purge[0].Id != "p1" || r.Edge.Purge[1].Host != "shop.example.org" || r.Edge.Purge[1].Prefix != "/img/" {
		t.Fatalf("purges %v", r.Edge.Purge)
	}
	off := map[string]bool{}
	for _, eh := range r.Edge.Hosts {
		off[eh.Host] = eh.CacheOff
	}
	if !off["shop.example.org"] || off["web-pr-1.acme.preview.example.com"] {
		t.Fatalf("cache_off %v", off)
	}
	if r.Hash == plain.Hash {
		t.Fatal("the cache fields must change the table version")
	}
	// A purge that is only repeated changes nothing; a new one changes the hash.
	again, _ := Render(in, Options{})
	if again.Hash != r.Hash {
		t.Fatal("deterministic")
	}
	in.Edge.Purges = append(in.Edge.Purges, EdgePurge{ID: "p3", Host: "api.example.org"})
	more, _ := Render(in, Options{})
	if more.Hash == r.Hash {
		t.Fatal("a new purge id must change the table version")
	}
}
