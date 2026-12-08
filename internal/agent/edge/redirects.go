package edge

import (
	"net/http"

	"github.com/evumi/berth/internal/agentpb"
	"github.com/evumi/berth/internal/core"
)

type redirectRule struct {
	target     string
	statusCode int
}

// compileRedirects builds a normalized exact-path lookup map from EdgeHost.Redirects.
// Invalid entries are skipped so one bad rule never takes a host down.
func compileRedirects(rules []*agentpb.EdgeRedirect) map[string]redirectRule {
	if len(rules) == 0 {
		return nil
	}
	out := make(map[string]redirectRule, min(len(rules), core.EdgeRedirectMaxPerService))
	for _, r := range rules {
		if len(out) >= core.EdgeRedirectMaxPerService {
			break
		}
		src, dst, code, err := core.NormalizeEdgeRedirect(r.GetSourcePath(), r.GetTargetUrl(), int(r.GetStatusCode()))
		if err != nil {
			continue
		}
		out[src] = redirectRule{target: dst, statusCode: code}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// serveRedirect checks exact-path service redirect rules for GET/HEAD requests.
func (s *Server) serveRedirect(w http.ResponseWriter, r *http.Request, e *hostEntry) bool {
	if e == nil || len(e.redirects) == 0 || e.cfg.GetWake() {
		return false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	norm := core.NormalizeEdgeRedirectPath(r.URL.Path)
	rule, ok := e.redirects[norm]
	if !ok {
		return false
	}
	w.Header().Set("Location", rule.target)
	w.WriteHeader(rule.statusCode)
	return true
}
