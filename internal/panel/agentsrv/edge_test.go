package agentsrv

import (
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agentpb"
)

func TestEdgeWarnings(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ingress bool
		st      *agentpb.EdgeStatus
		want    string // "" none, else a substring
	}{
		{"worker", false, nil, ""},
		{"running", true, &agentpb.EdgeStatus{Running: true, Port: 8090}, ""},
		{"older agent", true, nil, "older agent"},
		{"port busy", true, &agentpb.EdgeStatus{Port: 8090, Error: "edge: listen tcp 127.0.0.1:8090: bind: address already in use"}, "address already in use"},
	} {
		got := EdgeWarnings(tc.ingress, tc.st)
		if tc.want == "" && len(got) != 0 || tc.want != "" && (len(got) != 1 || !strings.HasPrefix(got[0], WarnNoEdge) || !strings.Contains(got[0], tc.want)) {
			t.Fatalf("%s: %v", tc.name, got)
		}
	}
}
