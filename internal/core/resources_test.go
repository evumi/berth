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

// Rows stored before memory reservations existed reserve their whole limit.
func TestMemoryRequest(t *testing.T) {
	for in, want := range map[string]int{
		`{"memory_mb":4096}`:                          4096,
		`{"memory_mb":4096,"memory_request_mb":1024}`: 1024,
		`{"memory_mb":512,"memory_request_mb":1024}`:  512, // never above the limit
	} {
		var r Resources
		if err := json.Unmarshal([]byte(in), &r); err != nil {
			t.Fatal(err)
		}
		if got := r.MemoryRequest(); got != want {
			t.Errorf("%s: %d, want %d", in, got, want)
		}
	}
	for limit, want := range map[int]int{16: 4, 1024: 256, 1025: 257} {
		if got := MinMemoryRequest(limit); got != want {
			t.Errorf("MinMemoryRequest(%d) = %d, want %d", limit, got, want)
		}
	}
}

// The kernel adds a process's share of the node's memory (in thousandths) to its score: a database
// using 40% of the node must still outlive a web service using 2%, and that one a preview.
func TestOOMScoreOrderHoldsForLargeDatabases(t *testing.T) {
	if OOMScoreHigh+400 >= OOMScoreNormal+20 || OOMScoreNormal+400 >= OOMScoreLow+20 {
		t.Fatalf("scores %d/%d/%d are too close", OOMScoreHigh, OOMScoreNormal, OOMScoreLow)
	}
}

func TestOOMScoreAdj(t *testing.T) {
	db := Source{Type: SourceDatabase}
	for _, tt := range []struct {
		name string
		svc  Service
		env  EnvKind
		want int
	}{
		{"web", Service{}, EnvProduction, OOMScoreNormal},
		{"database", Service{Source: db}, EnvProduction, OOMScoreHigh},
		{"platform", Service{Platform: PlatformValkey}, EnvProduction, OOMScoreHigh},
		{"explicit low database", Service{Source: db, Resources: Resources{MemoryPriority: MemoryPriorityLow}}, EnvProduction, OOMScoreLow},
		{"explicit high web", Service{Resources: Resources{MemoryPriority: MemoryPriorityHigh}}, EnvProduction, OOMScoreHigh},
		{"preview ignores high", Service{Source: db, Resources: Resources{MemoryPriority: MemoryPriorityHigh}}, EnvPreview, OOMScoreLow},
	} {
		if got := tt.svc.OOMScoreAdj(tt.env); got != tt.want {
			t.Errorf("%s: %d, want %d", tt.name, got, tt.want)
		}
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
