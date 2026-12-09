package deploy

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

// A service with no hostname has nothing an ingress node could fail to show: it does not wait
// in `switching` (uncancellable, after the routes are written) for an unconfirmed ingress.
func TestNoHostnameDeploymentDoesNotWaitForIngressConfirmation(t *testing.T) {
	e := newTestEnv(t, 1, func(c *Config) { c.ConfirmTimeout = time.Minute; c.RouteRetry = 10 * time.Millisecond })
	e.agents.mu.Lock()
	e.agents.unconfirmed = true
	e.agents.mu.Unlock()
	e.service("svc_nohost", nil)
	if err := e.st.Org(e.org).DeleteDomain(context.Background(), "dom_svc_nohost"); err != nil {
		t.Fatal(err)
	}
	d := e.queue("svc_nohost", nil)
	e.wait(d.ID, core.DeployLive)
	if ev := e.events(d.ID); strings.Contains(ev, "marked live anyway") || strings.Contains(ev, "Ingress nodes confirmed") {
		t.Fatalf("waited for an ingress:\n%s", ev)
	}
}

// A panel shutdown during the wait does not fail a deployment whose routes are written: it is
// declared live like after the timeout.
func TestShutdownWhileConfirmingIngressDeclaresLive(t *testing.T) {
	e := newTestEnv(t, 1, func(c *Config) { c.ConfirmTimeout = time.Minute; c.RouteRetry = 10 * time.Millisecond })
	e.agents.mu.Lock()
	e.agents.unconfirmed = true
	e.agents.mu.Unlock()
	e.service("svc_shut", nil)
	d := e.queue("svc_shut", nil)
	waitEvent(t, e, d.ID, "Continuing; the previous version keeps running")
	time.Sleep(100 * time.Millisecond) // in the confirmation wait
	if st := e.dep(d.ID).Status; st == core.DeployLive {
		t.Fatalf("live before the shutdown: %s", st)
	}
	e.stop()
	if got := e.dep(d.ID); got.Status != core.DeployLive {
		t.Fatalf("status %s after the shutdown (%s), want live", got.Status, got.Error)
	}
	if ev := e.events(d.ID); !strings.Contains(ev, "shutting down before every ingress node confirmed") {
		t.Fatalf("timeline:\n%s", ev)
	}
}

// A first rolling deployment (nOld == 0) waits for ingress confirmation just like blue-green
// and recreate before declaring live.
func TestFirstRollingDeploymentWaitsForIngressConfirmation(t *testing.T) {
	e := newTestEnv(t, 1, func(c *Config) { c.ConfirmTimeout = 3 * time.Second; c.RouteRetry = 10 * time.Millisecond })
	e.agents.mu.Lock()
	e.agents.unconfirmed = true
	e.agents.mu.Unlock()
	e.service("svc_roll_first", func(s *core.Service) {
		s.Strategy = core.StrategyRolling
		s.Replicas = 2
	})
	d := e.queue("svc_roll_first", nil)
	waitEvent(t, e, d.ID, "Batch 2 of 2 is serving traffic.")
	time.Sleep(120 * time.Millisecond)
	if st := e.dep(d.ID).Status; st == core.DeployLive {
		t.Fatalf("first rolling deployment marked live before ingress confirmed: %s", st)
	}
	e.agents.mu.Lock()
	e.agents.unconfirmed = false
	e.agents.mu.Unlock()
	e.wait(d.ID, core.DeployLive)
	if ev := e.events(d.ID); !strings.Contains(ev, "Ingress nodes confirmed the new routes.") {
		t.Fatalf("timeline:\n%s", ev)
	}
}

// A non-shutdown stopRuns cancellation (e.g. migration/quiesce) during confirmBeforeLive must
// NOT be misclassified as a panel shutdown and falsely declare the deployment live.
func TestStopRunsDuringConfirmBeforeLiveDoesNotDeclareLive(t *testing.T) {
	e := newTestEnv(t, 1, func(c *Config) { c.ConfirmTimeout = time.Minute; c.RouteRetry = 10 * time.Millisecond })
	e.agents.mu.Lock()
	e.agents.unconfirmed = true
	e.agents.mu.Unlock()
	e.service("svc_quiesce_confirm", nil)
	d := e.queue("svc_quiesce_confirm", nil)
	waitEvent(t, e, d.ID, "Continuing; the previous version keeps running")
	time.Sleep(80 * time.Millisecond)
	release := e.o.stopRuns(context.Background(), "svc_quiesce_confirm|", errors.New("quiesced backup"))
	release()
	got := e.wait(d.ID, core.DeployFailed)
	if got.Status != core.DeployFailed {
		t.Fatalf("status = %s, want failed", got.Status)
	}
	if ev := e.events(d.ID); strings.Contains(ev, "shutting down before every ingress node confirmed") {
		t.Fatalf("stopRuns misclassified as panel shutdown:\n%s", ev)
	}
}
