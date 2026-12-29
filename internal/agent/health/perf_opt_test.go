package health

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

type countingSecretsState struct {
	fakeState
	secretCalls atomic.Int32
}

func (c *countingSecretsState) ContainerSecrets(context.Context, string) ([]string, error) {
	c.secretCalls.Add(1)
	return []string{"top-secret-password"}, nil
}

func TestHealthyCheckSkipsRedactorAndAttempt1Inspect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	st := &countingSecretsState{}
	st.running.Store(true)
	c := &Checker{State: st, Unit: 10 * time.Millisecond}

	res := c.Check(context.Background(), &agentpb.CheckHealth{
		BackendAddr:         addrOf(srv),
		Path:                "/",
		ContainerId:         "ctr_1",
		IntervalSeconds:     1,
		TimeoutSeconds:      50,
		HealthyThreshold:    2,
		StartTimeoutSeconds: 50,
	})
	if !res.GetHealthy() {
		t.Fatalf("expected healthy, got %+v", res)
	}
	if n := st.secretCalls.Load(); n != 0 {
		t.Fatalf("healthy check should skip ContainerSecrets/redactor, got %d calls", n)
	}
	// With HealthyThreshold=2 and immediate healthy probes, attempt 1 skips ContainerRunning
	// and only a single verification runs before declaring healthy.
	if n := st.calls.Load(); n != 1 {
		t.Fatalf("expected 1 ContainerRunning check across 2 healthy probes, got %d", n)
	}
	if c.httpTransport() != c.httpTransport() {
		t.Fatal("expected pooled httpTransport singleton on Checker")
	}
}

func TestUnhealthyCheckStillRedactsSecrets(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	st := &countingSecretsState{}
	st.running.Store(true)
	c := &Checker{State: st, Unit: 10 * time.Millisecond}

	res := c.Check(context.Background(), &agentpb.CheckHealth{
		BackendAddr:         addrOf(srv),
		Path:                "/",
		ContainerId:         "ctr_2",
		IntervalSeconds:     1,
		TimeoutSeconds:      10,
		HealthyThreshold:    1,
		StartTimeoutSeconds: 5,
	})
	if res.GetHealthy() {
		t.Fatalf("expected unhealthy, got %+v", res)
	}
	if n := st.secretCalls.Load(); n == 0 {
		t.Fatal("unhealthy check must still call ContainerSecrets for redaction")
	}
}
