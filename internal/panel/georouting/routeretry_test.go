package georouting

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

// One ingress node failing a route push must not make the manager push every route to every
// node again on each 5-second tick, also when geographic routing was never switched on: the
// refresher retries the failed node itself, with its own backoff.
func TestFailedRoutePushIsNotRepeatedEveryTick(t *testing.T) {
	ctx := context.Background()
	m, _ := cityManager(t)
	calls := 0
	m.c.Routes = routesFunc(func(context.Context) error {
		calls++
		return errors.New("node b did not confirm")
	})
	for range 6 {
		m.sync(ctx)
	}
	if calls != 1 {
		t.Fatalf("routes pushed %d times in 6 ticks, want 1", calls)
	}
	// A new desired state is not a retry and goes out at once.
	if err := m.Put(ctx, core.GeoPlatform{City: true}); err != nil {
		t.Fatal(err)
	}
	m.sync(ctx)
	if calls != 2 {
		t.Fatalf("a changed setting did not push routes: %d calls", calls)
	}
}

// With only the city headers on, a failed route push must not keep the nodes from getting the
// city database: nothing is being unloaded, so there is no reason to wait for the routes.
func TestCityDatabaseLoadsDespiteFailedRoutePush(t *testing.T) {
	ctx := context.Background()
	m, agents := cityManager(t)
	m.c.Routes = routesFunc(func(context.Context) error { return errors.New("node b did not confirm") })
	if err := m.Put(ctx, core.GeoPlatform{City: true}); err != nil {
		t.Fatal(err)
	}
	m.sync(ctx)
	if enabled, city := lastCommand(t, agents); enabled || !city {
		t.Fatalf("SetGeoIP enabled=%v city=%v", enabled, city)
	}
}

// Unloading is the one thing that still waits for the routes: a node may hold geographic routes
// until the push is confirmed.
func TestDatabaseStaysLoadedWhileRoutesUnconfirmed(t *testing.T) {
	ctx := context.Background()
	m, agents := cityManager(t)
	if err := m.Put(ctx, core.GeoPlatform{City: true}); err != nil {
		t.Fatal(err)
	}
	m.sync(ctx)
	before := commandCount(agents)
	m.c.Routes = routesFunc(func(context.Context) error { return errors.New("node b did not confirm") })
	if err := m.Put(ctx, core.GeoPlatform{}); err != nil {
		t.Fatal(err)
	}
	for range 3 { // the ticks that do not push again must not unload them either
		m.sync(ctx)
	}
	if commandCount(agents) != before {
		t.Fatal("databases were unloaded before the routes were confirmed")
	}
	m.c.Routes = routesFunc(func(context.Context) error { return nil })
	m.routeFailedAt = time.Now().Add(-routeRetryEvery)
	m.sync(ctx)
	if commandCount(agents) == before {
		t.Fatal("databases stayed loaded after the routes were confirmed")
	}
}

// Kick() (e.g. a service toggling geo routing on/off while platform settings stay unchanged)
// must clear routeFailedKey so the push runs immediately instead of stalling for routeRetryEvery.
func TestKickClearsFailedRouteBackoff(t *testing.T) {
	ctx := context.Background()
	m, _ := cityManager(t)
	calls := 0
	fail := true
	m.c.Routes = routesFunc(func(context.Context) error {
		calls++
		if fail {
			return errors.New("node b did not confirm")
		}
		return nil
	})
	for range 4 {
		m.sync(ctx)
	}
	if calls != 1 {
		t.Fatalf("periodic ticks pushed %d times, want 1", calls)
	}
	fail = false
	m.Kick()
	m.sync(ctx)
	if calls != 2 {
		t.Fatalf("Kick did not bypass route failure backoff: %d calls, want 2", calls)
	}
}
