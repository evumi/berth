package otel

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	grpcgzip "google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/ids"
	"github.com/evumi/berth/internal/panel/outbound"
	"github.com/evumi/berth/internal/panel/secrets"
	"github.com/evumi/berth/internal/panel/store"
)

// Error classes returned by Test and delivery status.
const (
	ClassBlocked     = "blocked"
	ClassDNS         = "dns"
	ClassTLS         = "tls"
	ClassTimeout     = "timeout"
	ClassNetwork     = "network"
	ClassAuth        = "auth"
	ClassRateLimited = "rate_limited"
	ClassUnavailable = "unavailable"
	ClassRejected    = "rejected"
	ClassServer      = "server_error"
)

var reservedDestHeaders = []string{
	"host", "content-type", "content-length", "content-encoding", "transfer-encoding", "connection", "upgrade",
	"te", "trailer", "keep-alive", "user-agent", "expect", "proxy-authorization", "proxy-connection", "cookie",
	"grpc-encoding", "grpc-accept-encoding", "grpc-timeout", "grpc-message", "grpc-status",
}

func validHeaderName(n string) bool {
	if n == "" || len(n) > 128 {
		return false
	}
	for _, c := range n {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", c)) {
			return false
		}
	}
	return true
}

func validHeaderValue(v string) bool {
	if v == "" || len(v) > maxHeaderValue || !utf8.ValidString(v) {
		return false
	}
	for _, c := range v {
		if c != '\t' && (c < 0x20 || c == 0x7f) {
			return false
		}
	}
	return true
}

type parsedEndpoint struct {
	url  *url.URL
	host string // host:port
}

func (e *parsedEndpoint) origin() string {
	return e.url.Scheme + "://" + strings.ToLower(e.host)
}

func parseExternalEndpoint(protocol, raw string) (*parsedEndpoint, error) {
	raw = strings.TrimSpace(raw)
	bad := func(msg string) error { return &InputError{Field: "endpoint", Message: msg} }
	if raw == "" || len(raw) > 2048 {
		return nil, bad("endpoint must be an https URL of at most 2048 characters")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Opaque != "" {
		return nil, bad("endpoint must be an https:// URL")
	}
	if u.User != nil {
		return nil, bad("endpoint must not contain credentials; use a header instead")
	}
	if u.Fragment != "" || u.RawFragment != "" {
		return nil, bad("endpoint must not contain a fragment")
	}
	host := u.Hostname()
	if host == "" || strings.ContainsAny(host, " %") {
		return nil, bad("endpoint has no valid host")
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return nil, bad("endpoint has an invalid port")
	}
	lh := strings.TrimSuffix(strings.ToLower(host), ".")
	if lh == "localhost" || strings.HasSuffix(lh, ".localhost") || strings.HasSuffix(lh, ".internal") || strings.HasSuffix(lh, ".local") {
		return nil, bad("endpoint must be a public address")
	}
	switch protocol {
	case core.OTelProtocolHTTP:
		trimmed := strings.TrimRight(u.Path, "/")
		lowerPath := strings.ToLower(trimmed)
		if strings.HasSuffix(lowerPath, "/v1/traces") || strings.HasSuffix(lowerPath, "/v1/metrics") || strings.HasSuffix(lowerPath, "/v1/logs") {
			return nil, bad("endpoint must be a base https:// URL without trailing /v1/traces, /v1/metrics or /v1/logs (Berth appends the signal path automatically)")
		}
		u.Path = trimmed
	case core.OTelProtocolGRPC:
		if (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
			return nil, bad("an OTLP/gRPC endpoint is https://host:port without a path or query")
		}
		u.Path = ""
	default:
		return nil, &InputError{Field: "protocol", Message: "protocol must be http or grpc"}
	}
	return &parsedEndpoint{url: u, host: net.JoinHostPort(host, port)}, nil
}

func validateTraceURLTemplate(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	bad := func(msg string) error { return &InputError{Field: "trace_url_template", Message: msg} }
	if len(raw) > 2048 || !utf8.ValidString(raw) {
		return "", bad("trace_url_template must be at most 2048 characters")
	}
	for _, r := range raw {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return "", bad("trace_url_template must not contain whitespace or control characters")
		}
	}
	sample := strings.NewReplacer("{{trace_id}}", "0123456789abcdef0123456789abcdef", "{trace_id}", "0123456789abcdef0123456789abcdef").Replace(raw)
	u, err := url.Parse(sample)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" || u.Opaque != "" {
		return "", bad("trace_url_template must be an https:// URL")
	}
	if u.User != nil {
		return "", bad("trace_url_template must not contain credentials")
	}
	return raw, nil
}

func (in *DestinationInput) normalize() error {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || utf8.RuneCountInString(in.Name) > 64 || strings.ContainsFunc(in.Name, unicode.IsControl) {
		return &InputError{Field: "name", Message: "name must be 1 to 64 characters without control characters"}
	}
	in.TargetType = strings.TrimSpace(strings.ToLower(in.TargetType))
	if in.TargetType == "" {
		in.TargetType = core.OTelTargetExternal
	}
	if in.TargetType != core.OTelTargetExternal && in.TargetType != core.OTelTargetService {
		return &InputError{Field: "target_type", Message: "target_type must be external or service"}
	}
	in.Protocol = strings.TrimSpace(strings.ToLower(in.Protocol))
	if in.Protocol == "" {
		in.Protocol = core.OTelProtocolHTTP
	}
	if in.Protocol != core.OTelProtocolHTTP && in.Protocol != core.OTelProtocolGRPC {
		return &InputError{Field: "protocol", Message: "protocol must be http or grpc"}
	}
	if len(in.Signals) == 0 {
		in.Signals = slices.Clone(core.OTelSignals)
	} else {
		seenSig := map[string]bool{}
		var sigs []string
		for _, s := range in.Signals {
			s = strings.TrimSpace(strings.ToLower(s))
			if !slices.Contains(core.OTelSignals, s) {
				return &InputError{Field: "signals", Message: "unknown signal " + strconv.Quote(s) + "; allowed: traces, metrics, logs"}
			}
			if !seenSig[s] {
				seenSig[s] = true
				sigs = append(sigs, s)
			}
		}
		in.Signals = sigs
	}
	if len(in.Headers) > MaxHeaders {
		return &InputError{Field: "headers", Message: fmt.Sprintf("at most %d headers", MaxHeaders)}
	}
	seenHdr := map[string]bool{}
	for i, h := range in.Headers {
		f := "headers[" + strconv.Itoa(i) + "]"
		in.Headers[i].Name = strings.TrimSpace(h.Name)
		n := strings.ToLower(in.Headers[i].Name)
		if !validHeaderName(n) {
			return &InputError{Field: f + ".name", Message: "header names are HTTP tokens of at most 128 characters"}
		}
		if slices.Contains(reservedDestHeaders, n) || strings.HasPrefix(n, "grpc-") || strings.HasPrefix(n, "proxy-") || strings.HasPrefix(n, "x-berth-") {
			return &InputError{Field: f + ".name", Message: "this header is reserved by Berth and cannot be configured"}
		}
		if seenHdr[n] {
			return &InputError{Field: f + ".name", Message: "header names must be unique"}
		}
		seenHdr[n] = true
		if h.Value != nil && !validHeaderValue(*h.Value) {
			return &InputError{Field: f + ".value", Message: "header values must be 1 to 4096 characters without line breaks or control characters"}
		}
	}
	if len(in.ProjectIDs) > 100 {
		return &InputError{Field: "project_ids", Message: "at most 100 projects"}
	}
	slices.Sort(in.ProjectIDs)
	in.ProjectIDs = slices.Compact(in.ProjectIDs)
	tmpl, err := validateTraceURLTemplate(in.TraceURLTemplate)
	if err != nil {
		return err
	}
	in.TraceURLTemplate = tmpl
	return nil
}

func (m *Manager) publicGuard() outbound.PublicGuard {
	return outbound.PublicGuard{LocalAddrs: m.cfg.LocalAddrs}
}

func (m *Manager) checkExternalHost(ctx context.Context, e *parsedEndpoint) error {
	if m.cfg.AllowPrivate {
		return nil
	}
	host, portStr, err := net.SplitHostPort(e.host)
	if err != nil {
		return &InputError{Field: "endpoint", Message: "endpoint has an invalid host or port"}
	}
	port, _ := strconv.Atoi(portStr)
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		ips = []netip.Addr{ip}
	} else {
		lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		lookup := m.cfg.LookupIP
		if lookup == nil {
			lookup = func(ctx context.Context, h string) ([]netip.Addr, error) {
				return net.DefaultResolver.LookupNetIP(ctx, "ip", h)
			}
		}
		ips, err = lookup(lctx, host)
		if err != nil || len(ips) == 0 {
			return &InputError{Field: "endpoint", Message: "the endpoint host does not resolve"}
		}
	}
	g := m.publicGuard()
	for _, ip := range ips {
		if !g.Allowed(ip, port) {
			return &InputError{Field: "endpoint", Message: "the endpoint resolves to a private, loopback, link-local or mesh address"}
		}
	}
	return nil
}

func serviceExposesPort(svc *core.Service, port int) bool {
	if svc == nil || port < 1 || port > 65535 {
		return false
	}
	if svc.Port > 0 && port == svc.Port {
		return true
	}
	return slices.Contains(svc.ExtraPorts, port)
}

func checkProjects(ctx context.Context, os store.OrgStore, projectIDs []string) error {
	for _, pid := range projectIDs {
		if _, err := os.Project(ctx, pid); err != nil {
			if errors.Is(err, core.ErrNotFound) {
				return &InputError{Field: "project_ids", Message: "unknown project " + strconv.Quote(pid)}
			}
			return err
		}
	}
	return nil
}

func (m *Manager) sealHeaders(ctx context.Context, orgID, id string, values map[string]string) (store.SealedSecret, []core.OTelDestinationHeader, error) {
	meta := []core.OTelDestinationHeader{}
	if len(values) == 0 {
		return store.SealedSecret{}, meta, nil
	}
	if m.cfg.Box == nil {
		return store.SealedSecret{}, nil, errors.New("otel destination headers: no secrets box")
	}
	raw, err := json.Marshal(values)
	if err != nil {
		return store.SealedSecret{}, nil, err
	}
	c, n, err := m.cfg.Box.SealOrgSecret(ctx, orgID, HeaderPurpose, id, raw)
	if err != nil {
		return store.SealedSecret{}, nil, fmt.Errorf("seal otel destination headers: %w", err)
	}
	for k, v := range values {
		meta = append(meta, core.OTelDestinationHeader{Name: k, Last4: secrets.Last4(v)})
	}
	slices.SortFunc(meta, func(a, b core.OTelDestinationHeader) int {
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return store.SealedSecret{Cipher: c, Nonce: n}, meta, nil
}

func (m *Manager) openHeaders(ctx context.Context, orgID, id string) (map[string]string, error) {
	sealed, err := m.cfg.Store.Org(orgID).OTelDestinationHeaders(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(sealed.Cipher) == 0 {
		return map[string]string{}, nil
	}
	if m.cfg.Box == nil {
		return nil, errors.New("otel destination headers: no secrets box")
	}
	pt, err := m.cfg.Box.OpenOrgSecret(ctx, orgID, HeaderPurpose, id, sealed.Cipher, sealed.Nonce)
	if err != nil {
		return nil, fmt.Errorf("open otel destination headers: %w", err)
	}
	out := map[string]string{}
	if err := json.Unmarshal(pt, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// destinationStatus aggregates node-reported delivery stats with stored delivery metadata.
func (m *Manager) destinationStatus(ctx context.Context, d core.OTelDestination) core.OTelDestinationStatus {
	st := core.OTelDestinationStatus{
		LastSuccessAt:  d.LastSuccessAt,
		LastErrorAt:    d.LastErrorAt,
		LastErrorClass: d.LastErrorClass,
	}
	if m.cfg.Agents == nil || m.cfg.Store == nil {
		return st
	}
	nodes, err := m.cfg.Store.System().ListNodes(ctx)
	if err != nil {
		return st
	}
	for _, n := range nodes {
		if !m.cfg.Agents.Connected(n.ID) {
			continue
		}
		hb, ok := m.cfg.Agents.LastHeartbeat(n.ID)
		if !ok || len(hb.GetOtelStatusJson()) == 0 {
			continue
		}
		var ps core.OTelPluginStatus
		if json.Unmarshal(hb.GetOtelStatusJson(), &ps) != nil {
			continue
		}
		ns, ok := ps.Destinations[d.ID]
		if !ok {
			continue
		}
		st.TracesSent += ns.TracesSent
		st.MetricsSent += ns.MetricsSent
		st.LogsSent += ns.LogsSent
		st.Dropped += ns.Dropped
		st.Failed += ns.Failed
		st.Queued += ns.Queued
		if ns.LastSuccessAt > 0 {
			t := time.Unix(ns.LastSuccessAt, 0).UTC()
			if t.After(st.LastSuccessAt) {
				st.LastSuccessAt = t
			}
		}
		if ns.LastErrorAt > 0 {
			t := time.Unix(ns.LastErrorAt, 0).UTC()
			if t.After(st.LastErrorAt) {
				st.LastErrorAt = t
				if ns.LastErrorClass != "" {
					st.LastErrorClass = ns.LastErrorClass
				}
			}
		}
	}
	return st
}

// List returns all OTel destinations of the org with aggregated delivery status.
func (m *Manager) List(ctx context.Context, os store.OrgStore) ([]DestinationView, error) {
	ds, err := os.OTelDestinations(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]DestinationView, 0, len(ds))
	for _, d := range ds {
		out = append(out, DestinationView{OTelDestination: d, Status: m.destinationStatus(ctx, d)})
	}
	return out, nil
}

// Get returns one OTel destination of the org.
func (m *Manager) Get(ctx context.Context, os store.OrgStore, id string) (*DestinationView, error) {
	d, err := os.OTelDestination(ctx, id)
	if err != nil {
		return nil, err
	}
	return &DestinationView{OTelDestination: *d, Status: m.destinationStatus(ctx, *d)}, nil
}

// Create validates, checks SSRF / same-org service target, seals headers, saves and kicks config sync.
func (m *Manager) Create(ctx context.Context, os store.OrgStore, in DestinationInput, userID string) (*DestinationView, error) {
	if err := in.normalize(); err != nil {
		return nil, err
	}
	endpointStr := ""
	targetSvcID := ""
	targetPort := 0
	if in.TargetType == core.OTelTargetExternal {
		e, err := parseExternalEndpoint(in.Protocol, in.Endpoint)
		if err != nil {
			return nil, err
		}
		if err := m.checkExternalHost(ctx, e); err != nil {
			return nil, err
		}
		endpointStr = e.url.String()
	} else {
		if strings.TrimSpace(in.Endpoint) != "" {
			return nil, &InputError{Field: "endpoint", Message: "endpoint must be empty when target_type is service"}
		}
		targetSvcID = strings.TrimSpace(in.TargetServiceID)
		if targetSvcID == "" {
			return nil, &InputError{Field: "target_service_id", Message: "target_service_id is required when target_type is service"}
		}
		svc, err := os.Service(ctx, targetSvcID)
		if err != nil {
			return nil, err // preserves core.ErrNotFound across orgs (Hard Rule #2)
		}
		if svc.Deleting || svc.Platform != "" {
			return nil, core.ErrNotFound
		}
		if in.TargetPort < 1 || in.TargetPort > 65535 {
			return nil, &InputError{Field: "target_port", Message: "target_port must be 1 to 65535"}
		}
		if !serviceExposesPort(svc, in.TargetPort) {
			return nil, &InputError{Field: "target_port", Message: fmt.Sprintf("target_port %d is not exposed by service %s", in.TargetPort, svc.Slug)}
		}
		targetPort = in.TargetPort
	}
	if err := checkProjects(ctx, os, in.ProjectIDs); err != nil {
		return nil, err
	}
	values := map[string]string{}
	for i, h := range in.Headers {
		if h.Value == nil {
			return nil, &InputError{Field: "headers[" + strconv.Itoa(i) + "].value", Message: "a new header needs a value"}
		}
		values[h.Name] = *h.Value
	}
	projectIDs := in.ProjectIDs
	if projectIDs == nil {
		projectIDs = []string{}
	}
	now := m.now()
	d := &core.OTelDestination{
		ID:               ids.New("otd"),
		Name:             in.Name,
		TargetType:       in.TargetType,
		Protocol:         in.Protocol,
		Endpoint:         endpointStr,
		TargetServiceID:  targetSvcID,
		TargetPort:       targetPort,
		Signals:          in.Signals,
		ProjectIDs:       projectIDs,
		IncludePreviews:  in.IncludePreviews,
		TraceURLTemplate: in.TraceURLTemplate,
		Enabled:          in.Enabled == nil || *in.Enabled,
		CreatedBy:        userID,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	sealed, meta, err := m.sealHeaders(ctx, os.OrgID(), d.ID, values)
	if err != nil {
		return nil, err
	}
	d.Headers = meta
	if err := os.CreateOTelDestination(ctx, d, sealed); err != nil {
		return nil, err
	}
	m.NotifyConfigChanged()
	return &DestinationView{OTelDestination: *d, Status: m.destinationStatus(ctx, *d)}, nil
}

// Update modifies an existing destination while enforcing the same-origin/same-target credential guard.
func (m *Manager) Update(ctx context.Context, os store.OrgStore, id string, in DestinationInput) (*DestinationView, error) {
	cur, err := os.OTelDestination(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := in.normalize(); err != nil {
		return nil, err
	}
	endpointStr := ""
	targetSvcID := ""
	targetPort := 0
	var parsedNew *parsedEndpoint
	if in.TargetType == core.OTelTargetExternal {
		e, err := parseExternalEndpoint(in.Protocol, in.Endpoint)
		if err != nil {
			return nil, err
		}
		if err := m.checkExternalHost(ctx, e); err != nil {
			return nil, err
		}
		parsedNew = e
		endpointStr = e.url.String()
	} else {
		if strings.TrimSpace(in.Endpoint) != "" {
			return nil, &InputError{Field: "endpoint", Message: "endpoint must be empty when target_type is service"}
		}
		targetSvcID = strings.TrimSpace(in.TargetServiceID)
		if targetSvcID == "" {
			return nil, &InputError{Field: "target_service_id", Message: "target_service_id is required when target_type is service"}
		}
		svc, err := os.Service(ctx, targetSvcID)
		if err != nil {
			return nil, err
		}
		if svc.Deleting || svc.Platform != "" {
			return nil, core.ErrNotFound
		}
		if in.TargetPort < 1 || in.TargetPort > 65535 {
			return nil, &InputError{Field: "target_port", Message: "target_port must be 1 to 65535"}
		}
		if !serviceExposesPort(svc, in.TargetPort) {
			return nil, &InputError{Field: "target_port", Message: fmt.Sprintf("target_port %d is not exposed by service %s", in.TargetPort, svc.Slug)}
		}
		targetPort = in.TargetPort
	}
	if err := checkProjects(ctx, os, in.ProjectIDs); err != nil {
		return nil, err
	}

	// Same-destination credential guard: saved header secrets may only be retained when
	// target_type, protocol, and destination origin / service+port are all unchanged.
	sameDestination := cur.TargetType == in.TargetType && cur.Protocol == in.Protocol
	if sameDestination {
		if cur.TargetType == core.OTelTargetExternal {
			oldParsed, err := parseExternalEndpoint(cur.Protocol, cur.Endpoint)
			sameDestination = err == nil && parsedNew != nil && oldParsed.origin() == parsedNew.origin()
		} else {
			sameDestination = cur.TargetServiceID == targetSvcID && cur.TargetPort == targetPort
		}
	}

	saved := map[string]string{}
	keepsAny := slices.ContainsFunc(in.Headers, func(h HeaderInput) bool { return h.Value == nil })
	if keepsAny {
		if saved, err = m.openHeaders(ctx, os.OrgID(), id); err != nil {
			return nil, err
		}
	}
	values := map[string]string{}
	for i, h := range in.Headers {
		if h.Value != nil {
			values[h.Name] = *h.Value
			continue
		}
		f := "headers[" + strconv.Itoa(i) + "].value"
		if !sameDestination {
			return nil, &InputError{Field: f, Message: "re-enter header values when the destination changes"}
		}
		var v string
		found := false
		for k, sv := range saved {
			if strings.EqualFold(k, h.Name) {
				v, found = sv, true
				break
			}
		}
		if !found {
			return nil, &InputError{Field: f, Message: "a new header needs a value"}
		}
		values[h.Name] = v
	}

	d := *cur
	d.Name = in.Name
	d.TargetType = in.TargetType
	d.Protocol = in.Protocol
	d.Endpoint = endpointStr
	d.TargetServiceID = targetSvcID
	d.TargetPort = targetPort
	d.Signals = in.Signals
	d.ProjectIDs = in.ProjectIDs
	if d.ProjectIDs == nil {
		d.ProjectIDs = []string{}
	}
	d.IncludePreviews = in.IncludePreviews
	d.TraceURLTemplate = in.TraceURLTemplate
	if in.Enabled != nil {
		d.Enabled = *in.Enabled
	}
	d.UpdatedAt = m.now()
	sealed, meta, err := m.sealHeaders(ctx, os.OrgID(), d.ID, values)
	if err != nil {
		return nil, err
	}
	d.Headers = meta
	if err := os.UpdateOTelDestination(ctx, &d, &sealed); err != nil {
		return nil, err
	}
	m.NotifyConfigChanged()
	return m.Get(ctx, os, id)
}

// Delete removes a destination and triggers a config resync.
func (m *Manager) Delete(ctx context.Context, os store.OrgStore, id string) error {
	if err := os.DeleteOTelDestination(ctx, id); err != nil {
		return err
	}
	m.NotifyConfigChanged()
	return nil
}

// Test sends one synthetic OTLP probe (traces/metrics/logs) with no retries and a 10s timeout.
func (m *Manager) Test(ctx context.Context, os store.OrgStore, id string) (core.OTelDestinationTestResult, error) {
	d, err := os.OTelDestination(ctx, id)
	if err != nil {
		return core.OTelDestinationTestResult{}, err
	}
	headers, err := m.openHeaders(ctx, os.OrgID(), id)
	if err != nil {
		return core.OTelDestinationTestResult{}, err
	}
	sig := core.OTelSignalTraces
	if len(d.Signals) > 0 {
		sig = d.Signals[0]
	}

	timeout := m.cfg.TestTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var res core.OTelDestinationTestResult
	if d.TargetType == core.OTelTargetService {
		addr, rerr := m.resolveServiceBackend(tctx, os.OrgID(), d.TargetServiceID, d.TargetPort, "")
		if rerr != nil {
			res = core.OTelDestinationTestResult{OK: false, ErrorClass: ClassUnavailable}
		} else if d.Protocol == core.OTelProtocolGRPC {
			res = m.sendTestGRPC(tctx, addr, false, headers, sig)
		} else {
			res = m.sendTestHTTP(tctx, "http://"+addr+"/v1/"+sig, false, headers, sig)
		}
	} else {
		e, perr := parseExternalEndpoint(d.Protocol, d.Endpoint)
		if perr != nil {
			res = core.OTelDestinationTestResult{OK: false, ErrorClass: ClassRejected}
		} else if d.Protocol == core.OTelProtocolGRPC {
			res = m.sendTestGRPC(tctx, e.host, true, headers, sig)
		} else {
			res = m.sendTestHTTP(tctx, strings.TrimRight(e.url.String(), "/")+"/v1/"+sig, true, headers, sig)
		}
	}

	now := m.now()
	if res.OK {
		_ = os.PutOTelDestinationDelivery(ctx, d.ID, now, time.Time{}, "")
	} else {
		_ = os.PutOTelDestinationDelivery(ctx, d.ID, time.Time{}, now, res.ErrorClass)
	}
	return res, nil
}

func (m *Manager) syntheticProbePayload(signal string) (proto.Message, error) {
	nowNS := uint64(m.now().UnixNano())
	res := &resourcepb.Resource{
		Attributes: []*commonpb.KeyValue{
			{Key: "service.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "berth-otel-test"}}},
		},
	}
	scope := &commonpb.InstrumentationScope{Name: "berth-otel-probe", Version: m.cfg.Version}
	switch signal {
	case core.OTelSignalMetrics:
		return &colmetricspb.ExportMetricsServiceRequest{
			ResourceMetrics: []*metricspb.ResourceMetrics{{
				Resource: res,
				ScopeMetrics: []*metricspb.ScopeMetrics{{
					Scope: scope,
					Metrics: []*metricspb.Metric{{
						Name: "berth.otel.test",
						Data: &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{
							DataPoints: []*metricspb.NumberDataPoint{{
								TimeUnixNano: nowNS,
								Value:        &metricspb.NumberDataPoint_AsInt{AsInt: 1},
							}},
						}},
					}},
				}},
			}},
		}, nil
	case core.OTelSignalLogs:
		return &collogspb.ExportLogsServiceRequest{
			ResourceLogs: []*logspb.ResourceLogs{{
				Resource: res,
				ScopeLogs: []*logspb.ScopeLogs{{
					Scope: scope,
					LogRecords: []*logspb.LogRecord{{
						TimeUnixNano:         nowNS,
						ObservedTimeUnixNano: nowNS,
						SeverityNumber:       logspb.SeverityNumber_SEVERITY_NUMBER_INFO,
						SeverityText:         "INFO",
						Body:                 &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "Berth OTel destination test"}},
					}},
				}},
			}},
		}, nil
	default:
		return &coltracepb.ExportTraceServiceRequest{
			ResourceSpans: []*tracepb.ResourceSpans{{
				Resource: res,
				ScopeSpans: []*tracepb.ScopeSpans{{
					Scope: scope,
					Spans: []*tracepb.Span{{
						TraceId:           []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
						SpanId:            []byte{1, 2, 3, 4, 5, 6, 7, 8},
						Name:              "berth.otel.test",
						Kind:              tracepb.Span_SPAN_KIND_INTERNAL,
						StartTimeUnixNano: nowNS,
						EndTimeUnixNano:   nowNS + uint64(time.Millisecond),
					}},
				}},
			}},
		}, nil
	}
}

func (m *Manager) sendTestHTTP(ctx context.Context, targetURL string, external bool, headers map[string]string, signal string) core.OTelDestinationTestResult {
	msg, err := m.syntheticProbePayload(signal)
	if err != nil {
		return core.OTelDestinationTestResult{OK: false, ErrorClass: ClassRejected}
	}
	raw, err := proto.Marshal(msg)
	if err != nil {
		return core.OTelDestinationTestResult{OK: false, ErrorClass: ClassRejected}
	}
	var body bytes.Buffer
	zw := gzip.NewWriter(&body)
	_, _ = zw.Write(raw)
	_ = zw.Close()

	dialer := &net.Dialer{Timeout: 10 * time.Second}
	if external && !m.cfg.AllowPrivate {
		dialer.Control = m.publicGuard().Control
	}
	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: m.cfg.RootCAs},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	client := &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer client.CloseIdleConnections()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, &body)
	if err != nil {
		return core.OTelDestinationTestResult{OK: false, ErrorClass: ClassRejected}
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("User-Agent", "berth-otel")

	resp, err := client.Do(req)
	if err != nil {
		return core.OTelDestinationTestResult{OK: false, ErrorClass: classifyNetError(err)}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return core.OTelDestinationTestResult{OK: true, StatusCode: resp.StatusCode}
	}
	return core.OTelDestinationTestResult{
		OK:         false,
		StatusCode: resp.StatusCode,
		ErrorClass: classifyHTTPStatus(resp.StatusCode),
	}
}

func (m *Manager) sendTestGRPC(ctx context.Context, addr string, external bool, headers map[string]string, signal string) core.OTelDestinationTestResult {
	msg, err := m.syntheticProbePayload(signal)
	if err != nil {
		return core.OTelDestinationTestResult{OK: false, ErrorClass: ClassRejected}
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	if external && !m.cfg.AllowPrivate {
		dialer.Control = m.publicGuard().Control
	}
	var creds credentials.TransportCredentials
	if external {
		host, _, _ := net.SplitHostPort(addr)
		creds = credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: m.cfg.RootCAs})
	} else {
		creds = insecure.NewCredentials()
	}
	conn, err := grpc.NewClient("passthrough:///"+addr,
		grpc.WithNoProxy(),
		grpc.WithTransportCredentials(creds),
		grpc.WithContextDialer(func(ctx context.Context, a string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", a)
		}),
		grpc.WithUserAgent("berth-otel"),
		grpc.WithDefaultCallOptions(grpc.UseCompressor(grpcgzip.Name)),
	)
	if err != nil {
		return core.OTelDestinationTestResult{OK: false, ErrorClass: ClassRejected}
	}
	defer conn.Close()

	md := metadata.MD{}
	for k, v := range headers {
		md.Set(strings.ToLower(k), v)
	}
	outCtx := metadata.NewOutgoingContext(ctx, md)
	switch signal {
	case core.OTelSignalMetrics:
		_, err = colmetricspb.NewMetricsServiceClient(conn).Export(outCtx, msg.(*colmetricspb.ExportMetricsServiceRequest))
	case core.OTelSignalLogs:
		_, err = collogspb.NewLogsServiceClient(conn).Export(outCtx, msg.(*collogspb.ExportLogsServiceRequest))
	default:
		_, err = coltracepb.NewTraceServiceClient(conn).Export(outCtx, msg.(*coltracepb.ExportTraceServiceRequest))
	}
	if err == nil {
		return core.OTelDestinationTestResult{OK: true}
	}
	return core.OTelDestinationTestResult{OK: false, ErrorClass: classifyGRPCError(err)}
}

func classifyHTTPStatus(code int) string {
	switch code {
	case http.StatusTooManyRequests:
		return ClassRateLimited
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return ClassUnavailable
	case http.StatusUnauthorized, http.StatusForbidden:
		return ClassAuth
	default:
		if code >= 500 {
			return ClassServer
		}
		return ClassRejected
	}
}

func classifyNetError(err error) string {
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var unk x509.UnknownAuthorityError
	var host x509.HostnameError
	var inv x509.CertificateInvalidError
	var rec tls.RecordHeaderError
	var alert tls.AlertError
	var ne net.Error
	switch {
	case errors.Is(err, outbound.ErrPrivateAddress) || strings.Contains(err.Error(), outbound.ErrPrivateAddress.Error()):
		return ClassBlocked
	case errors.As(err, &dns):
		return ClassDNS
	case errors.As(err, &cert) || errors.As(err, &unk) || errors.As(err, &host) || errors.As(err, &inv) || errors.As(err, &rec) || errors.As(err, &alert):
		return ClassTLS
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()):
		return ClassTimeout
	default:
		return ClassNetwork
	}
}

func classifyGRPCError(err error) string {
	st, ok := status.FromError(err)
	if !ok {
		return classifyNetError(err)
	}
	switch st.Code() {
	case codes.Unavailable:
		msg := st.Message()
		if strings.Contains(msg, outbound.ErrPrivateAddress.Error()) {
			return ClassBlocked
		}
		if strings.Contains(msg, "no such host") {
			return ClassDNS
		}
		if strings.Contains(msg, "tls:") || strings.Contains(msg, "x509:") || strings.Contains(msg, "certificate") {
			return ClassTLS
		}
		return ClassUnavailable
	case codes.ResourceExhausted:
		return ClassRateLimited
	case codes.Canceled, codes.DeadlineExceeded:
		return ClassTimeout
	case codes.Unauthenticated, codes.PermissionDenied:
		return ClassAuth
	case codes.Internal, codes.Unknown:
		return ClassServer
	default:
		return ClassRejected
	}
}
