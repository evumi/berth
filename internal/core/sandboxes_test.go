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
