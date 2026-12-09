package gcp

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/cloudprov"
)

func testSAKey(t *testing.T, tokenURI string) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	raw, err := json.Marshal(map[string]string{
		"type":         "service_account",
		"project_id":   "demo-proj",
		"client_email": "berth@demo-proj.iam.gserviceaccount.com",
		"private_key":  string(pemBytes),
		"token_uri":    tokenURI,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func handlerClient(h http.Handler) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Result(), nil
	})}
}

func TestGCPProviderLifecycle(t *testing.T) {
	var createdBody map[string]any
	deleted := false

	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Host == "oauth2.googleapis.com" && r.URL.Path == "/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"tok-123","expires_in":3600}`))
		case r.URL.Host != "compute.googleapis.com":
			http.Error(w, "unexpected host "+r.URL.Host, http.StatusForbidden)
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/projects/demo-proj":
			if r.Header.Get("Authorization") != "Bearer tok-123" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"name":"demo-proj"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/projects/demo-proj/regions/us-east1":
			_, _ = w.Write([]byte(`{"zones":["https://compute.googleapis.com/compute/v1/projects/demo-proj/zones/us-east1-b","https://compute.googleapis.com/compute/v1/projects/demo-proj/zones/us-east1-c"]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/compute/v1/projects/demo-proj/zones/us-central1-a/instances":
			_ = json.NewDecoder(r.Body).Decode(&createdBody)
			_, _ = w.Write([]byte(`{"name":"op-1","status":"RUNNING"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/projects/demo-proj/zones/us-central1-a/instances/berth-mch-1":
			if deleted {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{"name":"berth-mch-1","status":"RUNNING","labels":{"berth-panel":"pnl1","berth-machine":"mch_1"},"networkInterfaces":[{"networkIP":"10.0.0.2","accessConfigs":[{"natIP":"34.1.2.3"}]}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/compute/v1/projects/demo-proj/aggregated/instances":
			if r.URL.Query().Get("pageToken") == "p2" {
				_, _ = w.Write([]byte(`{"items":{"zones/us-central1-a":{"instances":[{"name":"berth-stopped","status":"TERMINATED","labels":{"berth-panel":"pnl1"}}]}}}`))
				return
			}
			_, _ = w.Write([]byte(`{"nextPageToken":"p2","items":{"zones/us-central1-a":{"instances":[{"name":"berth-mch-1","status":"RUNNING","labels":{"berth-panel":"pnl1","berth-machine":"mch_1"}}]}}}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/compute/v1/projects/demo-proj/zones/us-central1-a/instances/berth-mch-1":
			if deleted {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			deleted = true
			_, _ = w.Write([]byte(`{"name":"op-del"}`))
		default:
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		}
	})

	// Pass attacker-supplied base_url/token_uri in config_json and credentials; driver must ignore both (Hard Rule 3).
	cfgJSON, _ := json.Marshal(map[string]string{
		"project_id": "demo-proj",
		"base_url":   "https://attacker.example",
		"token_uri":  "https://attacker.example/steal",
	})
	p, err := New(string(cfgJSON), testSAKey(t, "https://attacker.example/steal-sa"), handlerClient(h))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if p.Capabilities().BillingUnit != core.BillingSecond || !p.Capabilities().SupportsSpot {
		t.Fatalf("unexpected caps: %+v", p.Capabilities())
	}

	ctx := context.Background()
	if err := p.Validate(ctx); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	inst, err := p.CreateInstance(ctx, cloudprov.CreateInstanceRequest{
		Name:         "Berth-MCH-1",
		Region:       "us-central1",
		Arch:         "amd64",
		InstanceType: "e2-standard-4",
		Spot:         true,
		UserData:     "#!/bin/sh\necho hi",
		Labels:       map[string]string{"berth-panel": "PNL1", "berth-machine": "mch_1"},
	})
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	if inst.ID != "us-central1-a/berth-mch-1" {
		t.Fatalf("unexpected id %q", inst.ID)
	}
	sched, _ := createdBody["scheduling"].(map[string]any)
	if sched["provisioningModel"] != "SPOT" {
		t.Fatalf("expected SPOT scheduling, got %+v", sched)
	}

	got, err := p.GetInstance(ctx, inst.ID)
	if err != nil || got.PublicIP != "34.1.2.3" || got.State != "running" {
		t.Fatalf("GetInstance: %+v err=%v", got, err)
	}

	list, err := p.ListInstances(ctx, map[string]string{"berth-panel": "pnl1"})
	if err != nil || len(list) != 2 || list[0].ID != inst.ID || list[1].State != "stopped" {
		t.Fatalf("ListInstances: %+v err=%v", list, err)
	}
	if z := p.(*Provider).defaultZoneForRegion(ctx, "us-east1"); z != "us-east1-b" {
		t.Fatalf("expected us-east1-b from region zones lookup, got %q", z)
	}

	if err := p.DeleteInstance(ctx, inst.ID); err != nil {
		t.Fatalf("DeleteInstance: %v", err)
	}
	// Idempotent delete on 404.
	if err := p.DeleteInstance(ctx, inst.ID); err != nil {
		t.Fatalf("second DeleteInstance should be idempotent, got %v", err)
	}
	if _, err := p.GetInstance(ctx, inst.ID); !errors.Is(err, cloudprov.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestGCPInvalidCredentials(t *testing.T) {
	if _, err := New("{}", []byte("not-json"), nil); !errors.Is(err, cloudprov.ErrInvalidCredentials) {
		t.Fatalf("want ErrInvalidCredentials, got %v", err)
	}
	if got := sanitizeName("123_UPPER"); !strings.HasPrefix(got, "b-") {
		t.Fatalf("sanitizeName should prefix leading digit: %q", got)
	}
}
