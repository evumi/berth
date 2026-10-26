package backup

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agentpb"
)

// The S3 endpoint is tenant input: the host must not upload to (or probe) the LAN, the mesh,
// metadata services or itself unless the operator allows private addresses.
func TestS3EndpointRefusesPrivateTargets(t *testing.T) {
	// a listener on loopback that would answer if the dial were allowed
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	eps := []string{"http://" + ln.Addr().String(), "http://localhost:9000", "http://10.0.0.9:9000", "http://169.254.169.254", "http://100.64.0.3:9000", "http://[fd7a:115c:a1e0::3]:9000"}
	for _, ep := range eps {
		err := CheckEndpoint(context.Background(), &agentpb.S3Target{Endpoint: ep}, netguard.Policy{})
		if !errors.Is(err, netguard.ErrNotAllowed) {
			t.Errorf("CheckEndpoint(%s) = %v", ep, err)
		}
		if err != nil && strings.Contains(err.Error(), strings.TrimPrefix(ep, "http://")) {
			t.Errorf("error reveals the endpoint address: %v", err)
		}
		// the dialer refuses too, whatever the name resolved to at check time
		res, err := (&http.Client{Transport: guardedTransport(netguard.Policy{})}).Get(ep)
		if err == nil {
			res.Body.Close()
			t.Errorf("%s: dial allowed", ep)
		} else if !errors.Is(err, netguard.ErrNotAllowed) {
			t.Errorf("%s: err = %v", ep, err)
		}
	}
	if err := CheckEndpoint(context.Background(), &agentpb.S3Target{Endpoint: "http://10.0.0.9:9000"}, netguard.Policy{AllowPrivate: true}); err != nil {
		t.Errorf("LAN S3 refused with AllowPrivate: %v", err)
	}
}
