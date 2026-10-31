package quota

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/deploy/memstore"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/store"
)

// One 4 CPU / 4096 MiB worker: 3600 m and 4096 - ceil(4096/10) = 3686 MiB inherited.
var smallNode = core.Org{MaxCPUMilli: 3600, MaxMemoryMB: 3686}

func inheritedChecker(budget core.Org) Checker {
	return Checker{Capacity: func(context.Context) (core.Org, error) { return budget, nil }}
}

// stored returns the org's services by name after setup assigned their ids.
func byName(t *testing.T, os store.OrgStore, pid string) map[string]*core.Service {
	t.Helper()
	svcs, err := os.Services(context.Background(), pid)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*core.Service{}
	for i := range svcs {
		s := svcs[i]
		out[s.Name] = &s
	}
	return out
}

func named(name string, replicas, mem, cpu int) core.Service {
	s := svc(replicas, mem, cpu)
	s.Name = name
	return s
}

// The investigation's reproduction: 4096 MiB configured against a 3686 MiB budget. Lowering
// one service from 2048 to 1792 leaves 3840 MiB, still over. It used to be refused because
// only the resulting total was compared; a reduction must be savable step by step. Only an
// explicit memory quota refuses, so the org sets one (CPU stays inherited).
func TestStepwiseReductionOfAnOverQuotaOrgIsSavable(t *testing.T) {
	ctx := context.Background()
	os, pid := setup(t, core.Org{MaxMemoryMB: smallNode.MaxMemoryMB}, named("a", 1, 2048, 1000), named("b", 1, 2048, 1000))
	c := inheritedChecker(smallNode)
	a := byName(t, os, pid)["a"]
	if err := c.CheckDeployment(ctx, os, a); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("over-quota org still deploys: %v", err)
	}
	for _, mem := range []int{1792, 1700} { // 3840, then 3748: both still over 3686
		a.Resources.MemoryMB = mem
		if err := c.CheckServices(ctx, os, a); err != nil {
			t.Fatalf("reduction to %d MiB refused: %v", mem, err)
		}
		if err := os.UpdateService(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	// An edit that changes nothing resource-wise saves too.
	a.Command = []string{"serve"}
	if err := c.CheckServices(ctx, os, a); err != nil {
		t.Fatalf("resource-neutral edit refused: %v", err)
	}
	// Growing again while over is refused, and so is another replica.
	a.Resources.MemoryMB = 1701
	if err := c.CheckServices(ctx, os, a); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("increase over quota accepted: %v", err)
	}
	a.Resources.MemoryMB, a.Replicas = 1700, 2
	if err := c.CheckServices(ctx, os, a); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("replica increase over quota accepted: %v", err)
	}
	// A new service grows from zero.
	add := named("c", 1, 64, 100)
	if err := c.CheckServices(ctx, os, &add); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("new service over quota accepted: %v", err)
	}
	// Once under the budget, deployment admission is open again.
	a.Replicas, a.Resources.MemoryMB = 1, 1600 // 3648 <= 3686
	if err := c.CheckServices(ctx, os, a); err != nil {
		t.Fatal(err)
	}
	if err := os.UpdateService(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := c.CheckDeployment(ctx, os, a); err != nil {
		t.Fatalf("deploy under quota: %v", err)
	}
}

// Lowering one dimension never pays for growing another that is over its limit.
func TestReductionCannotFundAnotherDimension(t *testing.T) {
	ctx := context.Background()
	over := func(s core.Service, request int) core.Service { s.Resources.CPURequestMilli = request; return s }
	// Inherited: CPU counts requests. 2 x 2000 m = 4000 > 3600; memory 4096 > 3686.
	os, pid := setup(t, core.Org{}, over(named("a", 1, 2048, 2000), 2000), over(named("b", 1, 2048, 2000), 2000))
	c := inheritedChecker(smallNode)
	a := byName(t, os, pid)["a"]
	a.Resources.MemoryMB = 1024
	a.Resources.CPURequestMilli = 2100
	a.Resources.CPUMilli = 2100
	err := c.CheckServices(ctx, os, a)
	if !errors.Is(err, core.ErrQuotaExceeded) || !strings.Contains(err.Error(), "millicores") {
		t.Fatalf("memory reduction funded a CPU reservation increase: %v", err)
	}
	// The other way round: CPU down, memory up, memory over. The inherited memory budget
	// only advises, so it saves with a warning rather than being funded by the CPU reduction.
	a.Resources.CPURequestMilli, a.Resources.CPUMilli, a.Resources.MemoryMB = 1000, 1000, 2100
	wctx, w := WithWarnings(ctx)
	if err := c.CheckServices(wctx, os, a); err != nil || len(w.List()) != 1 || !strings.Contains(w.List()[0], "4148 MB") {
		t.Fatalf("memory growth over an inherited budget: %v, %q", err, w.List())
	}
	// Inherited budgets judge CPU by requests: a higher limit with the same request is not growth.
	a.Resources.MemoryMB, a.Resources.CPURequestMilli, a.Resources.CPUMilli = 2048, 2000, 4000
	if err := c.CheckServices(ctx, os, a); err != nil {
		t.Fatalf("limit-only change judged as reservation growth: %v", err)
	}
}

// Explicit CPU quotas count limits, so a limit increase while over is growth.
func TestExplicitCPUQuotaJudgesLimits(t *testing.T) {
	ctx := context.Background()
	os, pid := setup(t, core.Org{MaxCPUMilli: 1500, MaxMemoryMB: 8192}, named("a", 1, 128, 1000), named("b", 1, 128, 1000))
	c := inheritedChecker(smallNode)
	a := byName(t, os, pid)["a"]
	a.Resources.CPUMilli = 1100 // request stays 100 m, but explicit quotas count limits
	if err := c.CheckServices(ctx, os, a); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("explicit limit growth over quota accepted: %v", err)
	}
	a.Resources.CPUMilli = 900
	if err := c.CheckServices(ctx, os, a); err != nil {
		t.Fatalf("explicit limit reduction over quota refused: %v", err)
	}
}

// The production team (v0.0.37, one 4 CPU / 3915 MiB worker → 3523 MiB inherited): six
// services configure 3072 MiB and 900 m of reservations, within the budget even though the
// node's instance view adds the database proxies (see capacity tests).
func TestProductionTeamIsWithinItsInheritedBudget(t *testing.T) {
	ctx := context.Background()
	limited := func(name string, replicas, mem, limit int) core.Service { return named(name, replicas, mem, limit) }
	os, pid := setup(t, core.Org{},
		limited("whoami", 2, 128, 250), limited("redis-ha", 2, 256, 1000), limited("analytics", 1, 512, 1000),
		limited("evumi", 2, 512, 1000), limited("queue-redis", 1, 256, 1000), limited("queue", 1, 512, 1000))
	u, err := ReadUsage(ctx, os)
	if err != nil || u.MemoryMB != 3072 || u.CPURequestMilli != 900 || u.CPUMilli != 7500 {
		t.Fatalf("usage = %+v, %v", u, err)
	}
	c := inheritedChecker(core.Org{MaxCPUMilli: 3600, MaxMemoryMB: 3523})
	for name, s := range byName(t, os, pid) {
		if err := c.CheckDeployment(ctx, os, s); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// 451 MiB of headroom: a 512 MiB replica goes over and is created with a warning, a
	// 448 MiB one fits silently.
	wctx, w := WithWarnings(ctx)
	big := named("worker", 1, 512, 1000)
	if err := c.CheckServices(wctx, os, &big); err != nil || len(w.List()) != 1 || !strings.Contains(w.List()[0], "3584 MB") || !strings.Contains(w.List()[0], "3523 MB") {
		t.Fatalf("over-budget service: %v, %q", err, w.List())
	}
	wctx, w = WithWarnings(ctx)
	small := named("worker", 1, 448, 1000)
	if err := c.CheckServices(wctx, os, &small); err != nil || len(w.List()) != 0 {
		t.Fatalf("fitting service: %v, %q", err, w.List())
	}
}

// A zero inherited budget (no worker with known capacity) is not described as a team using
// up its quota, and explicit limits are never replaced by capacity.
func TestZeroInheritedBudgetSaysNoWorker(t *testing.T) {
	ctx := context.Background()
	os, _ := setup(t, core.Org{}, svc(1, 128, 100))
	c := inheritedChecker(core.Org{})
	add := svc(1, 64, 100)
	err := c.CheckServices(ctx, os, &add)
	if !errors.Is(err, core.ErrQuotaExceeded) || !strings.Contains(err.Error(), "no worker with a known capacity") {
		t.Fatalf("zero capacity: %v", err)
	}
	explicit, _ := setup(t, core.Org{MaxMemoryMB: 100, MaxCPUMilli: 100}, svc(1, 128, 100))
	err = c.CheckDeployment(ctx, explicit, &add)
	if !errors.Is(err, core.ErrQuotaExceeded) || strings.Contains(err.Error(), "no worker") || !strings.Contains(err.Error(), "team limit is 100 MB") {
		t.Fatalf("explicit quota message: %v", err)
	}
}

// A service id from another org is not "an existing service" of this one: it counts as new
// (it grows from zero and towards the service count), never as a free replacement.
func TestForeignServiceIDIsNotAReplacement(t *testing.T) {
	ctx := context.Background()
	ms := memstore.New()
	var stores []store.OrgStore
	var foreign core.Service
	for i := range 2 {
		o := core.Org{ID: ids.New(ids.Org), MaxServices: 1, MaxMemoryMB: 1024, MaxCPUMilli: 4000}
		if err := ms.System().CreateOrg(ctx, &o, "usr_x", &core.OrgKey{}); err != nil {
			t.Fatal(err)
		}
		os := ms.Org(o.ID)
		p := &core.Project{ID: ids.New(ids.Project)}
		if _, err := os.CreateProject(ctx, p); err != nil {
			t.Fatal(err)
		}
		s := core.Service{ID: ids.New(ids.Service), ProjectID: p.ID, Name: "web", Replicas: 1, Resources: core.Resources{MemoryMB: 1024, CPUMilli: 1000}}
		if err := os.CreateService(ctx, &s); err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			foreign = s
		}
		stores = append(stores, os)
	}
	foreign.Resources.MemoryMB = 512 // "lowering" another org's service
	if err := (Checker{}).CheckServices(ctx, stores[0], &foreign); !errors.Is(err, core.ErrQuotaExceeded) {
		t.Fatalf("foreign id treated as an existing service: %v", err)
	}
}

// The reported case: 3328 MiB configured on one 3915 MiB worker (3523 MiB inherited) and a new
// 512 MiB service. Configured limits are ceilings and the host has 1.8 GiB free, so it is
// created; the warning reports measured free memory and flags a change larger than it.
func TestInheritedMemoryBudgetAdvisesWithMeasuredFreeMemory(t *testing.T) {
	ctx := context.Background()
	os, pid := setup(t, core.Org{}, named("api", 2, 1024, 500), named("db", 1, 1280, 500))
	free := 1843
	c := inheritedChecker(core.Org{MaxCPUMilli: 3600, MaxMemoryMB: 3523})
	c.Free = func(context.Context) (int, bool) { return free, true }
	web := named("web", 1, 512, 500)
	wctx, w := WithWarnings(ctx)
	if err := c.CheckServices(wctx, os, &web); err != nil {
		t.Fatalf("inherited memory budget refused: %v", err)
	}
	got := w.List()
	if len(got) != 1 || !strings.Contains(got[0], "3840 MB") || !strings.Contains(got[0], "1843 MB of memory free") || strings.Contains(got[0], "OOM") {
		t.Fatalf("warning = %q", got)
	}
	// Deployments of an org over its inherited budget proceed with the same advice.
	api := byName(t, os, pid)["api"]
	api.Replicas = 3
	if err := os.UpdateService(ctx, api); err != nil {
		t.Fatal(err)
	}
	wctx, w = WithWarnings(ctx)
	if err := c.CheckDeployment(wctx, os, api); err != nil || len(w.List()) != 1 || !strings.HasPrefix(w.List()[0], "deploying ") {
		t.Fatalf("deploy over inherited budget: %v, %q", err, w.List())
	}
	// A change larger than the measured free memory says so.
	free = 256
	wctx, w = WithWarnings(ctx)
	if err := c.CheckServices(wctx, os, &web); err != nil || len(w.List()) != 1 || !strings.Contains(w.List()[0], "less than the 512 MB this change adds") {
		t.Fatalf("change larger than free memory: %v, %q", err, w.List())
	}
	// Without a collector nothing is recorded and nothing fails.
	if err := c.CheckServices(ctx, os, &web); err != nil {
		t.Fatal(err)
	}
	// An explicit quota of the same size still refuses.
	explicit, _ := setup(t, core.Org{MaxMemoryMB: 3523}, named("api", 2, 1024, 500), named("db", 1, 1280, 500))
	if err := c.CheckServices(ctx, explicit, &web); !errors.Is(err, core.ErrQuotaExceeded) || !strings.Contains(err.Error(), "team limit is 3523 MB") {
		t.Fatalf("explicit quota: %v", err)
	}
}
