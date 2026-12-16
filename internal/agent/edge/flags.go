package edge

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/evumi/berth/internal/flags"
)

const (
	flagsPath         = "/_berth/flags"
	flagsCookieBase   = "berth_ff_id"
	flagsCookieMaxAge = 365 * 24 * 3600
	flagsMaxBodyBytes = 8 << 10
	flagsMaxAttrs     = 16
	flagsMaxAttrKey   = 64
	flagsMaxAttrVal   = 256
	flagsMaxKeys      = 64
)

var validVisitorCookieRE = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)

type edgeFlagsPost struct {
	Attributes map[string]string `json:"attributes,omitempty"`
	Keys       []string          `json:"keys,omitempty"`
}

type edgeFlagsResponse struct {
	Version int64                       `json:"version"`
	Digest  string                      `json:"digest"`
	Flags   map[string]flags.EdgeResult `json:"flags"`
}

func decodeEdgeFlags(raw []byte) (*flags.EdgePayload, error) {
	return flags.ParseEdgePayload(raw)
}

func mintVisitorID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// serveFlags handles GET and POST /_berth/flags for client-exposed feature flags.
// Only flags explicitly marked client_exposed=true exist in e.flags; rules, salts, and
// overrides are evaluated in memory and never returned to the browser.
func (s *Server) serveFlags(w http.ResponseWriter, r *http.Request, t *table, e *hostEntry, host string, secure bool, rid string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Vary", "Cookie")
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, HEAD, POST")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.Method == http.MethodPost && !sameOrigin(r, secure) {
		http.Error(w, "cross-origin flags request refused", http.StatusForbidden)
		return
	}
	if e.cfg.GetProtected() {
		if _, ok := s.gate(w, r, t, e, host, secure, rid); !ok {
			return
		}
	}

	var keys []string
	var attrs map[string]string

	if r.Method == http.MethodPost {
		if r.Body != nil {
			raw, err := io.ReadAll(io.LimitReader(r.Body, flagsMaxBodyBytes+1))
			if err != nil {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			if len(raw) > flagsMaxBodyBytes {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			if len(strings.TrimSpace(string(raw))) > 0 {
				var req edgeFlagsPost
				if err := json.Unmarshal(raw, &req); err != nil {
					http.Error(w, "invalid JSON", http.StatusBadRequest)
					return
				}
				if len(req.Attributes) > flagsMaxAttrs {
					http.Error(w, "too many attributes", http.StatusBadRequest)
					return
				}
				if len(req.Keys) > flagsMaxKeys {
					http.Error(w, "too many keys", http.StatusBadRequest)
					return
				}
				if len(req.Attributes) > 0 {
					attrs = make(map[string]string, len(req.Attributes)+1)
					for k, v := range req.Attributes {
						k = strings.TrimSpace(k)
						if len(k) == 0 || len(k) > flagsMaxAttrKey || len(v) > flagsMaxAttrVal {
							http.Error(w, "invalid attribute", http.StatusBadRequest)
							return
						}
						attrs[k] = v
					}
				}
				keys = req.Keys
			}
		}
	} else if rawKeys := strings.TrimSpace(r.URL.Query().Get("keys")); rawKeys != "" {
		parts := strings.Split(rawKeys, ",")
		if len(parts) > flagsMaxKeys {
			http.Error(w, "too many keys", http.StatusBadRequest)
			return
		}
		for _, p := range parts {
			if p = strings.TrimSpace(p); p != "" {
				keys = append(keys, p)
			}
		}
	}

	visitorID := cookie(r, flagsCookieBase, secure)
	if !validVisitorCookieRE.MatchString(visitorID) {
		visitorID = mintVisitorID()
		setCookie(w, flagsCookieBase, visitorID, flagsCookieMaxAge, secure)
	}

	if attrs == nil {
		attrs = map[string]string{}
	}
	attrs["host"] = host

	resp := edgeFlagsResponse{
		Version: 0,
		Digest:  flags.Digest(flags.Empty),
		Flags:   map[string]flags.EdgeResult{},
	}
	if e.flags != nil {
		resp.Version = e.flags.Version
		resp.Digest = e.flags.Digest
		resp.Flags = flags.EvaluateEdge(flags.Document{Flags: e.flags.Flags}, visitorID, attrs, keys)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_ = json.NewEncoder(w).Encode(resp)
	}
}
