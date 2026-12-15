package otelplugin

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/net/http2"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/evumi/berth/internal/agent/netguard"
	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/otelwire"
	"github.com/evumi/berth/internal/panel/outbound"
)

const (
	maxEgressBodyBytes = 8 << 20
	egressDialTimeout  = 10 * time.Second
	egressReqTimeout   = 15 * time.Second
)

type egressDestKey struct {
	orgID  string
	destID string
}

type egressDest struct {
	targetType string // "external" | "service"
	protocol   string // "http" | "grpc"
	endpoint   string
	headers    map[string]string // plaintext kept in RAM only; never written to disk
}

// EgressRelay is the thin HTTP/2 relay served over otel-egress.sock (--egress-fd 4).
// It keeps plaintext destination credentials strictly inside berth-agent RAM, enforces
// PublicGuard + DialDeny on external targets, and forwards already-redacted OTLP bytes
// without importing any go.opentelemetry.io/proto/otlp packages.
type EgressRelay struct {
	dialDeny          func() ([]netguard.Rule, error)
	rootCAs           *x509.CertPool
	allowInsecureTest bool // unit tests only

	mu    sync.RWMutex
	dests map[egressDestKey]*egressDest

	srvMu      sync.Mutex
	ln         net.Listener
	srv        *http.Server
	socketPath string

	extHTTP    *http.Client
	extGRPC    *http.Client
	svcHTTP    *http.Client
	svcGRPCH2C *http.Client
	svcGRPCTLS *http.Client
}

// NewEgressRelay constructs an EgressRelay guarded by PublicGuard + dialDeny.
func NewEgressRelay(dialDeny func() ([]netguard.Rule, error)) *EgressRelay {
	e := &EgressRelay{
		dialDeny: dialDeny,
		dests:    map[egressDestKey]*egressDest{},
	}
	e.initClients()
	return e
}

func (e *EgressRelay) initClients() {
	extDialer := &net.Dialer{
		Timeout: egressDialTimeout,
		ControlContext: func(ctx context.Context, network, address string, c syscall.RawConn) error {
			if e.allowInsecureTest {
				return nil
			}
			if err := (outbound.PublicGuard{}).Control(network, address, c); err != nil {
				return err
			}
			return (netguard.Policy{AllowPrivate: false, Deny: e.dialDeny}).Control(ctx, network, address, c)
		},
	}
	extTLS := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: e.rootCAs}
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	e.extHTTP = &http.Client{
		Timeout:       egressReqTimeout,
		CheckRedirect: noRedirect,
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           extDialer.DialContext,
			TLSClientConfig:       extTLS.Clone(),
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: egressReqTimeout,
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   64,
			IdleConnTimeout:       90 * time.Second,
			ForceAttemptHTTP2:     true,
		},
	}
	e.extGRPC = &http.Client{
		Timeout:       egressReqTimeout,
		CheckRedirect: noRedirect,
		Transport: &http2.Transport{
			AllowHTTP:       e.allowInsecureTest,
			TLSClientConfig: extTLS.Clone(),
			DialTLSContext: func(ctx context.Context, network, addr string, cfg *tls.Config) (net.Conn, error) {
				if e.allowInsecureTest {
					return extDialer.DialContext(ctx, network, addr)
				}
				return (&tls.Dialer{NetDialer: extDialer, Config: cfg}).DialContext(ctx, network, addr)
			},
		},
	}

	svcDialer := &net.Dialer{Timeout: egressDialTimeout}
	e.svcHTTP = &http.Client{
		Timeout:       egressReqTimeout,
		CheckRedirect: noRedirect,
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           svcDialer.DialContext,
			TLSClientConfig:       extTLS.Clone(),
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: egressReqTimeout,
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   64,
			IdleConnTimeout:       90 * time.Second,
			ForceAttemptHTTP2:     true,
		},
	}
	h2cProto := new(http.Protocols)
	h2cProto.SetUnencryptedHTTP2(true)
	e.svcGRPCH2C = &http.Client{
		Timeout:       egressReqTimeout,
		CheckRedirect: noRedirect,
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           svcDialer.DialContext,
			Protocols:             h2cProto,
			ResponseHeaderTimeout: egressReqTimeout,
			MaxIdleConns:          64,
			MaxIdleConnsPerHost:   64,
			IdleConnTimeout:       90 * time.Second,
		},
	}
	e.svcGRPCTLS = &http.Client{
		Timeout:       egressReqTimeout,
		CheckRedirect: noRedirect,
		Transport: &http2.Transport{
			TLSClientConfig: extTLS.Clone(),
			DialTLSContext: func(ctx context.Context, network, addr string, cfg *tls.Config) (net.Conn, error) {
				return (&tls.Dialer{NetDialer: svcDialer, Config: cfg}).DialContext(ctx, network, addr)
			},
		},
	}
}

// SetConfig atomically replaces the active egress destination table in RAM.
func (e *EgressRelay) SetConfig(cfg *agentpb.SetOtelConfig) {
	next := map[egressDestKey]*egressDest{}
	for _, org := range cfg.GetOrgs() {
		for _, d := range org.GetDestinations() {
			if !d.GetEnabled() || d.GetId() == "" || d.GetEndpoint() == "" {
				continue
			}
			hdrs := make(map[string]string, len(d.GetHeaders()))
			for k, v := range d.GetHeaders() {
				hdrs[k] = v
			}
			tt := d.GetTargetType()
			if tt == "" {
				tt = core.OTelTargetExternal
			}
			proto := d.GetProtocol()
			if proto == "" {
				proto = core.OTelProtocolHTTP
			}
			next[egressDestKey{orgID: org.GetOrgId(), destID: d.GetId()}] = &egressDest{
				targetType: tt,
				protocol:   proto,
				endpoint:   d.GetEndpoint(),
				headers:    hdrs,
			}
		}
	}
	e.mu.Lock()
	e.dests = next
	e.mu.Unlock()
}

// Start opens the private 0600 Unix socket and serves h2c/HTTP egress requests.
func (e *EgressRelay) Start(socketPath string) error {
	e.srvMu.Lock()
	defer e.srvMu.Unlock()
	if e.ln != nil {
		return nil
	}
	_ = os.Remove(socketPath)
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return fmt.Errorf("listen egress socket: %w", err)
	}
	_ = os.Chmod(socketPath, 0o600)
	p := new(http.Protocols)
	p.SetUnencryptedHTTP2(true)
	srv := &http.Server{
		Handler:     e.Handler(),
		Protocols:   p,
		IdleTimeout: 0, // keep long-lived multiplexed h2c connection from berth-otel alive
	}
	e.ln = ln
	e.srv = srv
	e.socketPath = socketPath
	go func() { _ = srv.Serve(ln) }()
	return nil
}

// Close shuts down the egress Unix socket and idle outbound connections.
func (e *EgressRelay) Close() {
	e.srvMu.Lock()
	srv, ln, sock := e.srv, e.ln, e.socketPath
	e.srv, e.ln, e.socketPath = nil, nil, ""
	e.srvMu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
	if ln != nil {
		_ = ln.Close()
	}
	if sock != "" {
		_ = os.Remove(sock)
	}
	e.extHTTP.CloseIdleConnections()
	e.extGRPC.CloseIdleConnections()
	e.svcHTTP.CloseIdleConnections()
	e.svcGRPCH2C.CloseIdleConnections()
	e.svcGRPCTLS.CloseIdleConnections()
}

// DialFile opens a pre-connected Unix stream socket to this relay, returning an *os.File
// ready to inherit as --egress-fd 4 into the isolated berth-otel child process.
func (e *EgressRelay) DialFile() (*os.File, error) {
	e.srvMu.Lock()
	sock := e.socketPath
	e.srvMu.Unlock()
	if sock == "" {
		return nil, errors.New("egress relay is not listening")
	}
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("dial egress socket: %w", err)
	}
	f, err := conn.File()
	_ = conn.Close()
	if err != nil {
		return nil, fmt.Errorf("egress socket file: %w", err)
	}
	return f, nil
}

// Handler returns the HTTP handler for POST /send.
func (e *EgressRelay) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /send", e.handleSend)
	return mux
}

func (e *EgressRelay) handleSend(w http.ResponseWriter, r *http.Request) {
	orgID := r.Header.Get(otelwire.HeaderOrgID)
	destID := r.Header.Get(otelwire.HeaderDestID)
	signal := r.Header.Get(otelwire.HeaderSignal)
	encoding := r.Header.Get(otelwire.HeaderEncoding)

	if signal != core.OTelSignalTraces && signal != core.OTelSignalMetrics && signal != core.OTelSignalLogs {
		writeEgressJSON(w, otelwire.EgressResponse{StatusCode: http.StatusBadRequest, ErrorClass: "rejected"})
		return
	}
	e.mu.RLock()
	dest := e.dests[egressDestKey{orgID: orgID, destID: destID}]
	e.mu.RUnlock()
	if dest == nil {
		writeEgressJSON(w, otelwire.EgressResponse{StatusCode: http.StatusNotFound, ErrorClass: "rejected"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxEgressBodyBytes+1))
	if err != nil || len(body) > maxEgressBodyBytes {
		writeEgressJSON(w, otelwire.EgressResponse{StatusCode: http.StatusRequestEntityTooLarge, ErrorClass: "rejected"})
		return
	}
	res := e.forward(r.Context(), dest, signal, encoding, body)
	writeEgressJSON(w, res)
}

func (e *EgressRelay) forward(ctx context.Context, dest *egressDest, signal, encoding string, body []byte) otelwire.EgressResponse {
	targetURL, useTLS, err := buildTargetURL(dest, signal, e.allowInsecureTest)
	if err != nil {
		return otelwire.EgressResponse{StatusCode: 0, ErrorClass: "blocked", Retryable: false}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
	if err != nil {
		return otelwire.EgressResponse{StatusCode: 0, ErrorClass: "rejected", Retryable: false}
	}
	for k, v := range dest.headers {
		req.Header.Set(k, v)
	}

	var client *http.Client
	if dest.protocol == core.OTelProtocolGRPC {
		req.Header.Set("Content-Type", "application/grpc")
		req.Header.Set("TE", "trailers")
		req.Header.Set("Grpc-Accept-Encoding", "gzip")
		req.Header.Set("User-Agent", "berth-otel")
		if len(body) >= 5 && body[0] == 1 {
			req.Header.Set("Grpc-Encoding", "gzip")
		}
		if dest.targetType == core.OTelTargetService {
			if useTLS {
				client = e.svcGRPCTLS
			} else {
				// Use plain HTTP/2 (h2c) for in-Berth service targets unless https:// was specified.
				client = e.svcGRPCH2C
				req.URL.Scheme = "http"
			}
		} else {
			client = e.extGRPC
		}
	} else {
		req.Header.Set("Content-Type", "application/x-protobuf")
		if encoding == otelwire.EncodingProtobufGzip {
			req.Header.Set("Content-Encoding", "gzip")
		}
		req.Header.Set("User-Agent", "berth-otel")
		if dest.targetType == core.OTelTargetService {
			client = e.svcHTTP
		} else {
			client = e.extHTTP
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		return classifyEgressNetErr(err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))

	if dest.protocol == core.OTelProtocolGRPC {
		return classifyGRPCResp(resp, respBody)
	}
	return classifyHTTPResp(resp, respBody)
}

func buildTargetURL(dest *egressDest, signal string, allowInsecure bool) (string, bool, error) {
	raw := strings.TrimSpace(dest.endpoint)
	if !strings.Contains(raw, "://") {
		if dest.targetType == core.OTelTargetService {
			raw = "http://" + raw
		} else {
			raw = "https://" + raw
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return "", false, errors.New("invalid endpoint")
	}
	if dest.targetType != core.OTelTargetService && u.Scheme != "https" && !allowInsecure {
		return "", false, errors.New("external target requires https")
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return "", false, errors.New("invalid scheme")
	}
	useTLS := u.Scheme == "https"
	if dest.protocol == core.OTelProtocolGRPC {
		u.Path = grpcExportPath(signal)
		u.RawQuery = ""
		u.Fragment = ""
		return u.String(), useTLS, nil
	}
	suffix := "/v1/" + signal
	p := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(p, suffix) {
		p += suffix
	}
	u.Path = p
	return u.String(), useTLS, nil
}

func grpcExportPath(signal string) string {
	switch signal {
	case core.OTelSignalTraces:
		return "/opentelemetry.proto.collector.trace.v1.TraceService/Export"
	case core.OTelSignalMetrics:
		return "/opentelemetry.proto.collector.metrics.v1.MetricsService/Export"
	case core.OTelSignalLogs:
		return "/opentelemetry.proto.collector.logs.v1.LogsService/Export"
	default:
		return ""
	}
}

func classifyHTTPResp(resp *http.Response, respBody []byte) otelwire.EgressResponse {
	res := otelwire.EgressResponse{StatusCode: resp.StatusCode}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if len(respBody) > 0 && strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "application/x-protobuf") {
			res.RejectedCount = extractOTLPRejectedCount(respBody)
		}
		return res
	}
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		res.ErrorClass, res.Retryable = "rate_limited", true
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		res.ErrorClass, res.Retryable = "unavailable", true
	case http.StatusUnauthorized, http.StatusForbidden:
		res.ErrorClass = "auth"
	default:
		if resp.StatusCode >= 500 {
			res.ErrorClass = "server_error"
		} else {
			res.ErrorClass = "rejected"
		}
	}
	if res.Retryable {
		if secs, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && secs > 0 {
			res.RetryAfterSec = min(secs, 60)
		}
	}
	return res
}

func classifyGRPCResp(resp *http.Response, respBody []byte) otelwire.EgressResponse {
	if resp.StatusCode != http.StatusOK {
		return classifyHTTPResp(resp, respBody)
	}
	gs := strings.TrimSpace(resp.Trailer.Get("Grpc-Status"))
	if gs == "" {
		gs = strings.TrimSpace(resp.Header.Get("Grpc-Status"))
	}
	if gs == "" {
		return otelwire.EgressResponse{
			StatusCode: http.StatusBadGateway,
			ErrorClass: "unavailable",
			Retryable:  true,
		}
	}
	code, err := strconv.Atoi(gs)
	if err != nil {
		return otelwire.EgressResponse{
			StatusCode: http.StatusBadGateway,
			ErrorClass: "rejected",
		}
	}
	if code == 0 {
		var rejected int64
		if payload, err := unframeGRPC(respBody, resp.Header.Get("Grpc-Encoding")); err == nil && len(payload) > 0 {
			rejected = extractOTLPRejectedCount(payload)
		}
		return otelwire.EgressResponse{StatusCode: http.StatusOK, RejectedCount: rejected}
	}
	res := otelwire.EgressResponse{StatusCode: http.StatusBadGateway}
	switch code {
	case 16, 7: // Unauthenticated, PermissionDenied
		res.ErrorClass = "auth"
	case 8: // ResourceExhausted
		res.ErrorClass, res.Retryable = "rate_limited", true
	case 14: // Unavailable
		res.ErrorClass, res.Retryable = "unavailable", true
	case 4, 1: // DeadlineExceeded, Canceled
		res.ErrorClass, res.Retryable = "timeout", true
	default:
		res.ErrorClass = "rejected"
	}
	return res
}

// extractOTLPRejectedCount reads partial_success.rejected_* from any OTLP
// Export{Trace,Metrics,Logs}ServiceResponse without importing OTLP proto schemas.
// All three OTLP responses encode partial_success as field 1 (submessage) and
// the rejected count as field 1 (varint) within that submessage.
func extractOTLPRejectedCount(b []byte) int64 {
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
			for len(sub) > 0 {
				snum, styp, sn := protowire.ConsumeTag(sub)
				if sn < 0 {
					return 0
				}
				sub = sub[sn:]
				if snum == 1 && styp == protowire.VarintType {
					v, sm := protowire.ConsumeVarint(sub)
					if sm < 0 {
						return 0
					}
					return int64(v)
				}
				sm := protowire.ConsumeFieldValue(snum, styp, sub)
				if sm < 0 {
					return 0
				}
				sub = sub[sm:]
			}
			return 0
		}
		m := protowire.ConsumeFieldValue(num, typ, b)
		if m < 0 {
			return 0
		}
		b = b[m:]
	}
	return 0
}

func classifyEgressNetErr(err error) otelwire.EgressResponse {
	res := otelwire.EgressResponse{ErrorClass: "network", Retryable: true}
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var unk x509.UnknownAuthorityError
	var host x509.HostnameError
	var inv x509.CertificateInvalidError
	var rec tls.RecordHeaderError
	var alert tls.AlertError
	var ne net.Error
	switch {
	case errors.Is(err, outbound.ErrPrivateAddress) || errors.Is(err, netguard.ErrNotAllowed):
		res.ErrorClass, res.Retryable = "blocked", false
	case errors.As(err, &dns):
		res.ErrorClass = "dns"
	case errors.As(err, &cert) || errors.As(err, &unk) || errors.As(err, &host) || errors.As(err, &inv) || errors.As(err, &rec) || errors.As(err, &alert):
		res.ErrorClass, res.Retryable = "tls", false
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()):
		res.ErrorClass = "timeout"
	}
	return res
}

func writeEgressJSON(w http.ResponseWriter, res otelwire.EgressResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(res)
}
