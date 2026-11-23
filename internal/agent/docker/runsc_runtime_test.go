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
)

// fakeEngine answers /info with a registered runsc and container inspect with the runtime the
// engine "used"; it counts container removals.
func fakeEngine(t *testing.T, used string, removed *atomic.Int32) *client.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/info"):
			_ = json.NewEncoder(w).Encode(map[string]any{"Runtimes": map[string]any{"runsc": map[string]string{"path": "/usr/local/bin/runsc"}}, "NCPU": 2})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json"):
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "c1", "HostConfig": map[string]any{"Runtime": used}})
		case r.Method == http.MethodDelete:
			removed.Add(1)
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
	return cli
}

// Podman's compat API ignores HostConfig.Runtime, so a Podman node never reports runsc even when
// the engine lists it; Docker reports what it lists.
func TestCapabilitiesRunscPerEngine(t *testing.T) {
	for _, tc := range []struct {
		kind engine.Kind
		want bool
	}{{engine.Docker, true}, {engine.Podman, false}} {
		var removed atomic.Int32
		r := &Runtime{cli: fakeEngine(t, "", &removed), engine: engine.Config{Kind: tc.kind}, log: slog.New(slog.DiscardHandler)}
		c, err := r.Capabilities(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if c.Runsc != tc.want {
			t.Fatalf("%s: Runsc = %v, want %v", tc.kind, c.Runsc, tc.want)
		}
	}
}

// A container created with another runtime than asked for is removed, never started.
func TestCheckRuntimeFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name, want, used string
		ok               bool
	}{
		{"no runtime asked", "", "oci", true},
		{"runsc honoured", RuntimeGVisor, RuntimeGVisor, true},
		{"runsc ignored (podman compat)", RuntimeGVisor, "oci", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var removed atomic.Int32
			r := &Runtime{cli: fakeEngine(t, tc.used, &removed), engine: engine.Config{Kind: engine.Podman}, log: slog.New(slog.DiscardHandler)}
			err := r.checkRuntime(context.Background(), "c1", tc.want)
			if (err == nil) != tc.ok {
				t.Fatalf("err = %v, want ok=%v", err, tc.ok)
			}
			if wantRemoved := int32(map[bool]int{true: 0, false: 1}[tc.ok]); removed.Load() != wantRemoved {
				t.Fatalf("removed %d containers, want %d", removed.Load(), wantRemoved)
			}
		})
	}
}
