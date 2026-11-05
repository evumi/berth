package analytics

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/evumi/berth/internal/core"
)

type fakeIngressNodes []core.Node

func (f fakeIngressNodes) IngressNodes(context.Context) ([]core.Node, error) { return f, nil }

func TestDialIngressPicksAnsweringNode(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	old := ingressPort
	ingressPort = port
	defer func() { ingressPort = old }()
	dialer := &net.Dialer{Timeout: time.Second}

	tests := []struct {
		name  string
		nodes fakeIngressNodes
		ok    bool
	}{
		{"none connected", nil, false},
		{"no backend address", fakeIngressNodes{{ID: "a"}}, false},
		{"skips a node without an address", fakeIngressNodes{{ID: "a"}, {ID: "b", BackendIP: "127.0.0.1"}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn, err := dialIngress(context.Background(), dialer, tt.nodes)
			if tt.ok {
				if err != nil {
					t.Fatalf("dial: %v", err)
				}
				conn.Close()
				return
			}
			if !errors.Is(err, errNoIngress) {
				t.Fatalf("err = %v, want errNoIngress", err)
			}
		})
	}
}
