package hetzner

import (
	"context"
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

func TestHetznerProviderLifecycle(t *testing.T) {
	var created map[string]any
	deleted := false

	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host != "api.hetzner.cloud" {
			http.Error(w, "unexpected host "+r.URL.Host, http.StatusForbidden)
			return
		}
		if r.Header.Get("Authorization") != "Bearer hcloud-tok-123" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/locations":
			_, _ = w.Write([]byte(`{"locations":[{"name":"fsn1","description":"Falkenstein"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/server_types":
			if r.URL.Query().Get("per_page") != "50" {
				http.Error(w, "per_page must be <= 50", http.StatusUnprocessableEntity)
				return
			}
			_, _ = w.Write([]byte(`{"server_types":[{"name":"cax21","cores":4,"memory":8,"architecture":"arm","prices":[{"location":"fsn1","price_hourly":{"gross":"0.0110"}}]}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/servers":
			_ = json.NewDecoder(r.Body).Decode(&created)
			_, _ = w.Write([]byte(`{"server":{"id":42,"name":"berth-hz-1","status":"initializing","labels":{"berth-panel":"pnl1"},"datacenter":{"location":{"name":"fsn1"}},"public_net":{"ipv4":{"ip":"95.1.2.3"}}}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/servers/42":
			if deleted {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{"server":{"id":42,"name":"berth-hz-1","status":"running","labels":{"berth-panel":"pnl1"},"datacenter":{"location":{"name":"fsn1"}},"public_net":{"ipv4":{"ip":"95.1.2.3"}}}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/servers":
			if r.URL.Query().Get("page") == "2" {
				_, _ = w.Write([]byte(`{"servers":[{"id":43,"name":"berth-hz-off","status":"off","labels":{"berth-panel":"pnl1"},"datacenter":{"location":{"name":"fsn1"}}}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"servers":[{"id":42,"name":"berth-hz-1","status":"running","labels":{"berth-panel":"pnl1"},"datacenter":{"location":{"name":"fsn1"}},"public_net":{"ipv4":{"ip":"95.1.2.3"}}}],"meta":{"pagination":{"next_page":2}}}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/servers/42":
			if deleted {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			deleted = true
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "unexpected "+r.URL.Path, http.StatusNotFound)
		}
	})

	// base_url in config_json must be ignored (Hard Rule 3).
	p, err := New(`{"base_url":"https://attacker.example"}`, []byte(`hcloud-tok-123`), handlerClient(h))
	if err != nil {
		t.Fatal(err)
	}
	if p.Capabilities().BillingUnit != core.BillingHour {
		t.Fatalf("expected BillingHour, got %+v", p.Capabilities())
	}

	ctx := context.Background()
	if err := p.Validate(ctx); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	inst, err := p.CreateInstance(ctx, cloudprov.CreateInstanceRequest{
		Name:         "berth-hz-1",
		Region:       "fsn1",
		InstanceType: "cax21",
		UserData:     "#!/bin/sh\necho hz",
		Labels:       map[string]string{"berth-panel": "pnl1"},
	})
	if err != nil || inst.ID != "42" {
		t.Fatalf("CreateInstance: %+v err=%v", inst, err)
	}
	if created["user_data"] != "#!/bin/sh\necho hz" {
		t.Fatalf("unexpected user_data: %+v", created["user_data"])
	}
	got, err := p.GetInstance(ctx, "42")
	if err != nil || got.PublicIP != "95.1.2.3" || got.State != "running" {
		t.Fatalf("GetInstance: %+v err=%v", got, err)
	}
	list, err := p.ListInstances(ctx, map[string]string{"berth-panel": "pnl1"})
	if err != nil || len(list) != 2 || list[1].State != "stopped" {
		t.Fatalf("ListInstances: %+v err=%v", list, err)
	}
	types, err := p.ListInstanceTypes(ctx, "fsn1")
	if err != nil || len(types) != 1 || types[0].ID != "cax21" {
		t.Fatalf("ListInstanceTypes: %+v err=%v", types, err)
	}
	if err := p.DeleteInstance(ctx, "42"); err != nil {
		t.Fatal(err)
	}
	if err := p.DeleteInstance(ctx, "42"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.GetInstance(ctx, "42"); !errors.Is(err, cloudprov.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}
