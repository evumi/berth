package core

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCPURequestDefaultsAndExplicitReservation(t *testing.T) {
	for _, tt := range []struct{ limit, request, want int }{{1000, 0, 100}, {50, 0, 50}, {0, 0, 100}, {2000, 450, 450}} {
		if got := (Resources{CPUMilli: tt.limit, CPURequestMilli: tt.request}).CPURequest(); got != tt.want {
			t.Fatalf("%+v: %d", tt, got)
		}
	}
}

// MemoryRequestMB is server-owned (database proxies): a service's resources decoded from an API
// body or a stored row never carry it, so a tenant cannot lower the memory placement checks
// below its own limit.
func TestMemoryRequestIsNotDecoded(t *testing.T) {
	var r Resources
	if err := json.Unmarshal([]byte(`{"cpu_milli":500,"memory_mb":4096,"memory_request_mb":16}`), &r); err != nil {
		t.Fatal(err)
	}
	if r.MemoryRequest() != 4096 {
		t.Fatalf("memory request %d, want the limit 4096", r.MemoryRequest())
	}
	b, err := json.Marshal(Resources{MemoryMB: 128, MemoryRequestMB: 32})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "request_mb") {
		t.Fatalf("encoded %s", b)
	}
}

// Every pinned platform image lists well-formed amd64 and arm64 content ids, all distinct.
func TestPinnedContent(t *testing.T) {
	seen := map[string]bool{}
	for _, image := range PlatformImages {
		if !PlatformImage(image) || !strings.HasPrefix(PinnedIndexID(image), "sha256:") {
			t.Fatalf("%s", image)
		}
		for _, arch := range []string{"amd64", "arm64"} {
			ids := PinnedImageIDs(image, arch)
			if len(ids) != 2 {
				t.Fatalf("%s %s: %v", image, arch, ids)
			}
			for _, id := range append(ids, PinnedIndexID(image)) {
				if len(id) != len("sha256:")+64 || (seen[id] && id != PinnedIndexID(image)) {
					t.Fatalf("%s %s: %q", image, arch, id)
				}
				seen[id] = true
			}
		}
	}
	if PinnedImageIDs("haproxy:3.4.7-alpine", "") != nil || PinnedIndexID("haproxy:3.4.7-alpine") != "" {
		t.Fatal("a tag is not a pinned image")
	}
}
