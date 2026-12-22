package registry

import (
	"archive/tar"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/client"
)

// fakeEngine answers the few Docker API calls Ensure makes for an existing container whose
// spec label matches, and records them in order.
type fakeEngine struct {
	mu      sync.Mutex
	spec    string
	running bool
	calls   []string
	files   []string
}

func (f *fakeEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json"):
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id":     "ctr1",
			"Config": map[string]any{"Labels": map[string]string{labelSpec: f.spec, LabelSystem: "registry"}},
			"State":  map[string]any{"Running": f.running},
		})
	case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/archive"):
		f.calls = append(f.calls, "copy")
		tr := tar.NewReader(r.Body)
		for {
			h, err := tr.Next()
			if err != nil {
				break
			}
			if h.Typeflag == tar.TypeReg {
				_, _ = io.Copy(io.Discard, tr)
				f.files = append(f.files, h.Name)
			}
		}
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/start"):
		f.calls = append(f.calls, "start")
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusInternalServerError)
	}
}

// A panel that died between creating the container and copying the TLS and auth files left a
// container that starts without them. The next process must copy them before starting it.
func TestEnsureCopiesMaterialBeforeStartingAStoppedContainer(t *testing.T) {
	for _, tc := range []struct {
		name      string
		running   bool
		wantCalls []string
	}{
		{"stopped", false, []string{"copy", "start"}},
		{"already running", true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := New(Config{DataDir: t.TempDir(), Addr: ":5000", HostFunc: func() string { return "100.64.0.1" }}, newSealer(t), testCA(t).IssueServerCert)
			if err != nil {
				t.Fatal(err)
			}
			m, err := r.material(r.Addr())
			if err != nil {
				t.Fatal(err)
			}
			eng := &fakeEngine{spec: m.spec, running: tc.running}
			srv := httptest.NewServer(eng)
			defer srv.Close()
			cli, err := client.New(client.WithHost(srv.URL), client.WithAPIVersion("1.51"))
			if err != nil {
				t.Fatal(err)
			}
			defer cli.Close()
			if _, err := r.Ensure(context.Background(), cli); err != nil {
				t.Fatal(err)
			}
			if strings.Join(eng.calls, ",") != strings.Join(tc.wantCalls, ",") {
				t.Fatalf("calls = %v, want %v", eng.calls, tc.wantCalls)
			}
			if len(tc.wantCalls) > 0 && strings.Join(eng.files, ",") != "berth/auth/htpasswd,berth/certs/tls.crt,berth/certs/tls.key" {
				t.Fatalf("copied %v", eng.files)
			}
		})
	}
}
