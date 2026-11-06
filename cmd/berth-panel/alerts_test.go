package main

import (
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

type fakeBeats map[string]*agentpb.Heartbeat

func (f fakeBeats) LastHeartbeat(id string) (*agentpb.Heartbeat, bool) { h, ok := f[id]; return h, ok }

func TestNodeDisk(t *testing.T) {
	disk := nodeDisk(fakeBeats{
		"new":  {DiskTotalMb: 1000, DiskFreeMb: 150},
		"old":  {DiskFreeMb: 150}, // an agent that does not send the size
		"full": {DiskTotalMb: 1000, DiskFreeMb: 0},
	})
	tests := []struct {
		node string
		pct  float64
		ok   bool
	}{
		{"new", 85, true},
		{"full", 100, true},
		{"old", 0, false},
		{"missing", 0, false},
	}
	for _, tc := range tests {
		pct, ok := disk(tc.node)
		if pct != tc.pct || ok != tc.ok {
			t.Errorf("%s: %v %v", tc.node, pct, ok)
		}
	}
}
