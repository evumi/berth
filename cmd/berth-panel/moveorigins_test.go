package main

import (
	"slices"
	"testing"

	"github.com/evumi/berth/internal/core"
)

func TestMoveSourceURLs(t *testing.T) {
	const pub = "https://berth.example.com"
	for _, tc := range []struct {
		name, mesh, http, backend, public string
		want                              []string
		private                           bool
	}{
		{"mesh first", "100.64.0.1", "127.0.0.1:7000", "", pub, []string{"http://100.64.0.1:7000", pub}, true},
		{"no mesh, specific --http", "", "10.77.0.3:7000", "10.77.0.3", pub, []string{"http://10.77.0.3:7000", pub}, true},
		{"no mesh, wildcard uses backend ip", "", "0.0.0.0:7100", "10.77.0.3", pub, []string{"http://10.77.0.3:7100", pub}, true},
		{"no mesh, v6 wildcard", "", "[::]:7000", "10.77.0.3", pub, []string{"http://10.77.0.3:7000", pub}, true},
		{"no mesh, wildcard, no backend ip", "", "0.0.0.0:7000", "", pub, []string{pub}, false},
		{"no mesh, loopback", "", "127.0.0.1:7000", "10.77.0.3", pub, []string{pub}, false},
		{"no public url", "", "10.77.0.3:7000", "", "http://x", []string{"http://10.77.0.3:7000"}, true},
		{"nothing at all", "", "127.0.0.1:7000", "", "", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, private := moveSourceURLs(tc.mesh, tc.http, tc.backend, tc.public)
			if !slices.Equal(got, tc.want) || private != tc.private {
				t.Fatalf("got %v %v, want %v %v", got, private, tc.want, tc.private)
			}
		})
	}
}

func TestControlBackendIPSkipsLoopback(t *testing.T) {
	if got := controlBackendIP([]core.Node{{BackendIP: "127.0.0.1"}}); got != "" {
		t.Fatalf("got %q", got)
	}
}
