package wafplugin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/wafwire"
)

func fastProbes(t *testing.T) {
	t.Helper()
	every, timeout := configureProbeEvery, configureProbeTimeout
	configureProbeEvery, configureProbeTimeout = 10*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { configureProbeEvery, configureProbeTimeout = every, timeout })
}

// A stuck plugin used to hold Configure, and with it every route of the node, for the edge's
// whole 30 s compile budget.
func TestConfigureGivesUpOnAStuckPlugin(t *testing.T) {
	fastProbes(t)
	stuck := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-stuck }))
	defer ts.Close()
	defer close(stuck)

	m := &Manager{}
	m.client.Store(fakeClient(ts.Listener.Addr().String()))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	if err := m.Configure(ctx, []core.WAFProfile{testManagerProfile()}); err == nil {
		t.Fatal("a stuck plugin must surface as an error")
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("Configure waited %s for a stuck plugin", took)
	}
	if !m.forceRestart {
		t.Fatal("a stuck plugin should be restarted")
	}
}

// Compiling may take far longer than a probe: a plugin that still answers /hello is waited for.
func TestConfigureWaitsForABusyPlugin(t *testing.T) {
	fastProbes(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/configure" {
			time.Sleep(3 * configureProbeTimeout)
		}
		_ = json.NewEncoder(w).Encode(wafwire.ConfigureResult{})
	}))
	defer ts.Close()
	m := &Manager{}
	m.client.Store(fakeClient(ts.Listener.Addr().String()))
	if err := m.Configure(context.Background(), []core.WAFProfile{testManagerProfile()}); err != nil {
		t.Fatal(err)
	}
	if m.forceRestart {
		t.Fatal("a busy plugin must not be restarted")
	}
}

// While a new process compiles its profiles, Configure only records the next ones; they reach
// the process before it goes into service.
func TestConfigureDoesNotWaitForAStartingPlugin(t *testing.T) {
	compiling, proceed := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var got []int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var c wafwire.Configure
		_ = json.NewDecoder(r.Body).Decode(&c)
		mu.Lock()
		got = append(got, len(c.Profiles))
		first := len(got) == 1
		mu.Unlock()
		if first {
			close(compiling)
			<-proceed
		}
		_ = json.NewEncoder(w).Encode(wafwire.ConfigureResult{})
	}))
	defer ts.Close()
	m := &Manager{}
	c := fakeClient(ts.Listener.Addr().String())
	started := make(chan error, 1)
	go func() {
		started <- m.configureStarted(context.Background(), c, &agentpb.SetWAFPlugin{Version: "v1.0.0"})
	}()
	<-compiling

	configured := make(chan error, 1)
	go func() { configured <- m.Configure(context.Background(), []core.WAFProfile{testManagerProfile()}) }()
	select {
	case err := <-configured:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(10 * time.Second):
		t.Error("Configure waited for a plugin that is still starting")
	}
	close(proceed)
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 || got[0] != 0 || got[1] != 1 {
		t.Fatalf("profiles sent per call = %v, want [0 1]", got)
	}
	if m.client.Load() != c || m.Status().State != "running" {
		t.Fatalf("plugin not in service: %+v", m.Status())
	}
}
