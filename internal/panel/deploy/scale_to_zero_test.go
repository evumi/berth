package deploy

import (
	"context"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestSleepAndWakeServiceZeroRebuild(t *testing.T) {
	e := newTestEnv(t, 1)
	ctx := context.Background()
	e.service("svc_s2z", func(s *core.Service) {
		s.Kind = core.ServiceHTTP
		s.Public = true
		s.Port = 8080
		s.Replicas = 1
		s.ScaleToZero = &core.ScaleToZero{Enabled: true, IdleMinutes: 15, WakeTimeoutSecs: 30}
	})
	live := e.wait(e.queueIn("svc_s2z", e.env).ID, core.DeployLive)
	e.settle()
	e.agents.reset()

	// Sleep stops production containers, sets sleeping_at, and routes hostname to wake router.
	svc, rep, err := e.o.SleepService(ctx, e.org, "svc_s2z")
	if err != nil {
		t.Fatalf("SleepService: %v", err)
	}
	if !svc.Sleeping || svc.SleepingAt.IsZero() {
		t.Fatalf("expected sleeping service, got %+v", svc)
	}
	if rep.ContainersStopped != 1 {
		t.Fatalf("expected 1 container stopped, got %+v", rep)
	}
	if routes := e.lastRoutes(); !strings.Contains(routes, "wake-") {
		t.Fatalf("expected wake router in Traefik config:\n%s", routes)
	}

	// WakeService reuses live deployment image with zero build commands.
	e.agents.reset()
	svc, dep, err := e.o.WakeService(ctx, e.org, "svc_s2z", "auto-wake")
	if err != nil {
		t.Fatalf("WakeService: %v", err)
	}
	if svc.Sleeping {
		t.Fatal("service should no longer be marked sleeping")
	}
	if dep == nil || dep.Trigger != core.TriggerWake || dep.RollbackOf != live.ID {
		t.Fatalf("unexpected wake deployment: %+v", dep)
	}
	live2 := e.wait(dep.ID, core.DeployLive)
	e.settle()
	if live2.Image != live.Image {
		t.Fatalf("wake changed image: %q vs %q", live2.Image, live.Image)
	}
	if builds := e.agents.cmds("build"); len(builds) != 0 {
		t.Fatalf("wake should not rebuild, got %d builds", len(builds))
	}
}
