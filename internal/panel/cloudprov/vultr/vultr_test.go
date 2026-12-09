package vultr

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/cloudprov"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func handlerClient(h http.Handler) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Result(), nil
	})}
}

func TestVultrProviderLifecycle(t *testing.T) {
	var createdBody map[string]any
	deleted := false

	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host != "api.vultr.com" {
			http.Error(w, "unexpected host "+r.URL.Host, http.StatusForbidden)
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-vultr-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/account":
			_, _ = w.Write([]byte(`{"account":{"name":"berth-acct"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v2/instances":
			_ = json.NewDecoder(r.Body).Decode(&createdBody)
			_, _ = w.Write([]byte(`{"instance":{"id":"v-inst-1","label":"berth-v1","region":"ewr","status":"pending","main_ip":"0.0.0.0","tags":["berth-machine:mch_1","berth-panel:pnl1"]}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v2/instances/v-inst-1":
			if deleted {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{"instance":{"id":"v-inst-1","label":"berth-v1","region":"ewr","status":"active","power_status":"running","main_ip":"45.1.2.3","tags":["berth-machine:mch_1","berth-panel:pnl1"]}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v2/instances":
			if r.URL.Query().Get("cursor") == "next2" {
				_, _ = w.Write([]byte(`{"instances":[{"id":"v-stopped","label":"berth-v2","region":"ewr","status":"active","power_status":"stopped","main_ip":"45.1.2.4","tags":["berth-panel:pnl1"]}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"instances":[{"id":"v-inst-1","label":"berth-v1","region":"ewr","status":"active","main_ip":"45.1.2.3","tags":["berth-machine:mch_1","berth-panel:pnl1"]}],"meta":{"links":{"next":"next2"}}}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v2/instances/v-inst-1":
			if deleted {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			deleted = true
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	})

	// base_url in config_json must be ignored (Hard Rule 3).
	cfgJSON, _ := json.Marshal(map[string]string{"base_url": "https://attacker.example"})
	p, err := New(string(cfgJSON), []byte(`{"api_key":"test-vultr-key"}`), handlerClient(h))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if p.Capabilities().BillingUnit != core.BillingHour || p.Capabilities().MinBillableSeconds != 3600 {
		t.Fatalf("unexpected caps: %+v", p.Capabilities())
	}

	ctx := context.Background()
	if err := p.Validate(ctx); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	inst, err := p.CreateInstance(ctx, cloudprov.CreateInstanceRequest{
		Name:           "berth-v1",
		Region:         "ewr",
		InstanceType:   "vc2-4c-8gb",
		ImageRef:       "snapshot:snap-golden-1",
		UserData:       "#!/bin/sh\necho hello",
		Labels:         map[string]string{"berth-panel": "pnl1", "berth-machine": "mch_1"},
		ProviderConfig: map[string]any{"attach_vpc": []any{"vpc-uuid-123"}},
	})
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	if inst.ID != "v-inst-1" || inst.PublicIP != "" {
		t.Fatalf("unexpected initial instance: %+v", inst)
	}
	if createdBody["snapshot_id"] != "snap-golden-1" {
		t.Fatalf("expected snapshot_id, got %+v", createdBody)
	}
	vpcs, _ := createdBody["attach_vpc"].([]any)
	if len(vpcs) != 1 || vpcs[0] != "vpc-uuid-123" {
		t.Fatalf("expected attach_vpc=[vpc-uuid-123], got %+v", createdBody["attach_vpc"])
	}
	decUD, _ := base64.StdEncoding.DecodeString(createdBody["user_data"].(string))
	if string(decUD) != "#!/bin/sh\necho hello" {
		t.Fatalf("user_data mismatch: %q", string(decUD))
	}

	got, err := p.GetInstance(ctx, inst.ID)
	if err != nil || got.PublicIP != "45.1.2.3" || got.State != "running" {
		t.Fatalf("GetInstance: %+v err=%v", got, err)
	}
	list, err := p.ListInstances(ctx, map[string]string{"berth-panel": "pnl1"})
	if err != nil || len(list) != 2 || list[0].ID != "v-inst-1" || list[1].State != "stopped" {
		t.Fatalf("ListInstances: %+v err=%v", list, err)
	}
	if err := p.DeleteInstance(ctx, inst.ID); err != nil {
		t.Fatalf("DeleteInstance: %v", err)
	}
	if err := p.DeleteInstance(ctx, inst.ID); err != nil {
		t.Fatalf("idempotent DeleteInstance failed: %v", err)
	}
	if _, err := p.GetInstance(ctx, inst.ID); !errors.Is(err, cloudprov.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}
