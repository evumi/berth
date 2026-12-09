package deploy

import (
	"context"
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
