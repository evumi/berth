package otlpexport

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/http2"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/evumi/berth/internal/panel/outbound"
)

// Error classes exposed to users and telemetry counters. They describe the kind
// of failure without leaking remote error text, credentials, or internal IPs.
const (
	ClassBlocked     = "blocked"      // endpoint resolved to a refused address
	ClassDNS         = "dns"          // host did not resolve
	ClassTLS         = "tls"          // handshake or certificate failure
	ClassTimeout     = "timeout"      // no answer in time
	ClassNetwork     = "network"      // connection refused, reset, ...
	ClassAuth        = "auth"         // 401/403, Unauthenticated, PermissionDenied
	ClassRateLimited = "rate_limited" // 429, ResourceExhausted
	ClassUnavailable = "unavailable"  // 502/503/504, Unavailable
	ClassRejected    = "rejected"     // other 4xx / InvalidArgument / protocol refusal
	ClassServer      = "server_error" // other 5xx / Internal / Unknown
	ClassPartial     = "partial"      // accepted with some records rejected
)

// Result holds the outcome of a successful OTLP HTTP or gRPC export call.
type Result struct {
	StatusCode    int
	RejectedCount int64
}

// SendError is a classified export failure indicating whether the OTLP spec permits retry.
type SendError struct {
	Class      string
	Retryable  bool
	StatusCode int
	RetryAfter time.Duration
	Err        error
}

func (e *SendError) Error() string {
	if e.Err == nil {
		return e.Class
	}
	return e.Class + ": " + e.Err.Error()
}

func (e *SendError) Unwrap() error { return e.Err }

// Gzip compresses raw bytes with gzip for OTLP/HTTP transport.
func Gzip(raw []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		_ = zw.Close()
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ClassifyNetErr maps a transport/dial/TLS/context error to a SendError.
func ClassifyNetErr(err error) *SendError {
	e := &SendError{Class: ClassNetwork, Retryable: true, Err: err}
	if err == nil {
		return e
	}
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var unk x509.UnknownAuthorityError
	var host x509.HostnameError
	var inv x509.CertificateInvalidError
	var rec tls.RecordHeaderError
	var alert tls.AlertError
	switch {
	case errors.Is(err, ErrBlocked) || errors.Is(err, outbound.ErrPrivateAddress) || strings.Contains(err.Error(), outbound.ErrPrivateAddress.Error()):
		e.Class, e.Retryable = ClassBlocked, false
	case errors.As(err, &dns):
		e.Class = ClassDNS
	case errors.As(err, &cert) || errors.As(err, &unk) || errors.As(err, &host) || errors.As(err, &inv) || errors.As(err, &rec) || errors.As(err, &alert):
		e.Class, e.Retryable = ClassTLS, false
	case errors.Is(err, context.DeadlineExceeded) || isTimeout(err):
		e.Class = ClassTimeout
	}
	return e
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// ClassifyHTTPStatus maps a non-2xx HTTP status code and optional Retry-After header
// to a SendError following OTLP/HTTP retry guidance.
func ClassifyHTTPStatus(statusCode int, retryAfterHeader string) *SendError {
	e := &SendError{StatusCode: statusCode, Err: fmt.Errorf("HTTP %d", statusCode)}
	switch statusCode {
	case http.StatusTooManyRequests:
		e.Class, e.Retryable = ClassRateLimited, true
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		e.Class, e.Retryable = ClassUnavailable, true
	case http.StatusUnauthorized, http.StatusForbidden:
		e.Class = ClassAuth
	default:
		if statusCode >= 500 {
			e.Class = ClassServer
		} else {
			e.Class = ClassRejected
		}
	}
	if e.Retryable && retryAfterHeader != "" {
		if secs, err := strconv.Atoi(strings.TrimSpace(retryAfterHeader)); err == nil && secs > 0 {
			e.RetryAfter = time.Duration(min(secs, 60)) * time.Second
		}
	}
	return e
}

// ClassifyGRPCStatus maps a non-zero gRPC status code (per grpc/codes) to a SendError.
func ClassifyGRPCStatus(code int, msg string) *SendError {
	e := &SendError{Err: fmt.Errorf("gRPC code %d", code)}
	switch code {
	case 1, 4: // Canceled, DeadlineExceeded
		e.Class, e.Retryable = ClassTimeout, true
	case 7, 16: // PermissionDenied, Unauthenticated
		e.Class = ClassAuth
	case 8: // ResourceExhausted
		e.Class, e.Retryable = ClassRateLimited, true
	case 10, 11, 15: // Aborted, OutOfRange, DataLoss
		e.Class, e.Retryable = ClassUnavailable, true
	case 14: // Unavailable
		low := strings.ToLower(msg)
		switch {
		case strings.Contains(low, "private or local address") || strings.Contains(low, "private or host-local"):
			e.Class, e.Retryable = ClassBlocked, false
		case strings.Contains(low, "no such host"):
			e.Class, e.Retryable = ClassDNS, true
		case strings.Contains(low, "tls:") || strings.Contains(low, "x509:") || strings.Contains(low, "certificate"):
			e.Class, e.Retryable = ClassTLS, false
		default:
			e.Class, e.Retryable = ClassUnavailable, true
		}
	case 2, 13: // Unknown, Internal
		e.Class = ClassServer
	default:
		e.Class = ClassRejected
	}
	return e
}

// SendHTTP posts gzipped OTLP protobuf bytes to rawURL using client (or a default
// SSRF-guarded client if client is nil). Redirects are never followed when using
// Guard.HTTPClient(). Returns partial-success rejected counts when present.
func SendHTTP(ctx context.Context, client *http.Client, rawURL string, headers map[string]string, gzippedProtobuf []byte) (Result, error) {
	if client == nil {
		client = (Guard{}).HTTPClient()
		defer client.CloseIdleConnections()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(gzippedProtobuf))
	if err != nil {
		return Result{}, &SendError{Class: ClassRejected, Err: err}
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("User-Agent", "berth-otel")

	resp, err := client.Do(req)
	if err != nil {
		return Result{}, ClassifyNetErr(err)
	}
	defer resp.Body.Close()

	data, _ := outbound.ReadLimited(resp.Body, 64<<10)
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var rejected int64
		if len(data) > 0 && strings.HasPrefix(resp.Header.Get("Content-Type"), "application/x-protobuf") {
			rejected = extractRejectedCount(data)
		}
		return Result{StatusCode: resp.StatusCode, RejectedCount: rejected}, nil
	}
	return Result{StatusCode: resp.StatusCode}, ClassifyHTTPStatus(resp.StatusCode, resp.Header.Get("Retry-After"))
}

// SendGRPC sends raw OTLP protobuf bytes over HTTP/2 gRPC with TLS 1.2+ to
// host (host:port) at servicePath (e.g. "/opentelemetry.proto.collector.trace.v1.TraceService/Export").
// If dialer is nil, a default SSRF-guarded dialer is used.
func SendGRPC(ctx context.Context, dialer *net.Dialer, host, servicePath string, headers map[string]string, protoBytes []byte) (Result, error) {
	return SendGRPCWithTLS(ctx, dialer, nil, host, servicePath, headers, protoBytes)
}

// SendGRPC sends raw OTLP protobuf bytes using g's SSRF-guarded dialer and RootCAs.
func (g Guard) SendGRPC(ctx context.Context, host, servicePath string, headers map[string]string, protoBytes []byte) (Result, error) {
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    g.RootCAs,
	}
	return SendGRPCWithTLS(ctx, g.Dialer(), tlsCfg, host, servicePath, headers, protoBytes)
}

// SendGRPCWithTLS sends unframed OTLP protobuf bytes over HTTP/2 gRPC using dialer
// and tlsCfg (enforcing TLS 1.2+ and ALPN "h2").
func SendGRPCWithTLS(ctx context.Context, dialer *net.Dialer, tlsCfg *tls.Config, host, servicePath string, headers map[string]string, protoBytes []byte) (Result, error) {
	frame := FrameGRPC(protoBytes, false)
	return SendGRPCFramed(ctx, dialer, tlsCfg, host, servicePath, headers, frame)
}

// FrameGRPC wraps payload in a standard 5-byte gRPC length-prefixed frame.
func FrameGRPC(payload []byte, compressed bool) []byte {
	frame := make([]byte, 5+len(payload))
	if compressed {
		frame[0] = 1
	}
	binary.BigEndian.PutUint32(frame[1:5], uint32(len(payload)))
	copy(frame[5:], payload)
	return frame
}

// SendGRPCFramed sends an already-framed gRPC message (5-byte header + body) over
// HTTP/2 with TLS 1.2+. This allows an egress relay to forward pre-framed OTLP
// bytes from an isolated plugin without decoding protobuf messages.
func SendGRPCFramed(ctx context.Context, dialer *net.Dialer, tlsCfg *tls.Config, host, servicePath string, headers map[string]string, framedBytes []byte) (Result, error) {
	if dialer == nil {
		dialer = (Guard{}).Dialer()
	}
	if len(framedBytes) < 5 {
		return Result{}, &SendError{Class: ClassRejected, Err: errors.New("invalid gRPC frame")}
	}
	if !strings.HasPrefix(servicePath, "/") {
		servicePath = "/" + servicePath
	}
	canonicalHost := strings.TrimSpace(host)
	serverName, _, err := net.SplitHostPort(canonicalHost)
	if err != nil {
		serverName = canonicalHost
		canonicalHost = net.JoinHostPort(canonicalHost, "443")
	}

	var cfg *tls.Config
	if tlsCfg != nil {
		cfg = tlsCfg.Clone()
	} else {
		cfg = &tls.Config{}
	}
	if cfg.MinVersion < tls.VersionTLS12 {
		cfg.MinVersion = tls.VersionTLS12
	}
	if cfg.ServerName == "" {
		cfg.ServerName = serverName
	}
	cfg.NextProtos = []string{"h2"}

	tr := &http2.Transport{
		TLSClientConfig: cfg,
		DialTLSContext: func(ctx context.Context, network, addr string, c *tls.Config) (net.Conn, error) {
			rawConn, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			tlsConn := tls.Client(rawConn, c)
			if err := tlsConn.HandshakeContext(ctx); err != nil {
				_ = rawConn.Close()
				return nil, err
			}
			return tlsConn, nil
		},
	}
	defer tr.CloseIdleConnections()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+canonicalHost+servicePath, bytes.NewReader(framedBytes))
	if err != nil {
		return Result{}, &SendError{Class: ClassRejected, Err: err}
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("TE", "trailers")
	req.Header.Set("Grpc-Accept-Encoding", "gzip")
	req.Header.Set("User-Agent", "berth-otel")
	if framedBytes[0] == 1 {
		req.Header.Set("Grpc-Encoding", "gzip")
	}

	resp, err := tr.RoundTrip(req)
	if err != nil {
		return Result{}, ClassifyNetErr(err)
	}
	defer resp.Body.Close()

	data, _ := outbound.ReadLimited(resp.Body, 64<<10)
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))

	if resp.StatusCode != http.StatusOK {
		return Result{StatusCode: resp.StatusCode}, ClassifyHTTPStatus(resp.StatusCode, resp.Header.Get("Retry-After"))
	}

	grpcStatusStr := resp.Trailer.Get("Grpc-Status")
	if grpcStatusStr == "" {
		grpcStatusStr = resp.Header.Get("Grpc-Status")
	}
	grpcMsg := resp.Trailer.Get("Grpc-Message")
	if grpcMsg == "" {
		grpcMsg = resp.Header.Get("Grpc-Message")
	}
	if grpcStatusStr == "" {
		return Result{StatusCode: resp.StatusCode}, &SendError{
			Class:      ClassRejected,
			StatusCode: resp.StatusCode,
			Err:        errors.New("missing grpc-status trailer"),
		}
	}
	code, err := strconv.Atoi(strings.TrimSpace(grpcStatusStr))
	if err != nil {
		return Result{StatusCode: resp.StatusCode}, &SendError{
			Class:      ClassRejected,
			StatusCode: resp.StatusCode,
			Err:        fmt.Errorf("invalid grpc-status %q", grpcStatusStr),
		}
	}
	if code != 0 {
		se := ClassifyGRPCStatus(code, grpcMsg)
		se.StatusCode = resp.StatusCode
		return Result{StatusCode: resp.StatusCode}, se
	}

	var rejected int64
	if payload := unframeGRPC(data, resp.Header.Get("Grpc-Encoding")); len(payload) > 0 {
		rejected = extractRejectedCount(payload)
	}
	return Result{StatusCode: resp.StatusCode, RejectedCount: rejected}, nil
}

func unframeGRPC(data []byte, encoding string) []byte {
	if len(data) < 5 {
		return nil
	}
	compressed := data[0] == 1
	msgLen := int(binary.BigEndian.Uint32(data[1:5]))
	if msgLen <= 0 || 5+msgLen > len(data) {
		return nil
	}
	body := data[5 : 5+msgLen]
	if !compressed {
		return body
	}
	if !strings.EqualFold(strings.TrimSpace(encoding), "gzip") {
		return nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return nil
	}
	defer zr.Close()
	out, err := outbound.ReadLimited(zr, 64<<10)
	if err != nil {
		return nil
	}
	return out
}

// extractRejectedCount reads partial_success.rejected_* from any OTLP
// Export{Trace,Metrics,Logs}ServiceResponse without importing OTLP proto schemas.
// All three OTLP responses encode partial_success as field 1 (submessage) and
// the rejected item count as field 1 (varint) within that submessage.
func extractRejectedCount(b []byte) int64 {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return 0
		}
		b = b[n:]
		if num == 1 && typ == protowire.BytesType {
			sub, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return 0
			}
			return extractFirstVarint(sub)
		}
		m := protowire.ConsumeFieldValue(num, typ, b)
		if m < 0 {
			return 0
		}
		b = b[m:]
	}
	return 0
}

func extractFirstVarint(b []byte) int64 {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return 0
		}
		b = b[n:]
		if num == 1 && typ == protowire.VarintType {
			v, m := protowire.ConsumeVarint(b)
			if m < 0 {
				return 0
			}
			return int64(v)
		}
		m := protowire.ConsumeFieldValue(num, typ, b)
		if m < 0 {
			return 0
		}
		b = b[m:]
	}
	return 0
}
