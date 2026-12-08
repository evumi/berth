package edge

import (
	"net/http"
	"strings"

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
// When the rule target has no query string of its own, incoming query parameters are
// passed through after stripping Berth share and sandbox access tokens.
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
	loc := buildRedirectLocation(rule.target, r.URL.RawQuery)
	if e.cfg.GetProtected() {
		privatize(w.Header())
	}
	w.Header().Set("Location", loc)
	w.WriteHeader(rule.statusCode)
	return true
}

func buildRedirectLocation(target, rawQuery string) string {
	if rawQuery == "" {
		return target
	}
	beforeHash := target
	hash := strings.IndexByte(target, '#')
	if hash >= 0 {
		beforeHash = target[:hash]
	}
	if strings.Contains(beforeHash, "?") {
		return target
	}
	cleanQuery, _, _ := cutParam(rawQuery, ShareParam)
	cleanQuery, _, _ = cutParam(cleanQuery, SandboxTokenParam)
	if cleanQuery == "" {
		return target
	}
	if hash >= 0 {
		return beforeHash + "?" + cleanQuery + target[hash:]
	}
	return target + "?" + cleanQuery
}
