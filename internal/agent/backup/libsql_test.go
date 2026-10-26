package backup

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
)

func TestPlanLibSQL(t *testing.T) {
	p, err := Plan("libsql", map[string]string{"BERTH_DB_TOKEN": "tok-libsql-123"})
	if err != nil {
		t.Fatal(err)
	}
	if !p.httpDump || p.token != "tok-libsql-123" || len(p.argv) != 0 || len(p.env) != 0 {
		t.Fatalf("plan %+v", p)
	}
	if len(p.secrets) != 1 || p.secrets[0] != "tok-libsql-123" {
		t.Fatal("the token is not redacted")
	}
	for _, bad := range []string{"", "a b", "a\nInjected: x"} {
		if _, err := Plan("libsql", map[string]string{"BERTH_DB_TOKEN": bad}); err == nil {
			t.Errorf("token %q accepted", bad)
		}
	}
}

func TestHTTPAddrUsesBackendBinding(t *testing.T) {
	port, _ := network.PortFrom(libsqlPort, network.TCP)
	other, _ := network.PortFrom(5001, network.TCP)
	c := container.InspectResponse{NetworkSettings: &container.NetworkSettings{Ports: network.PortMap{
		// The external-access binding (unspecified address) comes first and must be skipped.
		port:  {{HostIP: netip.IPv4Unspecified(), HostPort: "20001"}, {HostIP: netip.MustParseAddr("100.64.0.7"), HostPort: "32801"}},
		other: {{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: "32802"}},
	}}}
	if addr, ok := httpAddr(c); !ok || addr != "100.64.0.7:32801" {
		t.Fatalf("addr %q %v", addr, ok)
	}
	c.NetworkSettings.Ports[port] = []network.PortBinding{{HostIP: netip.IPv6Unspecified(), HostPort: "20001"}}
	if _, ok := httpAddr(c); ok {
		t.Fatal("external binding used")
	}
	if _, ok := httpAddr(container.InspectResponse{}); ok {
		t.Fatal("no network settings")
	}
}

func TestFetchDump(t *testing.T) {
	const full = "PRAGMA foreign_keys=OFF;\nBEGIN TRANSACTION;\nCREATE TABLE t(x);\nCOMMIT;\n"
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/redirect":
			http.Redirect(w, r, "http://example.com/dump", http.StatusFound)
		case r.Header.Get("Authorization") != "Bearer good":
			http.Error(w, `{"error":"Unauthorized"}`, http.StatusUnauthorized)
		default:
			_, _ = w.Write([]byte(body))
		}
	}))
	defer srv.Close()
	ctx := context.Background()

	body = full
	var out bytes.Buffer
	if err := fetchDump(ctx, srv.URL+"/dump", "good", &out); err != nil || out.String() != full {
		t.Fatalf("dump %q %v", out.String(), err)
	}
	body = full[:len(full)-8]
	if err := fetchDump(ctx, srv.URL+"/dump", "good", &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("truncated dump: %v", err)
	}
	err := fetchDump(ctx, srv.URL+"/dump", "bad", &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") || strings.Contains(err.Error(), srv.Listener.Addr().String()) {
		t.Fatalf("refused token: %v", err)
	}
	if err := fetchDump(ctx, srv.URL+"/redirect", "good", &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "HTTP 302") {
		t.Fatalf("redirect followed: %v", err)
	}
	srv.Close()
	if err := fetchDump(ctx, srv.URL+"/dump", "good", &bytes.Buffer{}); err == nil || strings.Contains(err.Error(), srv.Listener.Addr().String()) {
		t.Fatalf("closed server: %v", err)
	}
}
