package traefik

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/evumi/berth/internal/agentpb"
)

func TestApplySkipsUnchangedBerthYaml(t *testing.T) {
	ft := newFakeTraefik(t)
	ft.services.Store([]string{"svc-a@file"})
	w := newWriter(t, ft.srv.URL)
	doc := []byte("http:\n  services:\n    svc-a:\n      loadBalancer: {}\n")

	res, warn, err := w.Apply(context.Background(), &agentpb.ApplyRoutes{
		Version: "1", TraefikYaml: doc, ExpectServices: []string{"svc-a"},
	})
	if err != nil || warn != "" || !res.GetConfirmed() {
		t.Fatalf("first apply: res=%+v warn=%q err=%v", res, warn, err)
	}
	cfgPath := filepath.Join(w.Dir, configFile)
	past := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(cfgPath, past, past); err != nil {
		t.Fatal(err)
	}
	// Re-applying identical YAML with a higher version must skip rewriting berth.yaml.
	res, warn, err = w.Apply(context.Background(), &agentpb.ApplyRoutes{
		Version: "2", TraefikYaml: doc, ExpectServices: []string{"svc-a"},
	})
	if err != nil || warn != "" || !res.GetConfirmed() {
		t.Fatalf("second apply: res=%+v warn=%q err=%v", res, warn, err)
	}
	st, err := os.Lstat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ModTime().Equal(past) {
		t.Fatalf("unchanged berth.yaml was rewritten: mtime=%v want=%v", st.ModTime(), past)
	}
}

func TestConfirmUsesSingleServiceEndpointAndBackoff(t *testing.T) {
	var listCalls atomic.Int32
	var singleCalls atomic.Int32
	var ready atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/http/services" {
			listCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("[]"))
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/http/services/") {
			name := strings.TrimPrefix(r.URL.Path, "/api/http/services/")
			singleCalls.Add(1)
			if !ready.Load() {
				http.Error(w, "service not found: "+name, http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"name": name})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	w := newWriter(t, srv.URL)
	w.PollInterval = 250 * time.Millisecond
	w.ConfirmTimeout = 2 * time.Second

	go func() {
		time.Sleep(40 * time.Millisecond)
		ready.Store(true)
	}()

	start := time.Now()
	res, warn, err := w.Apply(context.Background(), &agentpb.ApplyRoutes{
		Version:        "1",
		TraefikYaml:    []byte("http: {}\n"),
		ExpectServices: []string{"berth-config-deadbeef"},
	})
	elapsed := time.Since(start)
	if err != nil || warn != "" || !res.GetConfirmed() {
		t.Fatalf("res=%+v warn=%q err=%v", res, warn, err)
	}
	if listCalls.Load() != 0 {
		t.Fatalf("expected 0 listServices calls when single-service endpoint works, got %d", listCalls.Load())
	}
	if singleCalls.Load() < 2 {
		t.Fatalf("expected >=2 single-service calls, got %d", singleCalls.Load())
	}
	// With 25ms initial backoff instead of 250ms fixed poll, a 40ms reload confirms well under 200ms.
	if elapsed > 220*time.Millisecond {
		t.Fatalf("confirm took %v; expected fast initial 25ms backoff", elapsed)
	}
	// Persistent default HTTP client reused across Apply calls.
	c1 := w.httpClient()
	c2 := w.httpClient()
	if c1 == nil || c1 != c2 {
		t.Fatal("expected persistent http.Client on Writer")
	}
}
