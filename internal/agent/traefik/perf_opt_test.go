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

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/http/services" {
			listCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("[]"))
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/http/services/") {
			name := strings.TrimPrefix(r.URL.Path, "/api/http/services/")
			// Traefik loads the document between the first and the second question.
			if singleCalls.Add(1) == 1 {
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
	// Only a second question asked well before PollInterval can confirm in time.
	w.PollInterval = time.Minute
	w.ConfirmTimeout = 10 * time.Second

	res, warn, err := w.Apply(context.Background(), &agentpb.ApplyRoutes{
		Version:        "1",
		TraefikYaml:    []byte("http: {}\n"),
		ExpectServices: []string{"berth-config-deadbeef"},
	})
	if err != nil || warn != "" || !res.GetConfirmed() {
		t.Fatalf("res=%+v warn=%q err=%v", res, warn, err)
	}
	if listCalls.Load() != 0 {
		t.Fatalf("expected 0 listServices calls when single-service endpoint works, got %d", listCalls.Load())
	}
	if n := singleCalls.Load(); n != 2 {
		t.Fatalf("expected 2 single-service calls, got %d", n)
	}
	// Persistent default HTTP client reused across Apply calls.
	c1 := w.httpClient()
	c2 := w.httpClient()
	if c1 == nil || c1 != c2 {
		t.Fatal("expected persistent http.Client on Writer")
	}
}

// configReplaced backdates berth.yaml and returns a check of whether an apply replaced it.
func configReplaced(t *testing.T, w *Writer) func() bool {
	t.Helper()
	cfg := filepath.Join(w.Dir, configFile)
	past := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(cfg, past, past); err != nil {
		t.Fatal(err)
	}
	return func() bool {
		st, err := os.Stat(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return !st.ModTime().Equal(past)
	}
}

// Traefik only watches berth.yaml. When a rotation fails between the certificate and its key,
// the retry must still replace berth.yaml, even if both files are in place by then.
func TestApplyReloadsAfterAFailureBetweenCertAndKey(t *testing.T) {
	ft := newFakeTraefik(t)
	ft.services.Store([]string{"svc-a@file"})
	w := newWriter(t, ft.srv.URL)
	apply := func(version, cert, key string) error {
		_, _, err := w.Apply(context.Background(), &agentpb.ApplyRoutes{
			Version: version, TraefikYaml: []byte("http: {}\n"), ExpectServices: []string{"svc-a"},
			Certs: []*agentpb.CertFile{{Name: "c", CertPem: []byte(cert), KeyPem: []byte(key)}},
		})
		return err
	}
	if err := apply("1", "cert 1", "key 1"); err != nil {
		t.Fatal(err)
	}
	replaced := configReplaced(t, w)

	key := filepath.Join(w.Dir, certsDir, "c.key")
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(key, "in-the-way"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := apply("2", "cert 2", "key 2"); err == nil {
		t.Fatal("the key could not be written, but the apply succeeded")
	}
	if err := os.RemoveAll(key); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, []byte("key 2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := apply("2", "cert 2", "key 2"); err != nil {
		t.Fatal(err)
	}
	if !replaced() {
		t.Fatal("Traefik was never told about the new certificate")
	}
}

// With nothing to expect there is no evidence that Traefik loaded the document, so the next
// apply writes it again.
func TestApplyWithoutExpectedServicesProvesNothing(t *testing.T) {
	w := newWriter(t, newFakeTraefik(t).srv.URL)
	for _, version := range []string{"1", "2"} {
		var replaced func() bool
		if version == "2" {
			replaced = configReplaced(t, w)
		}
		res, warn, err := w.Apply(context.Background(), &agentpb.ApplyRoutes{Version: version, TraefikYaml: []byte("http: {}\n")})
		if err != nil || warn != "" || !res.GetConfirmed() {
			t.Fatalf("apply %s: res=%+v warn=%q err=%v", version, res, warn, err)
		}
		if replaced != nil && !replaced() {
			t.Fatal("an unproven document was not written again")
		}
	}
}
