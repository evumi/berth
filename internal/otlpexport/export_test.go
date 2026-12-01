package otlpexport

import (
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestParseEndpoint(t *testing.T) {
	cases := []struct {
		name     string
		proto    string
		raw      string
		suffix   string
		wantURL  string
		wantHost string
		wantErr  bool
	}{
		{"http bare with traces suffix", "http", "https://otlp.example.com", "/v1/traces", "https://otlp.example.com/v1/traces", "otlp.example.com:443", false},
		{"http bare with signal name", "http", "https://otlp.example.com/", "logs", "https://otlp.example.com/v1/logs", "otlp.example.com:443", false},
		{"http base path plus suffix", "http", "https://otlp.example.com/otlp", "/v1/metrics", "https://otlp.example.com/otlp/v1/metrics", "otlp.example.com:443", false},
		{"http idempotent suffix", "http", "https://otlp.example.com/otlp/v1/traces", "/v1/traces", "https://otlp.example.com/otlp/v1/traces", "otlp.example.com:443", false},
		{"http no suffix trims slash", "http", "https://otlp.example.com/otlp/", "", "https://otlp.example.com/otlp", "otlp.example.com:443", false},
		{"http custom port", "http", "https://otlp.example.com:4318", "/v1/traces", "https://otlp.example.com:4318/v1/traces", "otlp.example.com:4318", false},
		{"grpc default port", "grpc", "https://otlp.example.com", "", "https://otlp.example.com", "otlp.example.com:443", false},
		{"grpc custom port", "grpc", "https://otlp.example.com:4317/", "", "https://otlp.example.com:4317", "otlp.example.com:4317", false},
		{"grpc rejects path", "grpc", "https://otlp.example.com:4317/v1/traces", "", "", "", true},
		{"grpc rejects query", "grpc", "https://otlp.example.com:4317?foo=1", "", "", "", true},
		{"rejects plain http", "http", "http://otlp.example.com", "/v1/traces", "", "", true},
		{"rejects userinfo", "http", "https://user:pass@otlp.example.com", "/v1/traces", "", "", true},
		{"rejects fragment", "http", "https://otlp.example.com#frag", "/v1/traces", "", "", true},
		{"rejects localhost", "http", "https://localhost:4318", "/v1/traces", "", "", true},
		{"rejects .local", "http", "https://collector.local", "/v1/traces", "", "", true},
		{"rejects .internal", "http", "https://collector.internal", "/v1/traces", "", "", true},
		{"rejects bad protocol", "udp", "https://otlp.example.com", "", "", "", true},
		{"rejects empty", "http", "", "", "", "", true},
		{"rejects too long", "http", "https://otlp.example.com/" + strings.Repeat("a", 2050), "", "", "", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ep, err := ParseEndpoint(tc.proto, tc.raw, tc.suffix)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %+v", ep)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if ep.URL.String() != tc.wantURL {
				t.Errorf("URL = %q, want %q", ep.URL.String(), tc.wantURL)
			}
			if ep.Host != tc.wantHost {
				t.Errorf("Host = %q, want %q", ep.Host, tc.wantHost)
			}
		})
	}
}

func TestSameOrigin(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"https://otlp.example.com/v1/traces", "https://otlp.example.com:443/v1/logs", true},
		{"https://OTLP.EXAMPLE.COM/a", "https://otlp.example.com/b", true},
		{"https://otlp.example.com:4318", "https://otlp.example.com:4317", false},
		{"https://otlp.example.com", "https://other.example.com", false},
		{"https://otlp.example.com", "http://otlp.example.com", false},
		{"not-a-url", "https://otlp.example.com", false},
	}
	for _, tc := range cases {
		if got := SameOrigin(tc.a, tc.b); got != tc.want {
			t.Errorf("SameOrigin(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestGuardSSRFBlocking(t *testing.T) {
	hostPublic := netip.MustParseAddr("198.51.100.1") // doc range, use a real public IP for local host test
	hostLocal := netip.MustParseAddr("1.1.1.1")
	g := Guard{
		LocalAddrs: func() []netip.Addr { return []netip.Addr{hostLocal, hostPublic} },
	}

	cases := []struct {
		name    string
		ip      string
		blocked bool
	}{
		{"loopback v4", "127.0.0.1", true},
		{"loopback v6", "::1", true},
		{"rfc1918 10/8", "10.0.0.5", true},
		{"rfc1918 172.16/12", "172.16.1.2", true},
		{"rfc1918 192.168/16", "192.168.1.1", true},
		{"cgnat mesh", "100.64.0.10", true},
		{"metadata link-local", "169.254.169.254", true},
		{"ipv6 ula", "fd00::1", true},
		{"ipv6 6to4", "2002:7f00:0001::1", true},
		{"ipv4-mapped loopback", "::ffff:127.0.0.1", true},
		{"panel host own public ip", "1.1.1.1", true},
		{"public ip allowed", "8.8.8.8", false},
		{"public v6 allowed", "2606:4700:4700::1111", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			addr := netip.MustParseAddr(tc.ip)
			if got := g.BlockedIP(addr); got != tc.blocked {
				t.Errorf("BlockedIP(%s) = %v, want %v", tc.ip, got, tc.blocked)
			}
			err := g.Control("tcp", net.JoinHostPort(tc.ip, "443"), nil)
			if tc.blocked && !errors.Is(err, ErrBlocked) {
				t.Errorf("Control(%s) err = %v, want ErrBlocked", tc.ip, err)
			}
			if !tc.blocked && err != nil {
				t.Errorf("Control(%s) err = %v, want nil", tc.ip, err)
			}
		})
	}

	// CheckHost blocks DNS names resolving to private IP and accepts public IP.
	ep, err := ParseEndpoint("http", "https://collector.example.com", "/v1/traces")
	if err != nil {
		t.Fatal(err)
	}
	gPrivDNS := Guard{
		LookupIP: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("10.0.0.1")}, nil
		},
	}
	if err := gPrivDNS.CheckHost(context.Background(), ep); err == nil {
		t.Fatal("expected CheckHost to block mixed public+private DNS answer")
	}
	gPubDNS := Guard{
		LocalAddrs: func() []netip.Addr { return nil },
		LookupIP: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
		},
	}
	if err := gPubDNS.CheckHost(context.Background(), ep); err != nil {
		t.Fatalf("expected public DNS answer to pass, got %v", err)
	}
}

func TestClassifyErrors(t *testing.T) {
	httpCases := []struct {
		code      int
		retryHdr  string
		wantClass string
		retryable bool
		retrySec  int
	}{
		{401, "", ClassAuth, false, 0},
		{403, "", ClassAuth, false, 0},
		{429, "15", ClassRateLimited, true, 15},
		{429, "999", ClassRateLimited, true, 60},
		{502, "", ClassUnavailable, true, 0},
		{503, "5", ClassUnavailable, true, 5},
		{504, "", ClassUnavailable, true, 0},
		{500, "", ClassServer, false, 0},
		{400, "", ClassRejected, false, 0},
		{302, "", ClassRejected, false, 0},
	}
	for _, tc := range httpCases {
		se := ClassifyHTTPStatus(tc.code, tc.retryHdr)
		if se.Class != tc.wantClass || se.Retryable != tc.retryable || int(se.RetryAfter/time.Second) != tc.retrySec {
			t.Errorf("ClassifyHTTPStatus(%d, %q) = %+v, want class=%s retryable=%v retrySec=%d",
				tc.code, tc.retryHdr, se, tc.wantClass, tc.retryable, tc.retrySec)
		}
	}

	grpcCases := []struct {
		code      int
		msg       string
		wantClass string
		retryable bool
	}{
		{int(codes.Unauthenticated), "", ClassAuth, false},
		{int(codes.PermissionDenied), "", ClassAuth, false},
		{int(codes.ResourceExhausted), "", ClassRateLimited, true},
		{int(codes.DeadlineExceeded), "", ClassTimeout, true},
		{int(codes.Unavailable), "backend restarting", ClassUnavailable, true},
		{int(codes.Unavailable), "no such host", ClassDNS, true},
		{int(codes.Unavailable), "x509: certificate expired", ClassTLS, false},
		{int(codes.Unavailable), "target resolves to a private or local address", ClassBlocked, false},
		{int(codes.Internal), "", ClassServer, false},
		{int(codes.InvalidArgument), "", ClassRejected, false},
	}
	for _, tc := range grpcCases {
		se := ClassifyGRPCStatus(tc.code, tc.msg)
		if se.Class != tc.wantClass || se.Retryable != tc.retryable {
			t.Errorf("ClassifyGRPCStatus(%d, %q) = %+v, want class=%s retryable=%v",
				tc.code, tc.msg, se, tc.wantClass, tc.retryable)
		}
	}

	if se := ClassifyNetErr(ErrBlocked); se.Class != ClassBlocked || se.Retryable {
		t.Errorf("ClassifyNetErr(ErrBlocked) = %+v", se)
	}
	if se := ClassifyNetErr(&net.DNSError{Err: "no such host", Name: "x.invalid"}); se.Class != ClassDNS || !se.Retryable {
		t.Errorf("ClassifyNetErr(DNSError) = %+v", se)
	}
	if se := ClassifyNetErr(context.DeadlineExceeded); se.Class != ClassTimeout || !se.Retryable {
		t.Errorf("ClassifyNetErr(DeadlineExceeded) = %+v", se)
	}
	if se := ClassifyNetErr(x509.UnknownAuthorityError{}); se.Class != ClassTLS || se.Retryable {
		t.Errorf("ClassifyNetErr(UnknownAuthority) = %+v", se)
	}
}

func TestExtractRejectedCountAllSignals(t *testing.T) {
	b1, _ := proto.Marshal(&coltracepb.ExportTraceServiceResponse{
		PartialSuccess: &coltracepb.ExportTracePartialSuccess{RejectedSpans: 7, ErrorMessage: "bad spans"},
	})
	if got := extractRejectedCount(b1); got != 7 {
		t.Fatalf("trace rejected = %d, want 7", got)
	}
	b2, _ := proto.Marshal(&colmetricspb.ExportMetricsServiceResponse{
		PartialSuccess: &colmetricspb.ExportMetricsPartialSuccess{RejectedDataPoints: 13},
	})
	if got := extractRejectedCount(b2); got != 13 {
		t.Fatalf("metrics rejected = %d, want 13", got)
	}
	b3, _ := proto.Marshal(&collogspb.ExportLogsServiceResponse{
		PartialSuccess: &collogspb.ExportLogsPartialSuccess{RejectedLogRecords: 42},
	})
	if got := extractRejectedCount(b3); got != 42 {
		t.Fatalf("logs rejected = %d, want 42", got)
	}
	if got := extractRejectedCount(nil); got != 0 {
		t.Fatalf("empty rejected = %d, want 0", got)
	}
}

func TestSendHTTP(t *testing.T) {
	rawReq, _ := proto.Marshal(&coltracepb.ExportTraceServiceRequest{})
	gzReq, err := Gzip(rawReq)
	if err != nil {
		t.Fatal(err)
	}

	var gotAuth, gotCE, gotCT string
	var gotBody []byte
	var statusToReturn int
	var retryAfter string
	var respBody []byte

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotCE = r.Header.Get("Content-Encoding")
		gotCT = r.Header.Get("Content-Type")
		zr, err := gzip.NewReader(r.Body)
		if err == nil {
			gotBody, _ = io.ReadAll(zr)
			_ = zr.Close()
		}
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		if statusToReturn == http.StatusFound {
			w.Header().Set("Location", "/other")
		}
		if len(respBody) > 0 {
			w.Header().Set("Content-Type", "application/x-protobuf")
		}
		w.WriteHeader(statusToReturn)
		_, _ = w.Write(respBody)
	}))
	defer srv.Close()

	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	allowGuard := Guard{AllowPrivate: true, RootCAs: roots, Timeout: 5 * time.Second}
	client := allowGuard.HTTPClient()

	// 1. Success with partial_success rejected count.
	statusToReturn = http.StatusOK
	respBody, _ = proto.Marshal(&coltracepb.ExportTraceServiceResponse{
		PartialSuccess: &coltracepb.ExportTracePartialSuccess{RejectedSpans: 3},
	})
	res, err := SendHTTP(context.Background(), client, srv.URL+"/v1/traces", map[string]string{"Authorization": "Bearer tok"}, gzReq)
	if err != nil {
		t.Fatalf("SendHTTP failed: %v", err)
	}
	if res.StatusCode != 200 || res.RejectedCount != 3 {
		t.Fatalf("res = %+v, want status=200 rejected=3", res)
	}
	if gotAuth != "Bearer tok" || gotCE != "gzip" || gotCT != "application/x-protobuf" || len(gotBody) != len(rawReq) {
		t.Fatalf("unexpected request: auth=%q ce=%q ct=%q bodyLen=%d", gotAuth, gotCE, gotCT, len(gotBody))
	}

	// 2. 429 Rate Limited with Retry-After.
	statusToReturn = http.StatusTooManyRequests
	retryAfter = "12"
	respBody = nil
	_, err = SendHTTP(context.Background(), client, srv.URL+"/v1/traces", nil, gzReq)
	var se *SendError
	if !errors.As(err, &se) || se.Class != ClassRateLimited || !se.Retryable || se.RetryAfter != 12*time.Second {
		t.Fatalf("429 err = %+v, want rate_limited retryable 12s", err)
	}

	// 3. Redirect refused (not followed).
	statusToReturn = http.StatusFound
	retryAfter = ""
	_, err = SendHTTP(context.Background(), client, srv.URL+"/v1/traces", nil, gzReq)
	if !errors.As(err, &se) || se.Class != ClassRejected || se.StatusCode != 302 {
		t.Fatalf("302 err = %+v, want rejected 302", err)
	}

	// 4. SSRF blocked when AllowPrivate is false.
	strictClient := (Guard{RootCAs: roots, Timeout: 5 * time.Second}).HTTPClient()
	_, err = SendHTTP(context.Background(), strictClient, srv.URL+"/v1/traces", nil, gzReq)
	if !errors.As(err, &se) || se.Class != ClassBlocked || se.Retryable {
		t.Fatalf("SSRF err = %+v, want ClassBlocked non-retryable", err)
	}

	// 5. Untrusted TLS certificate classified as ClassTLS.
	untrustedClient := (Guard{AllowPrivate: true, Timeout: 5 * time.Second}).HTTPClient()
	_, err = SendHTTP(context.Background(), untrustedClient, srv.URL+"/v1/traces", nil, gzReq)
	if !errors.As(err, &se) || se.Class != ClassTLS || se.Retryable {
		t.Fatalf("TLS err = %+v, want ClassTLS non-retryable", err)
	}
}

type fakeGRPCTraceServer struct {
	coltracepb.UnimplementedTraceServiceServer
	gotAuth string
	err     error
	reject  int64
}

func (f *fakeGRPCTraceServer) Export(ctx context.Context, _ *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error) {
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if vals := md.Get("authorization"); len(vals) > 0 {
			f.gotAuth = vals[0]
		}
	}
	if f.err != nil {
		return nil, f.err
	}
	resp := &coltracepb.ExportTraceServiceResponse{}
	if f.reject > 0 {
		resp.PartialSuccess = &coltracepb.ExportTracePartialSuccess{RejectedSpans: f.reject}
	}
	return resp, nil
}

func selfSignedLocalhostCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv, Leaf: leaf}, pool
}

func TestSendGRPC(t *testing.T) {
	cert, roots := selfSignedLocalhostCert(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	srvImpl := &fakeGRPCTraceServer{}
	gs := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{cert}})))
	coltracepb.RegisterTraceServiceServer(gs, srvImpl)
	go func() { _ = gs.Serve(ln) }()
	defer gs.Stop()

	servicePath, err := GRPCServicePath("traces")
	if err != nil {
		t.Fatal(err)
	}
	reqBytes, _ := proto.Marshal(&coltracepb.ExportTraceServiceRequest{})
	allowGuard := Guard{AllowPrivate: true, RootCAs: roots, Timeout: 5 * time.Second}

	// 1. Success + partial_success.
	srvImpl.reject = 5
	res, err := allowGuard.SendGRPC(context.Background(), ln.Addr().String(), servicePath, map[string]string{"authorization": "Bearer secret"}, reqBytes)
	if err != nil {
		t.Fatalf("SendGRPC failed: %v", err)
	}
	if res.StatusCode != 200 || res.RejectedCount != 5 {
		t.Fatalf("res = %+v, want status=200 rejected=5", res)
	}
	if srvImpl.gotAuth != "Bearer secret" {
		t.Fatalf("server got auth = %q", srvImpl.gotAuth)
	}

	// 2. gRPC error statuses classified properly.
	for _, tc := range []struct {
		code      codes.Code
		wantClass string
		retryable bool
	}{
		{codes.Unauthenticated, ClassAuth, false},
		{codes.ResourceExhausted, ClassRateLimited, true},
		{codes.Unavailable, ClassUnavailable, true},
		{codes.InvalidArgument, ClassRejected, false},
		{codes.Internal, ClassServer, false},
	} {
		srvImpl.err = status.Error(tc.code, "boom")
		_, err := allowGuard.SendGRPC(context.Background(), ln.Addr().String(), servicePath, nil, reqBytes)
		var se *SendError
		if !errors.As(err, &se) || se.Class != tc.wantClass || se.Retryable != tc.retryable {
			t.Errorf("gRPC %s -> %+v, want class=%s retryable=%v", tc.code, err, tc.wantClass, tc.retryable)
		}
	}
	srvImpl.err = nil

	// 3. SSRF blocked when using default Guard (AllowPrivate: false).
	_, err = SendGRPC(context.Background(), nil, ln.Addr().String(), servicePath, nil, reqBytes)
	var se *SendError
	if !errors.As(err, &se) || se.Class != ClassBlocked || se.Retryable {
		t.Fatalf("SSRF gRPC err = %+v, want ClassBlocked non-retryable", err)
	}

	// 4. Untrusted cert classified as ClassTLS.
	_, err = SendGRPC(context.Background(), (&Guard{AllowPrivate: true, Timeout: 5 * time.Second}).Dialer(), ln.Addr().String(), servicePath, nil, reqBytes)
	if !errors.As(err, &se) || se.Class != ClassTLS || se.Retryable {
		t.Fatalf("TLS gRPC err = %+v, want ClassTLS non-retryable", err)
	}
}
