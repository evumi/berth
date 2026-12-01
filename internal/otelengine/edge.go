package otelengine

import (
	"errors"
	"net/http"
	"strings"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/evumi/berth/internal/otelwire"
)

// handleEdgeTraces ingests OTLP/HTTP traces sent by the node's local Traefik v3 over
// loopback. Each span is demuxed to its owning tenant using traefik.router.name against
// PluginConfig.EdgeRoutes; unmatched routes are dropped immediately and sensitive HTTP
// headers (Authorization, Cookie, Set-Cookie) are stripped before RED, trace retention
// and egress processing.
func (e *Engine) handleEdgeTraces(w http.ResponseWriter, r *http.Request) {
	data, isJSON, err := readOTLPBody(r)
	if err != nil {
		if errors.Is(err, errTooLarge) {
			http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req coltracepb.ExportTraceServiceRequest
	if err := decodeOTLPMessage(data, isJSON, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if _, err := validateTraceRequest(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	e.stateMu.RLock()
	routes := e.state.edgeRoutes
	orgSlugs := e.state.orgSlugs
	nodeID := e.state.nodeID
	e.stateMu.RUnlock()

	if len(routes) == 0 {
		writeOTLPResponse(w, isJSON, &coltracepb.ExportTraceServiceResponse{})
		return
	}

	headerRouter := r.Header.Get(otelwire.HeaderEdgeRouter)

	type routeBucket struct {
		route otelwire.EdgeRoute
		rs    []*tracepb.ResourceSpans
		count int
	}
	grouped := map[string]*routeBucket{}

	for _, rs := range req.GetResourceSpans() {
		resRouter := attrString(rs.GetResource().GetAttributes(), "traefik.router.name")
		for _, ss := range rs.GetScopeSpans() {
			for _, sp := range ss.GetSpans() {
				router := attrString(sp.GetAttributes(), "traefik.router.name")
				if router == "" {
					router = resRouter
				}
				if router == "" {
					router = headerRouter
				}
				er, ok := matchEdgeRoute(routes, router)
				if !ok {
					e.dropped.Add(1)
					continue
				}
				// Strip sensitive HTTP headers from Traefik span attributes.
				sp.Attributes = stripSensitiveEdgeAttrs(sp.Attributes)

				b := grouped[er.Router]
				if b == nil {
					b = &routeBucket{route: er}
					grouped[er.Router] = b
				}
				// Clone minimal resource/scope wrapper for this tenant so tenants never share slices.
				var resCopy *resourcepb.Resource
				if rs.Resource != nil {
					resCopy = proto.Clone(rs.Resource).(*resourcepb.Resource)
				} else {
					resCopy = &resourcepb.Resource{}
				}
				var scopeCopy *commonpb.InstrumentationScope
				if ss.Scope != nil {
					scopeCopy = proto.Clone(ss.Scope).(*commonpb.InstrumentationScope)
				}
				b.rs = append(b.rs, &tracepb.ResourceSpans{
					Resource: resCopy,
					ScopeSpans: []*tracepb.ScopeSpans{{
						Scope: scopeCopy,
						Spans: []*tracepb.Span{sp},
					}},
				})
				b.count++
			}
		}
	}

	for _, b := range grouped {
		er := b.route
		orgSlug := er.OrgSlug
		if orgSlug == "" {
			orgSlug = orgSlugs[er.OrgID]
		}
		id := verifiedIdentity{
			OrgID:       er.OrgID,
			OrgSlug:     orgSlug,
			ProjectID:   er.ProjectID,
			ProjectSlug: er.ProjectSlug,
			EnvID:       er.EnvironmentID,
			EnvName:     er.EnvironmentName,
			EnvKind:     er.EnvironmentKind,
			ServiceID:   er.ServiceID,
			ServiceName: er.ServiceName,
			NodeID:      nodeID,
		}
		pol, hasPol, _, _ := e.lookupPolicy(id)
		if hasPol && !pol.Enabled {
			e.dropped.Add(uint64(b.count))
			continue
		}
		subReq := &coltracepb.ExportTraceServiceRequest{ResourceSpans: b.rs}
		e.processTraces(subReq, id, pol, hasPol, nil)
		e.spansIn.Add(uint64(b.count))
		e.agg.RecordLiveness(id.ServiceID, id.EnvID, uint64(b.count))
	}

	writeOTLPResponse(w, isJSON, &coltracepb.ExportTraceServiceResponse{})
}

func matchEdgeRoute(routes map[string]otelwire.EdgeRoute, router string) (otelwire.EdgeRoute, bool) {
	if router == "" {
		return otelwire.EdgeRoute{}, false
	}
	if er, ok := routes[router]; ok {
		return er, true
	}
	if base, _, ok := strings.Cut(router, "@"); ok && base != "" {
		if er, ok := routes[base]; ok {
			return er, true
		}
	}
	return otelwire.EdgeRoute{}, false
}

func stripSensitiveEdgeAttrs(kvs []*commonpb.KeyValue) []*commonpb.KeyValue {
	if len(kvs) == 0 {
		return kvs
	}
	out := make([]*commonpb.KeyValue, 0, len(kvs))
	for _, kv := range kvs {
		if kv == nil {
			continue
		}
		if isSensitiveEdgeAttr(kv.Key) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func isSensitiveEdgeAttr(key string) bool {
	k := strings.ToLower(key)
	switch k {
	case "http.request.header.authorization",
		"http.request.header.proxy-authorization",
		"http.request.header.proxy_authorization",
		"http.request.header.cookie",
		"http.request.header.x-api-key",
		"http.request.header.x_api_key",
		"http.response.header.set-cookie",
		"http.response.header.set_cookie",
		"http.request.header.set-cookie",
		"http.request.header.set_cookie":
		return true
	}
	if strings.HasPrefix(k, "http.request.header.") || strings.HasPrefix(k, "http.response.header.") {
		if strings.Contains(k, "authorization") || strings.Contains(k, "cookie") {
			return true
		}
	}
	return false
}
