package main

import (
	"slices"
	"testing"
)

// The final snapshot comes from the retired panel only: a public URL would wait on an ingress
// relay that has no healthy origin, about a minute per attempt, so with a private address the
// final stage skips it. Earlier stages use every address.
func TestMoveInSources(t *testing.T) {
	a := &autoMoveIn{from: []string{"http://10.77.0.3:7000", "https://berth.example.com"}}
	if got := a.sources("final"); !slices.Equal(got, []string{"http://10.77.0.3:7000"}) {
		t.Fatalf("final: %v", got)
	}
	if got := a.sources("prep"); len(got) != 2 {
		t.Fatalf("prep: %v", got)
	}
	public := &autoMoveIn{from: []string{"https://berth.example.com"}}
	if got := public.sources("final"); len(got) != 1 {
		t.Fatalf("public only: %v", got)
	}
}
