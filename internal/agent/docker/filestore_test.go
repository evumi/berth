package docker

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/moby/moby/client"

	"github.com/evumi/berth/internal/agent/engine"
)

// After a reboot killed its sandbox, runsc refuses the first start of a gVisor container (a
// stale overlay filestore) and the failed start clears it: one retry, only for that error.
func TestStartRetriesStaleGVisorFilestore(t *testing.T) {
	for _, tc := range []struct {
		name     string
		firstErr string
		starts   int32
		ok       bool
	}{
		{"stale filestore", `creating gofer filestore files: "/m/merged" mount source already has a filestore file ".gvisor.filestore.x"`, 2, true},
		{"other error", "no such network", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var starts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/start") {
					http.NotFound(w, r)
					return
				}
				if starts.Add(1) == 1 {
					http.Error(w, `{"message":"`+strings.ReplaceAll(tc.firstErr, `"`, `\"`)+`"}`, http.StatusInternalServerError)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer srv.Close()
			cli, err := client.New(client.WithHost(srv.URL), client.WithAPIVersion("1.44"))
			if err != nil {
				t.Fatal(err)
			}
			r := &Runtime{cli: cli, engine: engine.Config{Kind: engine.Podman}, log: slog.New(slog.DiscardHandler)}
			err = r.startContainer(context.Background(), "c1")
			if (err == nil) != tc.ok || starts.Load() != tc.starts {
				t.Fatalf("err=%v starts=%d; want ok=%v starts=%d", err, starts.Load(), tc.ok, tc.starts)
			}
		})
	}
}
