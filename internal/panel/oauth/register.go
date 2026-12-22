package oauth

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"time"

	"github.com/zitadel/oidc/v3/pkg/op"

	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	// RegisterPath is dynamic client registration (RFC 7591), under Path.
	RegisterPath = "/register"
	// ASMetadataPath is the RFC 8414 authorization server metadata of the issuer Path.
	ASMetadataPath = "/.well-known/oauth-authorization-server" + Path

	registerPerIP     = 10
	registerWindow    = time.Hour
	maxRegisterBytes  = 16 << 10
	maxClients        = 10000
	clientUnusedAfter = 30 * 24 * time.Hour
)

// corsOpen lets browser-based clients read discovery and use the token and registration
// endpoints. None of them reads a cookie, so credentials are never allowed.
func corsOpen(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Mcp-Protocol-Version")
	h.Set("Access-Control-Max-Age", "600")
}

// Discovery is the issuer's metadata: op's document plus client ID metadata document support
// and, when registration is on, its endpoint. Served as RFC 8414 metadata and as OpenID
// discovery.
func (s *Service) Discovery(r *http.Request) map[string]any {
	rec := httptest.NewRecorder()
	req := r.Clone(r.Context())
	req.Method = http.MethodGet
	req.URL.Path = "/.well-known/openid-configuration"
	req.URL.RawPath = ""
	s.provider.ServeHTTP(rec, req)
	doc := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &doc)
	doc["code_challenge_methods_supported"] = []string{"S256"}
	doc["client_id_metadata_document_supported"] = true
	doc["token_endpoint_auth_methods_supported"] = []string{"none"}
	if s.dcr {
		doc["registration_endpoint"] = s.Issuer() + RegisterPath
	} else {
		delete(doc, "registration_endpoint")
	}
	return doc
}

func (s *Service) serveDiscovery(w http.ResponseWriter, r *http.Request) {
	corsOpen(w)
	switch r.Method {
	case http.MethodOptions:
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodGet, http.MethodHead:
	default:
		writeOAuthError(w, http.StatusMethodNotAllowed, "invalid_request", "method not allowed")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_ = json.NewEncoder(w).Encode(s.Discovery(r.WithContext(op.ContextWithIssuer(r.Context(), s.Issuer()))))
}

// MetadataHandler serves the RFC 8414 authorization server metadata; mount it at
// ASMetadataPath on the panel root.
func (s *Service) MetadataHandler() http.Handler { return http.HandlerFunc(s.serveDiscovery) }

type registration struct {
	RedirectURIs            []string `json:"redirect_uris"`
	ClientName              string   `json:"client_name"`
	ClientURI               string   `json:"client_uri"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

// register is RFC 7591 for public clients: authorization code + PKCE and refresh tokens,
// https or loopback redirects. The client is unverified: its name is whatever it says.
func (s *Service) register(w http.ResponseWriter, r *http.Request) {
	corsOpen(w)
	w.Header().Set("Cache-Control", "no-store")
	switch {
	case r.Method == http.MethodOptions:
		w.WriteHeader(http.StatusNoContent)
		return
	case !s.dcr:
		writeOAuthError(w, http.StatusNotFound, "invalid_request", "client registration is turned off on this panel")
		return
	case r.Method != http.MethodPost:
		writeOAuthError(w, http.StatusMethodNotAllowed, "invalid_request", "method not allowed")
		return
	}
	ip := s.clientIP(r)
	if ok, wait := s.registrations.allow(ip); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		writeOAuthError(w, http.StatusTooManyRequests, "invalid_request", "too many registrations from this address; try again later")
		return
	}
	var req registration
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRegisterBytes))
	if err := dec.Decode(&req); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "the body must be a JSON client metadata object")
		return
	}
	if err := checkClientMetadata(req.TokenEndpointAuthMethod, req.GrantTypes, req.ResponseTypes); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", err.Error())
		return
	}
	redirects, err := checkRedirectURIs(req.RedirectURIs)
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", err.Error())
		return
	}
	c := &store.OAuthClient{ID: RegisteredPrefix + randomID(18), Name: cleanClientName(req.ClientName), ClientURI: cleanClientURI(req.ClientURI),
		RedirectURIs: redirects, CreatedIP: ip, CreatedAt: s.now()}
	if err := s.store.CreateOAuthClient(r.Context(), c, maxClients); err != nil {
		if errors.Is(err, core.ErrQuotaExceeded) {
			writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "too many registered clients")
			return
		}
		s.log.ErrorContext(r.Context(), "register oauth client", "err", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "internal error")
		return
	}
	s.log.InfoContext(r.Context(), "oauth client registered", "client_id", c.ID, "ip", ip)
	out := map[string]any{
		"client_id":                  c.ID,
		"client_id_issued_at":        c.CreatedAt.Unix(),
		"redirect_uris":              c.RedirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	}
	if c.Name != "" {
		out["client_name"] = c.Name
	}
	if c.ClientURI != "" {
		out["client_uri"] = c.ClientURI
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(out)
}

func writeOAuthError(w http.ResponseWriter, status int, code, desc string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "error_description": desc})
}

// windowLimiter allows n events per key and window.
const windowLimiterMaxKeys = 10000

type windowLimiter struct {
	mu        sync.Mutex
	n         int
	window    time.Duration
	maxKeys   int
	lastSweep time.Time
	now       func() time.Time
	keys      map[string]*window
}

type window struct {
	start time.Time
	count int
}

func newWindowLimiter(n int, d time.Duration, now func() time.Time) *windowLimiter {
	return &windowLimiter{n: n, window: d, maxKeys: windowLimiterMaxKeys, now: now, keys: map[string]*window{}}
}

func (l *windowLimiter) allow(key string) (bool, time.Duration) {
	key = auth.ClientBlock(key)
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.now()
	maxKeys := l.maxKeys
	if maxKeys <= 0 {
		maxKeys = windowLimiterMaxKeys
	}
	w, exists := l.keys[key]
	if !exists && len(l.keys) >= maxKeys {
		interval := max(l.window/4, time.Second)
		if l.lastSweep.IsZero() || t.Sub(l.lastSweep) >= interval {
			l.lastSweep = t
			for k, win := range l.keys {
				if t.Sub(win.start) >= l.window {
					delete(l.keys, k)
				}
			}
		}
		if len(l.keys) >= maxKeys {
			return false, l.window
		}
	}
	if w == nil || t.Sub(w.start) >= l.window {
		w = &window{start: t}
		l.keys[key] = w
	}
	if w.count >= l.n {
		return false, w.start.Add(l.window).Sub(t)
	}
	w.count++
	return true, 0
}
