package scheduler

import (
	"context"
	"errors"
	"testing"

	"github.com/evumi/berth/internal/core"
)

type fakeSandboxCaps struct {
	sbx    map[string]bool
	egress map[string]bool
}

func (f fakeSandboxCaps) Sandboxes(id string) bool              { return f.sbx[id] }
func (f fakeSandboxCaps) SandboxEgressIsolation(id string) bool { return f.egress[id] }

func TestPickSandboxNodeFiltersAndRanks(t *testing.T) {
	ctx := context.Background()
	ns := nodes{
		{ID: "n_old", Name: "old", Worker: true, Runsc: true, MemoryMB: 16384, Status: core.NodeOnline},
		{ID: "n_no_runsc", Name: "norunsc", Worker: true, Runsc: false, MemoryMB: 16384, Status: core.NodeOnline},
		{ID: "n_cordoned", Name: "cordoned", Worker: true, Runsc: true, Cordoned: true, MemoryMB: 16384, Status: core.NodeOnline},
		{ID: "n_offline", Name: "offline", Worker: true, Runsc: true, MemoryMB: 16384, Status: core.NodeOffline},
		{ID: "n_a", Name: "a", Worker: true, Runsc: true, MemoryMB: 8192, Status: core.NodeOnline},
		{ID: "n_b", Name: "b", Worker: true, Runsc: true, MemoryMB: 8192, Status: core.NodeOnline},
		{ID: "n_c", Name: "c", Worker: true, Runsc: true, MemoryMB: 8192, Status: core.NodeOnline},
	}
	u := usage{used: map[string]int{"n_a": 6000, "n_b": 2000, "n_c": 2000}}
	s := New(ns, u)
	s.SetSandboxCaps(fakeSandboxCaps{
		sbx:    map[string]bool{"n_no_runsc": true, "n_cordoned": true, "n_a": true, "n_b": true, "n_c": true},
		egress: map[string]bool{"n_a": true, "n_c": true},
	})

	// Most free memory wins; tie between n_b (6192 free) and n_c (6192 free) broken by node ID -> n_b.
	got, err := s.PickSandboxNode(ctx, SandboxPlacementRequest{OrgID: "org_1", MemoryMB: 512, RequireRunsc: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "n_b" {
		t.Fatalf("picked %q, want n_b", got.ID)
	}

	// Requiring egress isolation filters out n_b, leaving n_c (6192 free) > n_a (2192 free).
	got, err = s.PickSandboxNode(ctx, SandboxPlacementRequest{OrgID: "org_1", MemoryMB: 512, RequireRunsc: true, RequireEgressIsolation: true})
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "n_c" {
		t.Fatalf("picked %q, want n_c", got.ID)
	}

	// Allowing standard runtime (RequireRunsc=false) lets n_no_runsc (16384 free) win.
	got, err = s.PickSandboxNode(ctx, SandboxPlacementRequest{OrgID: "org_1", MemoryMB: 512, RequireRunsc: false})
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "n_no_runsc" {
		t.Fatalf("picked %q, want n_no_runsc", got.ID)
	}
}

func TestPickSandboxNodeFailsClosed(t *testing.T) {
	ctx := context.Background()

	t.Run("no sandbox caps installed", func(t *testing.T) {
		s := New(nodes{{ID: "n1", Worker: true, Runsc: true, MemoryMB: 4096, Status: core.NodeOnline}}, nil)
		_, err := s.PickSandboxNode(ctx, SandboxPlacementRequest{RequireRunsc: true})
		if !errors.Is(err, ErrNoSandboxNode) || !errors.Is(err, ErrNoNode) {
			t.Fatalf("err = %v, want ErrNoSandboxNode", err)
		}
	})

	t.Run("no runsc node", func(t *testing.T) {
		s := New(nodes{{ID: "n1", Worker: true, Runsc: false, MemoryMB: 4096, Status: core.NodeOnline}}, nil)
		s.SetSandboxCaps(fakeSandboxCaps{sbx: map[string]bool{"n1": true}, egress: map[string]bool{"n1": true}})
		_, err := s.PickSandboxNode(ctx, SandboxPlacementRequest{RequireRunsc: true})
		if !errors.Is(err, ErrNoRunscNode) || !errors.Is(err, ErrNoNode) {
			t.Fatalf("err = %v, want ErrNoRunscNode", err)
		}
	})

	t.Run("no egress isolation node", func(t *testing.T) {
		s := New(nodes{{ID: "n1", Worker: true, Runsc: true, MemoryMB: 4096, Status: core.NodeOnline}}, nil)
		s.SetSandboxCaps(fakeSandboxCaps{sbx: map[string]bool{"n1": true}, egress: map[string]bool{}})
		_, err := s.PickSandboxNode(ctx, SandboxPlacementRequest{RequireRunsc: true, RequireEgressIsolation: true})
		if !errors.Is(err, ErrNoSandboxEgressNode) || !errors.Is(err, ErrNoNode) {
			t.Fatalf("err = %v, want ErrNoSandboxEgressNode", err)
		}
	})

	t.Run("unisolated node fails closed", func(t *testing.T) {
		s := New(
			nodes{{ID: "n1", Name: "open", Worker: true, Runsc: true, MemoryMB: 4096, Status: core.NodeOnline}},
			usage{open: map[string]string{"n1": "no iptables"}},
		)
		s.SetSandboxCaps(fakeSandboxCaps{sbx: map[string]bool{"n1": true}, egress: map[string]bool{"n1": true}})
		_, err := s.PickSandboxNode(ctx, SandboxPlacementRequest{RequireRunsc: true})
		if !errors.Is(err, ErrNotIsolated) {
			t.Fatalf("err = %v, want ErrNotIsolated", err)
		}
	})
}

func TestPickSandboxNodePinned(t *testing.T) {
	ctx := context.Background()
	ns := nodes{
		{ID: "n_ok", Name: "ok", Worker: true, Runsc: true, MemoryMB: 4096, Status: core.NodeOnline},
		{ID: "n_no_sbx", Name: "nosbx", Worker: true, Runsc: true, MemoryMB: 4096, Status: core.NodeOnline},
		{ID: "n_no_runsc", Name: "norunsc", Worker: true, Runsc: false, MemoryMB: 4096, Status: core.NodeOnline},
		{ID: "n_no_egress", Name: "noegress", Worker: true, Runsc: true, MemoryMB: 4096, Status: core.NodeOnline},
		{ID: "n_cordoned", Name: "cordoned", Worker: true, Runsc: true, Cordoned: true, MemoryMB: 4096, Status: core.NodeOnline},
	}
	s := New(ns, nil)
	s.SetSandboxCaps(fakeSandboxCaps{
		sbx:    map[string]bool{"n_ok": true, "n_no_runsc": true, "n_no_egress": true, "n_cordoned": true},
		egress: map[string]bool{"n_ok": true, "n_no_runsc": true},
	})

	tests := []struct {
		name string
		req  SandboxPlacementRequest
		want error
	}{
		{"pinned ok", SandboxPlacementRequest{NodeID: "n_ok", RequireRunsc: true, RequireEgressIsolation: true}, nil},
		{"pinned missing", SandboxPlacementRequest{NodeID: "n_missing"}, core.ErrNotFound},
		{"pinned cordoned", SandboxPlacementRequest{NodeID: "n_cordoned"}, ErrNoNode},
		{"pinned lacks sandboxes", SandboxPlacementRequest{NodeID: "n_no_sbx"}, ErrNoSandboxNode},
		{"pinned lacks runsc", SandboxPlacementRequest{NodeID: "n_no_runsc", RequireRunsc: true}, ErrNoRunscNode},
		{"pinned standard ok", SandboxPlacementRequest{NodeID: "n_no_runsc", RequireRunsc: false}, nil},
		{"pinned lacks egress", SandboxPlacementRequest{NodeID: "n_no_egress", RequireRunsc: true, RequireEgressIsolation: true}, ErrNoSandboxEgressNode},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.PickSandboxNode(ctx, tc.req)
			if tc.want == nil {
				if err != nil || got.ID != tc.req.NodeID {
					t.Fatalf("got (%s, %v), want (%s, nil)", got.ID, err, tc.req.NodeID)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestPickSandboxNodeMemoryAndRegionEnforcement(t *testing.T) {
	ctx := context.Background()
	ns := nodes{
		{ID: "n_us_small", Name: "us-small", Region: "us-east", Worker: true, Runsc: true, MemoryMB: 1024, Status: core.NodeOnline},
		{ID: "n_us_big", Name: "us-big", Region: "us-east", Worker: true, Runsc: true, MemoryMB: 4096, Status: core.NodeOnline},
		{ID: "n_eu", Name: "eu", Region: "eu-west", Worker: true, Runsc: true, MemoryMB: 2048, Status: core.NodeOnline},
	}
	u := usage{used: map[string]int{"n_us_small": 800, "n_us_big": 3000, "n_eu": 1500}}
	// Free memory: n_us_small=224, n_us_big=1096, n_eu=548.
	s := New(ns, u)
	s.SetSandboxCaps(fakeSandboxCaps{
		sbx:    map[string]bool{"n_us_small": true, "n_us_big": true, "n_eu": true},
		egress: map[string]bool{"n_us_small": true, "n_us_big": true, "n_eu": true},
	})

	// Unpinned memory filtering: 512 MB fits on n_us_big (1096) and n_eu (548), picks n_us_big.
	got, err := s.PickSandboxNode(ctx, SandboxPlacementRequest{MemoryMB: 512, RequireRunsc: true})
	if err != nil || got.ID != "n_us_big" {
		t.Fatalf("512 MB pick = (%s, %v), want n_us_big", got.ID, err)
	}
	// Unpinned memory filtering: 2048 MB fits on NO node -> ErrInsufficientSandboxMemory / ErrNoNode.
	if _, err := s.PickSandboxNode(ctx, SandboxPlacementRequest{MemoryMB: 2048, RequireRunsc: true}); !errors.Is(err, ErrInsufficientSandboxMemory) || !errors.Is(err, ErrNoNode) {
		t.Fatalf("2048 MB err = %v, want ErrInsufficientSandboxMemory", err)
	}
	// Unpinned region filtering via req.Region: eu-west picks n_eu (548 MB free).
	got, err = s.PickSandboxNode(ctx, SandboxPlacementRequest{Region: "eu-west", MemoryMB: 512, RequireRunsc: true})
	if err != nil || got.ID != "n_eu" {
		t.Fatalf("eu-west 512 MB pick = (%s, %v), want n_eu", got.ID, err)
	}
	// Unpinned region + memory: eu-west only has 548 MB free, so 1024 MB fails.
	if _, err := s.PickSandboxNode(ctx, SandboxPlacementRequest{Region: "eu-west", MemoryMB: 1024, RequireRunsc: true}); !errors.Is(err, ErrInsufficientSandboxMemory) {
		t.Fatalf("eu-west 1024 MB err = %v, want ErrInsufficientSandboxMemory", err)
	}

	// Pinned node memory enforcement: n_us_small only has 224 MB free.
	if _, err := s.PickSandboxNode(ctx, SandboxPlacementRequest{NodeID: "n_us_small", MemoryMB: 512, RequireRunsc: true}); !errors.Is(err, ErrInsufficientSandboxMemory) || !errors.Is(err, ErrNoNode) {
		t.Fatalf("pinned insufficient memory err = %v, want ErrInsufficientSandboxMemory", err)
	}
	// Pinned node region enforcement via req.Region: n_us_big is in us-east, not eu-west.
	if _, err := s.PickSandboxNode(ctx, SandboxPlacementRequest{NodeID: "n_us_big", Region: "eu-west", RequireRunsc: true}); !errors.Is(err, ErrOutsideRegions) || !errors.Is(err, ErrNoNode) {
		t.Fatalf("pinned wrong req.Region err = %v, want ErrOutsideRegions", err)
	}
	// Pinned node region enforcement via ctx WithRegions: n_us_big is outside eu-west.
	if _, err := s.PickSandboxNode(WithRegions(ctx, []string{"eu-west"}), SandboxPlacementRequest{NodeID: "n_us_big", RequireRunsc: true}); !errors.Is(err, ErrOutsideRegions) || !errors.Is(err, ErrNoNode) {
		t.Fatalf("pinned wrong ctx region err = %v, want ErrOutsideRegions", err)
	}
	// Pinned node matching region and memory succeeds.
	got, err = s.PickSandboxNode(ctx, SandboxPlacementRequest{NodeID: "n_us_big", Region: "us-east", MemoryMB: 512, RequireRunsc: true})
	if err != nil || got.ID != "n_us_big" {
		t.Fatalf("pinned matching region+memory = (%s, %v), want n_us_big", got.ID, err)
	}
}

func TestPersistentSandboxAvoidsTemporaryNodes(t *testing.T) {
	ctx := context.Background()
	s := New(nodes{
		{ID: "n_elastic", Worker: true, Runsc: true, Ephemeral: true, MemoryMB: 32768, Status: core.NodeOnline},
		{ID: "n_static", Worker: true, Runsc: true, MemoryMB: 4096, Status: core.NodeOnline},
	}, usage{})
	s.SetSandboxCaps(fakeSandboxCaps{sbx: map[string]bool{"n_elastic": true, "n_static": true}})
	for persistent, want := range map[bool]string{false: "n_elastic", true: "n_static"} {
		if n, err := s.PickSandboxNode(ctx, SandboxPlacementRequest{Persistent: persistent}); err != nil || n.ID != want {
			t.Errorf("persistent %v: %s %v, want %s", persistent, n.ID, err, want)
		}
	}
	if _, err := s.PickSandboxNode(ctx, SandboxPlacementRequest{Persistent: true, NodeID: "n_elastic"}); !errors.Is(err, ErrNoNode) {
		t.Errorf("chosen by hand: %v", err)
	}
}

type startupSandboxCaps struct {
	fakeSandboxCaps
	startup map[string]bool
}

func (c startupSandboxCaps) SandboxStartup(id string) bool { return c.startup[id] }

func TestPickSandboxNodeArchAndStartup(t *testing.T) {
	ctx := context.Background()
	all := map[string]bool{"n_arm": true, "n_amd": true, "n_old": true, "n_unknown": true}
	ns := nodes{
		{ID: "n_arm", Worker: true, Arch: "arm64", MemoryMB: 65536, Status: core.NodeOnline},
		{ID: "n_unknown", Worker: true, MemoryMB: 65536, Status: core.NodeOnline},
		{ID: "n_old", Worker: true, Arch: "amd64", MemoryMB: 32768, Status: core.NodeOnline},
		{ID: "n_amd", Worker: true, Arch: "amd64", MemoryMB: 8192, Status: core.NodeOnline},
	}
	s := New(ns, usage{})
	s.SetSandboxCaps(startupSandboxCaps{fakeSandboxCaps{sbx: all}, map[string]bool{"n_arm": true, "n_amd": true, "n_unknown": true}})
	for name, tc := range map[string]struct {
		req  SandboxPlacementRequest
		want string
		err  error
	}{
		"arch and startup":     {SandboxPlacementRequest{Architectures: []string{"amd64"}, RequireStartup: true}, "n_amd", nil},
		"arch only":            {SandboxPlacementRequest{Architectures: []string{"amd64"}}, "n_old", nil},
		"no such arch":         {SandboxPlacementRequest{Architectures: []string{"riscv64"}}, "", ErrNoSandboxArchNode},
		"pinned arm":           {SandboxPlacementRequest{NodeID: "n_arm", Architectures: []string{"amd64"}}, "", ErrNoSandboxArchNode},
		"pinned unknown arch":  {SandboxPlacementRequest{NodeID: "n_unknown", Architectures: []string{"amd64"}}, "", ErrNoSandboxArchNode},
		"pinned without agent": {SandboxPlacementRequest{NodeID: "n_old", RequireStartup: true}, "", ErrNoSandboxStartupNode},
		"pinned amd":           {SandboxPlacementRequest{NodeID: "n_amd", Architectures: []string{"amd64"}, RequireStartup: true}, "n_amd", nil},
	} {
		t.Run(name, func(t *testing.T) {
			tc.req.OrgID, tc.req.MemoryMB = "org_1", 512
			got, err := s.PickSandboxNode(ctx, tc.req)
			if !errors.Is(err, tc.err) || got.ID != tc.want {
				t.Fatalf("picked %q, %v; want %q, %v", got.ID, err, tc.want, tc.err)
			}
		})
	}
}
