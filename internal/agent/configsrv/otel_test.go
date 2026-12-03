package configsrv

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
)

func TestOtelGRPCStdlibH2CAndRejectsHTTP1Upgrade(t *testing.T) {
	ctx := context.Background()
	httpPort := freePort(t)
	grpcPort := freePort(t)
	d := &fakeDocker{nets: map[string]Net{
		"berth-enva": {Name: "berth-enva", Gateways: []netip.Addr{netip.MustParseAddr("127.0.0.1")}},
	}}

	var gotNetwork atomic.Value
	s := New(Config{
		Port:         httpPort,
		Docker:       d,
		OtelGRPCPort: grpcPort,
		OtelGRPCHandler: func(w http.ResponseWriter, r *http.Request, network string) {
			gotNetwork.Store(network)
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Trailer", "Grpc-Status")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte{0, 0, 0, 0, 0})
			w.Header().Set("Grpc-Status", "0")
		},
	})
	defer s.Close()
	if err := s.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	hp := s.OtelGRPCURL("berth-enva")
	if hp == "" {
		t.Fatal("OtelGRPCURL empty")
	}

	// 1. Prior-knowledge HTTP/2 (h2c) request succeeds and delivers trailers.
	p := new(http.Protocols)
	p.SetUnencryptedHTTP2(true)
	h2cClient := &http.Client{
		Transport: &http.Transport{Protocols: p},
		Timeout:   5 * time.Second,
	}
	defer h2cClient.CloseIdleConnections()

	req, err := http.NewRequest(http.MethodPost, "http://"+hp+"/opentelemetry.proto.collector.trace.v1.TraceService/Export", bytes.NewReader([]byte{0, 0, 0, 0, 0}))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("TE", "trailers")
	resp, err := h2cClient.Do(req)
	if err != nil {
		t.Fatalf("h2c request failed: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 2 {
		t.Fatalf("unexpected response: status=%d proto=%s", resp.StatusCode, resp.Proto)
	}
	if gs := resp.Trailer.Get("Grpc-Status"); gs != "0" {
		t.Fatalf("Grpc-Status trailer = %q, want 0", gs)
	}
	if got, _ := gotNetwork.Load().(string); got != "berth-enva" {
		t.Fatalf("bridge network = %q, want berth-enva", got)
	}

	// 2. HTTP/1.1 Upgrade: h2c must not be accepted (no h2c.NewHandler unbounded io.ReadAll).
	conn, err := net.DialTimeout("tcp", hp, 2*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", hp, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = io.WriteString(conn, "POST /opentelemetry.proto.collector.trace.v1.TraceService/Export HTTP/1.1\r\nHost: "+hp+"\r\nConnection: Upgrade, HTTP2-Settings\r\nUpgrade: h2c\r\nHTTP2-Settings: AAMAAABkAAQAAP__\r\nContent-Length: 5\r\n\r\nhello")
	buf := make([]byte, 512)
	n, _ := conn.Read(buf)
	if bytes.Contains(buf[:n], []byte("101 Switching Protocols")) {
		t.Fatalf("server unexpectedly accepted HTTP/1.1 Upgrade: h2c: %q", string(buf[:n]))
	}

	// 3. Close shuts down the listener cleanly.
	s.Close()
	if c, err := net.DialTimeout("tcp", hp, 200*time.Millisecond); err == nil {
		c.Close()
		t.Fatal("otel gRPC listener still open after Close")
	}
}

func TestPlannedOtelEndpointsLazyBridge(t *testing.T) {
	ctx := context.Background()
	// 198.51.100.1 is TEST-NET-2 (not assigned locally), mimicking a Podman netavark lazy bridge
	// whose gateway IP is declared in network inspection before the first container starts.
	d := &fakeDocker{nets: map[string]Net{
		"berth-lazy": {Name: "berth-lazy", Gateways: []netip.Addr{netip.MustParseAddr("198.51.100.1")}},
	}}
	s := New(Config{
		Port:         7300,
		KVPort:       7301,
		KVReadPort:   7302,
		Docker:       d,
		OtelGRPCPort: 7303,
		OtelGRPCHandler: func(w http.ResponseWriter, r *http.Request, network string) {
			w.WriteHeader(http.StatusOK)
		},
	})
	defer s.Close()

	// Active bind cannot succeed before the kernel creates the bridge IP.
	if got := s.Network(ctx, "berth-lazy"); got != "" {
		t.Fatalf("expected empty active Network() on unbound bridge, got %q", got)
	}
	// Planned helpers still predict the bridge endpoints so container #1 receives real URLs.
	if gw := s.PlannedGateway(ctx, "berth-lazy"); gw != "198.51.100.1" {
		t.Fatalf("planned gateway = %q, want 198.51.100.1", gw)
	}
	if cfgURL := s.PlannedConfigURL(ctx, "berth-lazy"); cfgURL != "http://198.51.100.1:7300" {
		t.Fatalf("planned config URL = %q, want http://198.51.100.1:7300", cfgURL)
	}
	kvHP, kvReadHP := s.PlannedKVEndpoints(ctx, "berth-lazy")
	if kvHP != "198.51.100.1:7301" || kvReadHP != "198.51.100.1:7302" {
		t.Fatalf("planned KV = (%q, %q), want (198.51.100.1:7301, 198.51.100.1:7302)", kvHP, kvReadHP)
	}
	httpBase, grpcHP := s.PlannedOtelEndpoints(ctx, "berth-lazy")
	if httpBase != "http://198.51.100.1:7300" {
		t.Fatalf("planned httpBase = %q, want http://198.51.100.1:7300", httpBase)
	}
	if grpcHP != "198.51.100.1:7303" {
		t.Fatalf("planned grpcHP = %q, want 198.51.100.1:7303", grpcHP)
	}
}
