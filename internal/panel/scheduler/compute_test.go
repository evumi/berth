package scheduler

import (
	"context"
	"slices"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestCostTierAndEphemeralAndDedicatedCIGuards(t *testing.T) {
	ctx := context.Background()
	ns := nodes{
		{ID: "n_elastic", Name: "elastic-gcp", Status: core.NodeOnline, Worker: true, Builder: true, Runner: true, Runsc: true, Ephemeral: true, CostTier: 10, MemoryMB: 16384, Arch: "amd64"},
		{ID: "n_free", Name: "free-static", Status: core.NodeOnline, Worker: true, Builder: true, Runner: true, Runsc: true, Ephemeral: false, CostTier: 0, MemoryMB: 4096, Arch: "amd64"},
		{ID: "n_dedci", Name: "dedicated-ci", Status: core.NodeOnline, Worker: false, Ingress: false, Runner: true, DedicatedCI: true, CostTier: 0, MemoryMB: 8192, Arch: "amd64"},
		{ID: "n_misconf", Name: "bad-dedci", Status: core.NodeOnline, Worker: true, Runner: true, DedicatedCI: true, CostTier: 0, MemoryMB: 8192, Arch: "amd64"},
		{ID: "n_arm", Name: "oci-free-arm", Status: core.NodeOnline, Worker: true, Runner: true, Runsc: true, CostTier: 0, MemoryMB: 24576, Arch: "arm64"},
	}
	s := New(ns, nil)

	// 1. BuildNode must prefer CostTier=0 free-static over higher-RAM CostTier=10 elastic node.
	b, err := s.BuildNode(ctx, BuildOpts{})
	if err != nil || b.ID != "n_free" {
		t.Fatalf("BuildNode want n_free (CostTier=0), got %+v err=%v", b, err)
	}

	// 2. Schedulable must exclude DedicatedCI nodes (even misconfigured worker=true+dedicated_ci=true).
	if s.Schedulable(ns[2]) || s.Schedulable(ns[3]) {
		t.Fatal("DedicatedCI node must never be Schedulable for production workloads")
	}

	// 3. Stateful placement (WithNoEphemeral) must never pick ephemeral cloud nodes.
	noEphCtx := WithNoEphemeral(ctx)
	placed, err := s.Place(noEphCtx, 3, 2048, nil)
	if err != nil {
		t.Fatalf("Place NoEphemeral: %v", err)
	}
	for _, n := range placed {
		if n.Ephemeral {
			t.Fatalf("stateful placement landed on ephemeral node %s", n.ID)
		}
	}

	// 4. RunnerNodes (sandbox mode) picks CostTier=0 free nodes first, filtering by arch.
	amdRunners, err := s.RunnerNodes(ctx, RunnerOpts{Arch: "amd64", RequireRunsc: true})
	if err != nil || len(amdRunners) != 2 || amdRunners[0].Node.ID != "n_free" || amdRunners[1].Node.ID != "n_elastic" {
		t.Fatalf("RunnerNodes amd64 sandbox mismatch: %+v err=%v", amdRunners, err)
	}
	armRunners, err := s.RunnerNodes(ctx, RunnerOpts{Arch: "arm64", RequireRunsc: true})
	if err != nil || len(armRunners) != 1 || armRunners[0].Node.ID != "n_arm" {
		t.Fatalf("RunnerNodes arm64 mismatch: %+v err=%v", armRunners, err)
	}

	// 5. RunnerNodes (dedicated CI mode) ONLY picks dedicated_ci=true && worker=false && ingress=false!
	dedRunners, err := s.RunnerNodes(ctx, RunnerOpts{Arch: "amd64", RequireDedicatedCI: true})
	if err != nil || len(dedRunners) != 1 || dedRunners[0].Node.ID != "n_dedci" {
		t.Fatalf("RunnerNodes dedicated_ci mismatch: %+v err=%v", dedRunners, err)
	}
}

// A list of nodes for an image or a build is a choice, not a binding: temporary machines must not
// slip in through it.
func TestChoicesForDataLeaveOutTemporaryNodes(t *testing.T) {
	ctx := context.Background()
	data := WithNoEphemeral(ctx)
	s := New(nodes{
		{ID: "n_elastic", Status: core.NodeOnline, Worker: true, Builder: true, Ephemeral: true, MemoryMB: 32768, Arch: "amd64"},
		{ID: "n_static", Status: core.NodeOnline, Worker: true, MemoryMB: 4096, Arch: "amd64"},
		{ID: "n_arm", Status: core.NodeOnline, Worker: true, MemoryMB: 4096, Arch: "arm64"},
	}, nil)
	if got, err := s.ArchNodes(ctx, "amd64"); err != nil || !slices.Equal(got, []string{"n_elastic", "n_static"}) {
		t.Errorf("nodes for a service without data: %v %v", got, err)
	}
	if got, err := s.ArchNodes(data, "amd64"); err != nil || !slices.Equal(got, []string{"n_static"}) {
		t.Errorf("nodes for a service with data: %v %v", got, err)
	}
	for _, tt := range []struct {
		name       string
		ctx        context.Context
		needWorker bool
		want       string
	}{
		{"the image goes to a registry", data, false, "n_elastic"},
		{"it stays, and so does no data", ctx, true, "n_elastic"},
		{"it stays, and so does the data", data, true, "n_static"},
	} {
		if n, err := s.BuildNode(tt.ctx, BuildOpts{NeedWorker: tt.needWorker}); err != nil || (n.ID == "n_elastic") != (tt.want == "n_elastic") {
			t.Errorf("%s: built on %s (%v), want %s", tt.name, n.ID, err, tt.want)
		}
	}
}
