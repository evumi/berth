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
		route    otelwire.EdgeRoute
		rs       []*tracepb.ResourceSpans
		curRSIdx int
		curSSIdx int
		curRS    *tracepb.ResourceSpans
		curSS    *tracepb.ScopeSpans
		count    int
	}
	grouped := map[string]*routeBucket{}

	for rsIdx, rs := range req.GetResourceSpans() {
		resRouter := attrString(rs.GetResource().GetAttributes(), "traefik.router.name")
		for ssIdx, ss := range rs.GetScopeSpans() {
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
					b = &routeBucket{route: er, curRSIdx: -1, curSSIdx: -1}
					grouped[er.Router] = b
				}
				// Clone Resource/Scope once per (router, ResourceSpans, ScopeSpans) rather than
				// once per span, preserving strict per-tenant isolation with O(routers) clones.
				if b.curRSIdx != rsIdx {
					var resCopy *resourcepb.Resource
					if rs.Resource != nil {
						resCopy = proto.Clone(rs.Resource).(*resourcepb.Resource)
					} else {
						resCopy = &resourcepb.Resource{}
					}
					b.curRS = &tracepb.ResourceSpans{Resource: resCopy}
					b.rs = append(b.rs, b.curRS)
					b.curRSIdx = rsIdx
					b.curSSIdx = -1
					b.curSS = nil
				}
				if b.curSSIdx != ssIdx {
					var scopeCopy *commonpb.InstrumentationScope
					if ss.Scope != nil {
						scopeCopy = proto.Clone(ss.Scope).(*commonpb.InstrumentationScope)
					}
					b.curSS = &tracepb.ScopeSpans{Scope: scopeCopy}
					b.curRS.ScopeSpans = append(b.curRS.ScopeSpans, b.curSS)
					b.curSSIdx = ssIdx
				}
				b.curSS.Spans = append(b.curSS.Spans, sp)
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
	// Fast path: avoid allocating a new slice when no attributes are nil or sensitive.
	dropIdx := -1
	for i, kv := range kvs {
		if kv == nil || isSensitiveEdgeAttr(kv.Key) {
			dropIdx = i
			break
		}
	}
	if dropIdx < 0 {
		return kvs
	}
	out := make([]*commonpb.KeyValue, dropIdx, len(kvs)-1)
	copy(out, kvs[:dropIdx])
	for _, kv := range kvs[dropIdx+1:] {
		if kv == nil || isSensitiveEdgeAttr(kv.Key) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func hasPrefixASCIIFold(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != prefix[i] {
			return false
		}
	}
	return true
}

func isSensitiveEdgeAttr(key string) bool {
	if !hasPrefixASCIIFold(key, "http.request.header.") && !hasPrefixASCIIFold(key, "http.response.header.") {
		return false
	}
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
	return strings.Contains(k, "authorization") || strings.Contains(k, "cookie")
}
