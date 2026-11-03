package ingress

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/evumi/berth/internal/errorpage"
)

// berthServer builds an httptest TLS server that behaves like a prepared ingress's catch-all and
// panel relay health endpoint, so verifyIngress can be exercised without a real Traefik/network
// dial (Manager.probe hardcodes port 443 and dials an IP directly, which an httptest server
// cannot stand in for; verifyIngress factors out everything after the client is built).
func berthServer(t *testing.T, berthID string, healthStatus int) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/healthz":
			w.WriteHeader(healthStatus)
		default:
			w.Header().Set("X-Berth-Id", berthID)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestVerifyIngressAcceptsMatchingBerthID(t *testing.T) {
	srv := berthServer(t, errorpage.NodeTag("worker")+"::dep_1", http.StatusOK)
	host := strings.TrimPrefix(srv.URL, "https://")
	if err := verifyIngress(context.Background(), srv.Client(), host, "worker"); err != nil {
		t.Fatal(err)
	}
}
func TestVerifyIngressRejectsWrongBerthID(t *testing.T) {
	srv := berthServer(t, errorpage.NodeTag("someone-else")+"::dep_1", http.StatusOK)
	host := strings.TrimPrefix(srv.URL, "https://")
	if err := verifyIngress(context.Background(), srv.Client(), host, "worker"); err == nil {
		t.Fatal("accepted another node's identity")
	}
}
func TestVerifyIngressRejectsUnhealthyRelay(t *testing.T) {
	srv := berthServer(t, errorpage.NodeTag("worker")+"::dep_1", http.StatusServiceUnavailable)
	host := strings.TrimPrefix(srv.URL, "https://")
	if err := verifyIngress(context.Background(), srv.Client(), host, "worker"); err == nil {
		t.Fatal("accepted a non-200 panel relay health check")
	}
}

func TestVerifyIngressDistinguishesRelayFailureFromWrongNode(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Berth-Id", errorpage.NodeTag("worker")+"::")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	err := verifyIngress(context.Background(), srv.Client(), strings.TrimPrefix(srv.URL, "https://"), "worker")
	if err == nil || !strings.Contains(err.Error(), "panel relay returned HTTP 503") {
		t.Fatalf("lost relay diagnosis: %v", err)
	}
}
