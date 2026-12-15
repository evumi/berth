package logdrains

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	grpcgzip "google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/panel/outbound"
)

// Error classes shown to users. They name the kind of failure only: messages from the remote
// end, header values and addresses never reach the API.
const (
	ClassBlocked     = "blocked"      // the endpoint resolved to a refused address
	ClassDNS         = "dns"          // the host did not resolve
	ClassTLS         = "tls"          // handshake or certificate failure
	ClassTimeout     = "timeout"      // no answer in time
	ClassNetwork     = "network"      // connection refused, reset, ...
	ClassAuth        = "auth"         // 401/403, Unauthenticated, PermissionDenied
	ClassRateLimited = "rate_limited" // 429, ResourceExhausted
	ClassUnavailable = "unavailable"  // 502/503/504, Unavailable
	ClassRejected    = "rejected"     // any other refusal (4xx, InvalidArgument, ...)
	ClassServer      = "server_error" // other 5xx
	ClassPartial     = "partial"      // accepted with some records rejected
)

// sendError is a failed export with its class and whether the OTLP spec allows a retry.
type sendError struct {
	class      string
	retryable  bool
	status     int
	retryAfter time.Duration
	// encode: the request could not be marshaled; a record is at fault, not the receiver.
	encode bool
	err    error
}

func (e *sendError) Error() string { return e.class + ": " + e.err.Error() }
func (e *sendError) Unwrap() error { return e.err }

// sender exports one request; rejected is the count of records the receiver refused in a
// partial success.
type sender interface {
	send(ctx context.Context, req *collogspb.ExportLogsServiceRequest) (rejected int64, err error)
	close()
}

func classifyNetErr(err error) *sendError {
	e := &sendError{class: ClassNetwork, retryable: true, err: err}
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var unk x509.UnknownAuthorityError
	var host x509.HostnameError
	var inv x509.CertificateInvalidError
	var rec tls.RecordHeaderError
	var alert tls.AlertError
	switch {
	case errors.Is(err, errBlocked) || errors.Is(err, outbound.ErrPrivateAddress) || strings.Contains(err.Error(), errBlocked.Error()):
		e.class, e.retryable = ClassBlocked, false
	case errors.As(err, &dns):
		e.class = ClassDNS
	case errors.As(err, &cert) || errors.As(err, &unk) || errors.As(err, &host) || errors.As(err, &inv) || errors.As(err, &rec) || errors.As(err, &alert):
		e.class, e.retryable = ClassTLS, false
	case errors.Is(err, context.DeadlineExceeded) || isTimeout(err):
		e.class = ClassTimeout
	}
	return e
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

var gzipWriterPool = sync.Pool{
	New: func() any {
		return gzip.NewWriter(io.Discard)
	},
}

// httpSender is OTLP/HTTP with binary protobuf, gzip-compressed.
type httpSender struct {
	url     string
	headers map[string]string
	client  *http.Client
}

func (m *Manager) newHTTPSender(e *endpoint, headers map[string]string) *httpSender {
	tr := &http.Transport{
		Proxy:                 nil, // an environment proxy would dial on our behalf, past the guard
		DialContext:           m.dialer().DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: m.cfg.RootCAs},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: m.cfg.Timeout,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &httpSender{url: e.url.String(), headers: headers, client: &http.Client{
		Transport: tr,
		Timeout:   m.cfg.Timeout,
		// A redirect could point at an internal address.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (s *httpSender) close() { s.client.CloseIdleConnections() }

func (s *httpSender) send(ctx context.Context, req *collogspb.ExportLogsServiceRequest) (int64, error) {
	raw, err := proto.Marshal(req)
	if err != nil {
		return 0, &sendError{class: ClassRejected, encode: true, err: err}
	}
	var body bytes.Buffer
	body.Grow(min(len(raw)/2+64, 64<<10))
	zw := gzipWriterPool.Get().(*gzip.Writer)
	zw.Reset(&body)
	_, _ = zw.Write(raw)
	_ = zw.Close()
	zw.Reset(io.Discard)
	gzipWriterPool.Put(zw)
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(body.Bytes()))
	if err != nil {
		return 0, &sendError{class: ClassRejected, err: err}
	}
	for k, v := range s.headers {
		hr.Header.Set(k, v)
	}
	hr.Header.Set("Content-Type", "application/x-protobuf")
	hr.Header.Set("Content-Encoding", "gzip")
	hr.Header.Set("User-Agent", "berth-log-drain")
	resp, err := s.client.Do(hr)
	if err != nil {
		return 0, classifyNetErr(err)
	}
	defer resp.Body.Close()
	data, _ := outbound.ReadLimited(resp.Body, 64<<10)
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var out collogspb.ExportLogsServiceResponse
		if len(data) > 0 && strings.HasPrefix(resp.Header.Get("Content-Type"), "application/x-protobuf") && proto.Unmarshal(data, &out) == nil {
			return out.GetPartialSuccess().GetRejectedLogRecords(), nil
		}
		return 0, nil
	}
	e := &sendError{status: resp.StatusCode, err: fmt.Errorf("HTTP %d", resp.StatusCode)}
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		e.class, e.retryable = ClassRateLimited, true
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		e.class, e.retryable = ClassUnavailable, true
	case http.StatusUnauthorized, http.StatusForbidden:
		e.class = ClassAuth
	default:
		if resp.StatusCode >= 500 {
			e.class = ClassServer
		} else {
			e.class = ClassRejected
		}
	}
	if e.retryable {
		if secs, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && secs > 0 {
			e.retryAfter = time.Duration(min(secs, 60)) * time.Second
		}
	}
	return 0, e
}

// grpcSender is OTLP/gRPC over TLS. The connection is created once per drain configuration.
type grpcSender struct {
	md   metadata.MD
	mu   sync.Mutex
	conn *grpc.ClientConn
	err  error
	dial func() (*grpc.ClientConn, error)
}

func (m *Manager) newGRPCSender(e *endpoint, headers map[string]string) *grpcSender {
	md := metadata.MD{}
	for k, v := range headers {
		md.Set(k, v)
	}
	d := m.dialer()
	host, _, _ := net.SplitHostPort(e.host)
	s := &grpcSender{md: md}
	s.dial = func() (*grpc.ClientConn, error) {
		return grpc.NewClient("passthrough:///"+e.host,
			grpc.WithNoProxy(),
			grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: m.cfg.RootCAs})),
			grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
				return d.DialContext(ctx, "tcp", addr)
			}),
			grpc.WithUserAgent("berth-log-drain"),
			grpc.WithDefaultCallOptions(grpc.UseCompressor(grpcgzip.Name)),
		)
	}
	return s
}

func (s *grpcSender) client() (*grpc.ClientConn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == nil && s.err == nil {
		s.conn, s.err = s.dial()
	}
	return s.conn, s.err
}

func (s *grpcSender) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil {
		_ = s.conn.Close()
	}
}

func (s *grpcSender) send(ctx context.Context, req *collogspb.ExportLogsServiceRequest) (int64, error) {
	conn, err := s.client()
	if err != nil {
		return 0, &sendError{class: ClassRejected, err: err}
	}
	ctx = metadata.NewOutgoingContext(ctx, s.md)
	resp, err := collogspb.NewLogsServiceClient(conn).Export(ctx, req)
	if err == nil {
		return resp.GetPartialSuccess().GetRejectedLogRecords(), nil
	}
	st, ok := status.FromError(err)
	if !ok {
		return 0, classifyNetErr(err)
	}
	e := &sendError{err: fmt.Errorf("gRPC %s", st.Code())}
	switch st.Code() {
	case codes.Unavailable:
		// Dial failures surface as Unavailable; keep their network class.
		if ne := classifyNetErr(errors.New(st.Message())); ne.class != ClassNetwork {
			return 0, ne
		}
		if strings.Contains(st.Message(), "connection error") || strings.Contains(st.Message(), "dial") {
			msg := st.Message()
			switch {
			case strings.Contains(msg, "no such host"):
				e.class = ClassDNS
			case strings.Contains(msg, "tls:") || strings.Contains(msg, "x509:") || strings.Contains(msg, "certificate"):
				e.class, e.retryable = ClassTLS, false
				return 0, e
			default:
				e.class = ClassNetwork
			}
			e.retryable = true
			return 0, e
		}
		e.class, e.retryable = ClassUnavailable, true
	case codes.ResourceExhausted:
		e.class, e.retryable = ClassRateLimited, true
	case codes.Canceled, codes.DeadlineExceeded:
		e.class, e.retryable = ClassTimeout, true
	case codes.Aborted, codes.OutOfRange, codes.DataLoss:
		e.class, e.retryable = ClassUnavailable, true
	case codes.Unauthenticated, codes.PermissionDenied:
		e.class = ClassAuth
	case codes.Internal, codes.Unknown:
		e.class = ClassServer
		// The client's codec failing to marshal surfaces as Internal before anything is sent.
		if st.Code() == codes.Internal && strings.Contains(st.Message(), "marshal") {
			e.class, e.encode = ClassRejected, true
		}
	default:
		e.class = ClassRejected
	}
	return 0, e
}
