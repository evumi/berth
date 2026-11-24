package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/evumi/berth/internal/panel/registrycheck"
)

// RegistryChecker probes an image anonymously (*registrycheck.Checker).
type RegistryChecker interface {
	Check(ctx context.Context, image string) (registrycheck.Result, error)
}

// The wizard checks as the person types (debounced); this is the ceiling per user.
const registryChecksPerMinute = 30

type registryCheckRequest struct {
	Image string `json:"image"`
}

type registryCheckResponse struct {
	Host string `json:"host"`
	// Public is "true", "false" or "unknown" as JSON true, false or the string "unknown".
	Public        any    `json:"public"`
	HasCredential bool   `json:"has_credential"`
	Reason        string `json:"reason,omitempty"`
}

// checkRegistryImage tells the wizard whether an image can be pulled without credentials and
// whether this org already has a pull credential for its registry. The probe is anonymous: no
// stored credential is ever sent, and only the registry host of this org's credentials is read.
func (s *server) checkRegistryImage(w http.ResponseWriter, r *http.Request) {
	var req registryCheckRequest
	if err := decode(w, r, &req, 4<<10); err != nil {
		s.writeError(w, r, err)
		return
	}
	image := strings.TrimSpace(req.Image)
	if image == "" {
		s.writeError(w, r, invalid("image", "image is required"))
		return
	}
	if ok, wait := s.registryChecks.allow(s.user(r).ID, s.now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		s.writeError(w, r, &Error{Status: http.StatusTooManyRequests, Code: codeRateLimited, Message: "too many registry checks; try again in a moment"})
		return
	}
	checker := s.d.RegistryChecker
	if checker == nil {
		s.defaultRegistryChecker.Do(func() { s.registryChecker = registrycheck.New() })
		checker = s.registryChecker
	}
	res, err := checker.Check(r.Context(), image)
	if errors.Is(err, registrycheck.ErrInvalidImage) {
		s.writeError(w, r, invalid("image", "image is not a valid image reference"))
		return
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	// Only this org's credentials count: the store is org scoped.
	creds, err := s.org(r).RegistryCredentials(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := registryCheckResponse{Host: res.Host, Reason: res.Reason}
	for _, c := range creds {
		if sameRegistry(c.Server, res.Host) {
			out.HasCredential = true
			break
		}
	}
	switch res.Public {
	case registrycheck.Public:
		out.Public = true
	case registrycheck.Private:
		out.Public = false
	default:
		out.Public = string(registrycheck.Unknown)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

// sameRegistry compares a credential's server with an image host, folding Docker Hub's names
// and an explicit :443 together.
func sameRegistry(a, b string) bool {
	return canonicalRegistryHost(a) == canonicalRegistryHost(b)
}

func canonicalRegistryHost(h string) string {
	h = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ":443")
	switch h {
	case "index.docker.io", "registry-1.docker.io", "registry.hub.docker.com":
		return "docker.io"
	}
	return h
}
