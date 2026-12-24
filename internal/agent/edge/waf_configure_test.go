package edge

import (
	"context"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

// slowConfigureWAF compiles until release is closed.
type slowConfigureWAF struct {
	fakeWAF
	entered, release chan struct{}
}

func (w *slowConfigureWAF) Configure(context.Context, []core.WAFProfile) error {
	close(w.entered)
	<-w.release
	return nil
}

// Health checks used to wait for the lock an Apply holds while the WAF engine compiles, so a
// dead backend stayed in the pool for as long.
func TestSlowWAFConfigureDoesNotStopHealthChecks(t *testing.T) {
	w := &slowConfigureWAF{entered: make(chan struct{}), release: make(chan struct{})}
	s := New(Config{WAF: w})
	applied := make(chan error, 1)
	go func() { applied <- s.Apply(&agentpb.ApplyEdge{}) }()
	<-w.entered
	locked := make(chan struct{})
	go func() {
		s.mu.Lock() // what healthLoop takes on every tick
		s.mu.Unlock()
		close(locked)
	}()
	select {
	case <-locked:
	case <-time.After(5 * time.Second):
		t.Error("the health checks wait for the WAF engine")
	}
	close(w.release)
	if err := <-applied; err != nil {
		t.Fatal(err)
	}
}
