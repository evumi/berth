package docker

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// removeRecorder answers the container calls the two removal paths make and records the query
// of each DELETE, so a test can assert v=1 (anonymous volumes go with the container; the engine
// never removes named volumes with it).
func removeRecorder(t *testing.T, runtime string, list []container.Summary) (*client.Client, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var deletes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete:
			mu.Lock()
			deletes = append(deletes, r.URL.Query().Get("v"))
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_ = json.NewEncoder(w).Encode(list)
		case strings.HasSuffix(r.URL.Path, "/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "c1", "HostConfig": map[string]any{"Runtime": runtime}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	cli, err := client.New(client.WithHost(srv.URL), client.WithAPIVersion("1.51"))
	if err != nil {
		t.Fatal(err)
	}
	return cli, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), deletes...) }
}

func TestRuntimeMismatchRemovalDropsAnonymousVolumes(t *testing.T) {
	cli, deletes := removeRecorder(t, "runc", nil)
	r := &Runtime{cli: cli, log: slog.New(slog.DiscardHandler)}
	if err := r.checkRuntime(context.Background(), "c1", RuntimeGVisor); err == nil {
		t.Fatal("runc container passed as runsc")
	}
	if got := deletes(); len(got) != 1 || got[0] != "1" {
		t.Fatalf("delete queries v = %v, want [1]", got)
	}
}

func TestRemoveStoppedInstancesDropsAnonymousVolumes(t *testing.T) {
	cli, deletes := removeRecorder(t, "", []container.Summary{{ID: "old", State: "exited", Image: "app:1", Labels: map[string]string{LabelManaged: "1", LabelInstance: "i1"}}})
	r := &Runtime{cli: cli, log: slog.New(slog.DiscardHandler)}
	n, err := r.removeStoppedInstances(context.Background(), map[string]bool{})
	if err != nil || n != 1 {
		t.Fatalf("removed %d, err %v", n, err)
	}
	if got := deletes(); len(got) != 1 || got[0] != "1" {
		t.Fatalf("delete queries v = %v, want [1]", got)
	}
}
