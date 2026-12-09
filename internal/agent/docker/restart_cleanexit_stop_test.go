package docker

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/engine"
	"github.com/evumi/berth/internal/agentpb"
)

// The start-up check's restart of a cleanly exited container must not undo a stop the panel
// has just made (a cancelled deployment: stop, then remove): after StopContainer it refuses.
func TestRestartCleanExitRefusedAfterPanelStop(t *testing.T) {
	var starts, stops atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "c1",
				"Config": map[string]any{"Labels": map[string]string{LabelInstance: "inst1"}},
				"State":  map[string]any{"Status": "exited", "ExitCode": 0}})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/stop"):
			stops.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
			starts.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	cli, err := client.New(client.WithHost(srv.URL), client.WithAPIVersion("1.51"))
	if err != nil {
		t.Fatal(err)
	}
	r := &Runtime{cli: cli, engine: engine.Config{Kind: engine.Docker}, log: slog.New(slog.DiscardHandler)}
	ctx := context.Background()
	if again, err := r.RestartCleanExit(ctx, "c1"); err != nil || !again || starts.Load() != 1 {
		t.Fatalf("before a stop: again=%v err=%v starts=%d, want the container started", again, err, starts.Load())
	}
	if err := r.StopContainer(ctx, &agentpb.StopContainer{ContainerId: "c1"}); err != nil || stops.Load() != 1 {
		t.Fatalf("stop: %v (%d)", err, stops.Load())
	}
	if again, err := r.RestartCleanExit(ctx, "c1"); err != nil || again || starts.Load() != 1 {
		t.Fatalf("after the panel's stop: again=%v err=%v starts=%d, want no start", again, err, starts.Load())
	}
}
