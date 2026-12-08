package api

import (
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"

	"github.com/evumi/berth/internal/configdoc"
	"github.com/evumi/berth/internal/panel/analytics"
)

// enrollAnalytics is the call an Evumi instance makes to register as this panel's managed provider.
// It authenticates with a production config token, not a session, so it is mounted outside the
// session and CSRF groups. Attempts are limited per client IP and per token, refused ones included.
func (s *server) enrollAnalytics(w http.ResponseWriter, r *http.Request) {
	if s.enrollIPs != nil && !s.enrollIPs.Allow("ip:"+s.limiter.Client(r)) {
		w.Header().Set("Retry-After", "60")
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many enrollment attempts; wait before retrying"})
		return
	}
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || !configdoc.WellFormed(tok) {
		s.writeError(w, r, &Error{Status: http.StatusUnauthorized, Code: codeUnauthorized, Message: "a config token is required"})
		return
	}
	if s.d.Analytics == nil {
		s.writeError(w, r, unavailable("service analytics"))
		return
	}
	if allowed, wait := s.enrollLimiter.allow(hex.EncodeToString(configdoc.HashToken(tok)), s.now()); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many enrollment attempts; wait before retrying"})
		return
	}
	var req analytics.EnrollRequest
	if err := decode(w, r, &req, defaultBodyLimit); err != nil {
		s.writeError(w, r, err)
		return
	}
	resp, err := s.d.Analytics.Enroll(r.Context(), tok, req)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}
