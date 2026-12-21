package panelrelay

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

func TestNeverForwardsBeforeFirstReadinessProbe(t *testing.T) {
	probeStarted := make(chan struct{}, 1)
	releaseProbe := make(chan struct{})
	p := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == testHealth {
			select {
			case probeStarted <- struct{}{}:
			default:
			}
			select {
			case <-releaseProbe:
			case <-req.Context().Done():
			}
			return
		}
		_, _ = io.WriteString(w, "forwarded")
	}))
	defer p.Close()
	defer close(releaseProbe)
	r, base := startRelay(t, Config{ProbeInterval: time.Hour}, p.URL)
	<-probeStarted
	if r.Status()[0].Healthy {
		t.Fatal("unprobed backend is healthy")
	}
	done := make(chan string, 1)
	go func() { _, body, _ := fetch(base, nil); done <- body }()
	waitFor(t, "request to wait", func() bool { return r.waiting.Load() == 1 })
	select {
	case body := <-done:
		t.Fatalf("forwarded before readiness: %q", body)
	default:
	}
	releaseProbe <- struct{}{}
	select {
	case body := <-done:
		if body != "forwarded" {
			t.Fatalf("body=%q", body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request did not resume")
	}
}

func TestRestoredBackendsMustBeProbed(t *testing.T) {
	state := filepath.Join(t.TempDir(), "relay.json")
	cfg := Config{StateFile: state, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	r := New(cfg)
	if err := r.Apply(&agentpb.PanelRelay{Backends: []string{"http://127.0.0.1:7000"}}); err != nil {
		t.Fatal(err)
	}
	if r.Status()[0].Healthy || New(cfg).Status()[0].Healthy {
		t.Fatal("new or restored origin healthy without probing")
	}
}

func TestHealthRedirectCannotMakeDrainingPanelReady(t *testing.T) {
	p := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == testHealth {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer p.Close()
	r := New(Config{})
	if ok, answered, _, _ := r.checkHealth(context.Background(), p.URL+testHealth); ok || !answered {
		t.Fatalf("redirect: ok=%v answered=%v; it is an explicit not-ready answer", ok, answered)
	}
}

func TestPOSTDialFailureReusesUntouchedBody(t *testing.T) {
	bad := newFakePanel(t, http.StatusOK, nil)
	good := newFakePanel(t, http.StatusOK, func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		_, _ = w.Write(body)
	})
	r, base := startRelay(t, Config{ProbeInterval: time.Hour}, bad.URL, good.URL)
	waitFor(t, "healthy backends", func() bool { s := r.Status(); return s[0].Healthy && s[1].Healthy })
	bad.srv.Close()
	resp, err := http.Post(base+"/mutation", "text/plain", strings.NewReader("one mutation"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "one mutation" || good.hits.Load() != 1 {
		t.Fatalf("status=%d body=%q hits=%d", resp.StatusCode, body, good.hits.Load())
	}
}

func TestPOSTAcceptedThenDisconnectedNeverReplays(t *testing.T) {
	bad := newFakePanel(t, http.StatusOK, func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		c, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			_ = c.Close()
		}
	})
	good := newFakePanel(t, http.StatusOK, nil)
	r, base := startRelay(t, Config{ProbeInterval: time.Hour}, bad.URL, good.URL)
	waitFor(t, "healthy backends", func() bool { s := r.Status(); return s[0].Healthy && s[1].Healthy })
	resp, err := http.Post(base+"/mutation", "text/plain", strings.NewReader("one mutation"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 502 || bad.hits.Load() != 1 || good.hits.Load() != 0 {
		t.Fatalf("status=%d first=%d second=%d", resp.StatusCode, bad.hits.Load(), good.hits.Load())
	}
}

func TestCanceledRequestNeverPicksEvenHealthyBackend(t *testing.T) {
	r := New(Config{})
	r.backends = []*backend{{origin: "http://127.0.0.1:7000", healthy: true}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.pick(ctx, true); err != context.Canceled {
		t.Fatalf("pick=%v", err)
	}
}

func TestListenRejectsNonLoopback(t *testing.T) {
	r := New(Config{Addr: "0.0.0.0:18091"})
	if ln, err := r.Listen(); err == nil {
		ln.Close()
		t.Fatal("public relay accepted")
	}
}

// Keep the transport safety check independent of platform-specific error strings.
func TestRetryOnlyRecognizesDialFailures(t *testing.T) {
	for _, op := range []string{"read", "write", "remote error", "dial"} {
		err := &net.OpError{Op: op, Net: "tcp", Err: io.EOF}
		if isDialError(err) != (op == "dial") {
			t.Fatalf("operation %q classified incorrectly", op)
		}
	}
}
