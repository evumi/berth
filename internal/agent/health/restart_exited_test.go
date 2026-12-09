package health

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

// restartState is a container that exited with code 0 `exits` times: each restart brings it
// back until the exits are used up.
type restartState struct {
	fakeState
	stopped  atomic.Bool
	restarts atomic.Int32
	// stayDown: restarting does not bring the container back (it exits at once again).
	stayDown bool
}

func (s *restartState) ContainerRunning(context.Context, string) (bool, string, error) {
	return !s.stopped.Load(), "exited (exit code 0)", nil
}

func (s *restartState) RestartCleanExit(context.Context, string) (bool, error) {
	s.restarts.Add(1)
	if !s.stayDown {
		s.stopped.Store(false)
	}
	return true, nil
}

func TestRestartExitedStartsCleanExitAgain(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ua := r.Header.Get("User-Agent"); ua != "berth-health/1" {
			t.Errorf("User-Agent %q", ua)
		}
	}))
	defer srv.Close()
	for _, tc := range []struct {
		name        string
		restart     bool
		stayDown    bool
		wantHealthy bool
		wantRestart int32
		wantNotices int
		wantDetail  string
	}{
		{name: "restarted and healthy", restart: true, wantHealthy: true, wantRestart: 1, wantNotices: 1},
		{name: "old panel: fails fast", restart: false, wantRestart: 0, wantDetail: "container is not running: exited (exit code 0)"},
		{name: "bounded", restart: true, stayDown: true, wantRestart: MaxCleanExitRestarts, wantNotices: MaxCleanExitRestarts, wantDetail: "after 3 restart(s)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := &restartState{stayDown: tc.stayDown}
			st.stopped.Store(true)
			var notices []string
			ctx := WithNotice(context.Background(), func(s string) { notices = append(notices, s) })
			addr := strings.TrimPrefix(srv.URL, "http://")
			if tc.stayDown {
				addr = "127.0.0.1:1" // nothing listens: the restarted container is not serving
			}
			res := (&Checker{State: st, Unit: 10 * time.Millisecond}).Check(ctx, &agentpb.CheckHealth{
				BackendAddr: addr, Path: "/", ContainerId: "c1",
				IntervalSeconds: 1, TimeoutSeconds: 1, HealthyThreshold: 1, StartTimeoutSeconds: 20,
				RestartExited: tc.restart,
			})
			if res.GetHealthy() != tc.wantHealthy || st.restarts.Load() != tc.wantRestart || len(notices) != tc.wantNotices {
				t.Fatalf("healthy=%v restarts=%d notices=%v detail=%q", res.GetHealthy(), st.restarts.Load(), notices, res.GetDetail())
			}
			if !strings.Contains(res.GetDetail(), tc.wantDetail) {
				t.Fatalf("detail %q, want %q", res.GetDetail(), tc.wantDetail)
			}
			for _, n := range notices {
				if !strings.Contains(n, "exit code 0") || !strings.Contains(n, "restarting") {
					t.Fatalf("notice %q", n)
				}
			}
		})
	}
}
