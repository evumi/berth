package core

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestSandboxPreviewPortJSONStripsInternalFields(t *testing.T) {
	p := SandboxPreviewPort{
		ContainerPort: 5173,
		HostPort:      41234,
		BackendAddr:   "100.64.0.2:41234",
		Hostname:      "abcd1234-5173.acme.preview.berth.test",
		Protected:     true,
		TokenHash:     "deadbeefsecret",
		CreatedAt:     time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC),
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	raw := string(b)
	for _, forbidden := range []string{"host_port", "backend_addr", "token_hash", "100.64.0.2", "41234", "deadbeefsecret"} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("SandboxPreviewPort JSON leaked %q: %s", forbidden, raw)
		}
	}
	var decoded SandboxPreviewPort
	if err := json.Unmarshal(b, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.ContainerPort != 5173 || decoded.Hostname != p.Hostname || !decoded.Protected ||
		decoded.HostPort != 0 || decoded.BackendAddr != "" || decoded.TokenHash != "" {
		t.Fatalf("unexpected decoded SandboxPreviewPort: %+v", decoded)
	}
}

func TestMaxSandboxTmpfsDiskMB(t *testing.T) {
	cases := []struct {
		mem  int
		want int
	}{
		{0, DefaultSandboxDiskMB},
		{128, 96},
		{256, 192},
		{512, 384},
		{1024, 768},
		{8192, MaxSandboxDiskMBLimit},
		{16384, MaxSandboxDiskMBLimit},
	}
	for _, tc := range cases {
		if got := MaxSandboxTmpfsDiskMB(tc.mem); got != tc.want {
			t.Errorf("MaxSandboxTmpfsDiskMB(%d) = %d, want %d", tc.mem, got, tc.want)
		}
	}
}

func TestSandboxEgressSecretInputUnmarshalJSON(t *testing.T) {
	var canonical SandboxEgressSecretInput
	if err := json.Unmarshal([]byte(`{"name":"api","target_base_url":"https://api.example.com","header_name":"Authorization","header_prefix":"Bearer ","secret_value":"sk_canon"}`), &canonical); err != nil {
		t.Fatal(err)
	}
	if canonical.Value != "sk_canon" {
		t.Fatalf("canonical Value = %q, want sk_canon", canonical.Value)
	}
	var legacy SandboxEgressSecretInput
	if err := json.Unmarshal([]byte(`{"name":"api","target_base_url":"https://api.example.com","header_name":"Authorization","value":"sk_alias"}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.Value != "sk_alias" {
		t.Fatalf("legacy alias Value = %q, want sk_alias", legacy.Value)
	}
	b, err := json.Marshal(canonical)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"secret_value":"sk_canon"`) {
		t.Fatalf("marshaled JSON missing canonical secret_value: %s", string(b))
	}
}
