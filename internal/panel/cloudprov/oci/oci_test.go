package oci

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

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func handlerClient(h http.Handler) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Result(), nil
	})}
}

func testOCICreds(t *testing.T) []byte {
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
	raw, _ := json.Marshal(map[string]string{
		"tenancy_ocid":     "ocid1.tenancy.oc1..aaa",
		"user_ocid":        "ocid1.user.oc1..bbb",
		"fingerprint":      "aa:bb:cc:dd",
		"private_key":      string(pemBytes),
		"region":           "us-ashburn-1",
		"compartment_ocid": "ocid1.compartment.oc1..ccc",
	})
	return raw
}

func TestOCIProviderLifecycle(t *testing.T) {
	var created map[string]any
	deleted := false

	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host != "iaas.us-ashburn-1.oraclecloud.com" && r.URL.Host != "iaas.eu-frankfurt-1.oraclecloud.com" {
			http.Error(w, "unexpected host "+r.URL.Host, http.StatusForbidden)
			return
		}
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, `Signature version="1"`) || !strings.Contains(auth, `algorithm="rsa-sha256"`) {
			http.Error(w, "unsigned", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/20160918/shapes":
			_, _ = w.Write([]byte(`[{"shape":"VM.Standard.A1.Flex","ocpus":4,"memoryInGBs":24}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/20160918/instances":
			if r.Header.Get("x-content-sha256") == "" {
				http.Error(w, "missing body hash", http.StatusBadRequest)
				return
			}
			_ = json.NewDecoder(r.Body).Decode(&created)
			_, _ = w.Write([]byte(`{"id":"ocid1.instance.oc1..xyz","displayName":"berth-arm-free","region":"us-ashburn-1","availabilityDomain":"AD-1","lifecycleState":"PROVISIONING","freeformTags":{"berth-panel":"pnl1"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/20160918/instances/ocid1.instance.oc1..xyz":
			if deleted {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{"id":"ocid1.instance.oc1..xyz","displayName":"berth-arm-free","region":"us-ashburn-1","availabilityDomain":"AD-1","lifecycleState":"RUNNING","freeformTags":{"berth-panel":"pnl1"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/20160918/instances":
			if r.URL.Host == "iaas.eu-frankfurt-1.oraclecloud.com" {
				_, _ = w.Write([]byte(`[{"id":"ocid1.instance.oc1..fra","displayName":"berth-fra","region":"eu-frankfurt-1","availabilityDomain":"AD-1","lifecycleState":"STOPPED","freeformTags":{"berth-panel":"pnl1"}}]`))
				return
			}
			if r.URL.Query().Get("page") == "p2" {
				_, _ = w.Write([]byte(`[{"id":"ocid1.instance.oc1..stopped","displayName":"berth-stopped","region":"us-ashburn-1","availabilityDomain":"AD-1","lifecycleState":"STOPPED","freeformTags":{"berth-panel":"pnl1"}}]`))
				return
			}
			w.Header().Set("opc-next-page", "p2")
			_, _ = w.Write([]byte(`[{"id":"ocid1.instance.oc1..xyz","displayName":"berth-arm-free","region":"us-ashburn-1","availabilityDomain":"AD-1","lifecycleState":"RUNNING","freeformTags":{"berth-panel":"pnl1"}}]`))
		case r.Method == http.MethodDelete && r.URL.Path == "/20160918/instances/ocid1.instance.oc1..xyz":
			if deleted {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			deleted = true
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "unexpected "+r.URL.Path, http.StatusNotFound)
		}
	})

	// base_url in config_json must be ignored (Hard Rule 3).
	p, err := New(`{"base_url":"https://attacker.example","availability_domain":"AD-1","subnet_ocid":"ocid1.subnet.oc1..sub"}`, testOCICreds(t), handlerClient(h))
	if err != nil {
		t.Fatal(err)
	}
	if p.Capabilities().BillingUnit != core.BillingSecond || !p.Capabilities().SupportsSpot {
		t.Fatalf("unexpected caps: %+v", p.Capabilities())
	}

	ctx := context.Background()
	if err := p.Validate(ctx); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	inst, err := p.CreateInstance(ctx, cloudprov.CreateInstanceRequest{
		Name:           "berth-arm-free",
		Region:         "us-ashburn-1",
		Arch:           "arm64",
		InstanceType:   "VM.Standard.A1.Flex",
		ImageRef:       "ocid1.image.oc1..img",
		Spot:           true,
		UserData:       "#!/bin/sh\necho oci",
		Labels:         map[string]string{"berth-panel": "pnl1"},
		ProviderConfig: map[string]any{"ocpus": 4, "memory_gb": 24},
	})
	if err != nil || inst.ID != "ocid1.instance.oc1..xyz" {
		t.Fatalf("CreateInstance: %+v err=%v", inst, err)
	}
	sc, _ := created["shapeConfig"].(map[string]any)
	if sc["ocpus"] != float64(4) || sc["memoryInGBs"] != float64(24) {
		t.Fatalf("expected Flex shapeConfig 4 OCPU / 24 GB, got %+v", sc)
	}
	if created["preemptibleInstanceConfig"] == nil {
		t.Fatal("expected preemptibleInstanceConfig when Spot=true")
	}
	got, err := p.GetInstance(ctx, inst.ID)
	if err != nil || got.State != "running" {
		t.Fatalf("GetInstance: %+v err=%v", got, err)
	}
	list, err := p.ListInstances(ctx, map[string]string{"berth-panel": "pnl1"})
	if err != nil || len(list) != 2 || list[1].State != "stopped" {
		t.Fatalf("ListInstances: %+v err=%v", list, err)
	}
	rl, ok := p.(cloudprov.RegionalLister)
	if !ok {
		t.Fatal("oci provider must implement RegionalLister")
	}
	fraList, err := rl.ListInstancesInRegion(ctx, "eu-frankfurt-1", map[string]string{"berth-panel": "pnl1"})
	if err != nil || len(fraList) != 1 || fraList[0].ID != "eu-frankfurt-1/ocid1.instance.oc1..fra" || fraList[0].State != "stopped" {
		t.Fatalf("ListInstancesInRegion: %+v err=%v", fraList, err)
	}
	if err := p.DeleteInstance(ctx, inst.ID); err != nil {
		t.Fatal(err)
	}
	if err := p.DeleteInstance(ctx, inst.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := p.GetInstance(ctx, inst.ID); !errors.Is(err, cloudprov.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}
