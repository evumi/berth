package edge

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"hash/fnv"
	"io"
	"net/http"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/evumi/berth/internal/flags"
)

const (
	flagsPath          = "/_berth/flags"
	flagsCookieBase    = "berth_ff_id"
	flagsCookieMaxAge  = 365 * 24 * 3600
	flagsMaxBodyBytes  = 8 << 10
	flagsMaxAttrs      = 16
	flagsMaxAttrKey    = 64
	flagsMaxAttrVal    = 256
	flagsMaxKeys       = 64
	flagsIPRateLimit   = 60 // per IP per 10s window
	flagsHostRateLimit = 600
	flagsRateWindowSec = 10
)

var validVisitorIDRE = regexp.MustCompile(`^[A-Za-z0-9_-]{16,44}$`)

type edgeFlagsPost struct {
	Attributes map[string]string `json:"attributes,omitempty"`
	Keys       []string          `json:"keys,omitempty"`
}

type edgeFlagsResponse struct {
	Digest string                      `json:"digest"`
	Flags  map[string]flags.EdgeResult `json:"flags"`
}

func decodeEdgeFlags(raw []byte) (*flags.EdgePayload, error) {
	return flags.ParseEdgePayload(raw)
}

func mintVisitorID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func signVisitorCookie(rawID, host string, key []byte) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte("berth-ff-v1:"))
	_, _ = mac.Write([]byte(host))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(rawID))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:16])
	return rawID + "." + sig
}

func verifyVisitorCookie(val, host string, key []byte) (string, bool) {
	if len(key) < 16 {
		return "", false
	}
	rawID, sig, ok := strings.Cut(val, ".")
	if !ok || !validVisitorIDRE.MatchString(rawID) || len(sig) == 0 || len(sig) > 32 {
		return "", false
	}
	expected := signVisitorCookie(rawID, host, key)
	if !hmac.Equal([]byte(val), []byte(expected)) {
		return "", false
	}
	return rawID, true
}

func flagsHostBucketCode(host string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(host))
	// Offset well clear of low integer codes (1 = per-IP bucket).
	return int(h.Sum32()&0x7fffffff) + 1000
}

// serveFlags handles GET and POST /_berth/flags for client-exposed feature flags.
// Only flags explicitly marked client_exposed=true exist in e.flags; rules and salts are
// evaluated in memory and never returned to the browser. Overrides and internal_variant are
// stripped before reaching Edge, and the anonymous visitor ID cookie is HMAC-signed and
// host-bound so clients cannot forge bucketing identities.
func (s *Server) serveFlags(w http.ResponseWriter, r *http.Request, t *table, e *hostEntry, host string, secure bool, rid string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Vary", "Cookie")

	// Hosts without client-exposed flags (or currently sleeping/waking) do not expose /_berth/flags.
	if e.cfg.GetWake() || e.flags == nil || len(e.flags.Flags) == 0 {
		http.NotFound(w, r)
		return
	}

	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, HEAD, POST")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.Method == http.MethodPost && !sameOrigin(r, secure) {
		http.Error(w, "cross-origin flags request refused", http.StatusForbidden)
		return
	}

	r = withClientIPCache(r)
	if e.attackMode != nil {
		if !s.checkAttackMode(w, r, t, e, host, secure, rid) {
			return
		}
	}
	if e.cfg.GetProtected() {
		if _, ok := s.gate(w, r, t, e, host, secure, rid); !ok {
			return
		}
	}

	// Enforce per-IP, per-host rate limits and global concurrency cap before body/hash work.
	if s.flagsRate != nil {
		ipStr, _ := resolveClientIP(r, e.clientPolicy())
		addr, err := netip.ParseAddr(ipStr)
		if err != nil {
			addr = netip.AddrFrom4([4]byte{127, 0, 0, 1})
		}
		if limited, retry := s.flagsRate.hit(1, flagsIPRateLimit, flagsRateWindowSec, addr); limited {
			w.Header().Set("Retry-After", strconv.Itoa(max(1, retry)))
			http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
			return
		}
		hostIP := netip.AddrFrom4([4]byte{127, 0, 0, 1})
		if limited, retry := s.flagsRate.hit(flagsHostBucketCode(host), flagsHostRateLimit, flagsRateWindowSec, hostIP); limited {
			w.Header().Set("Retry-After", strconv.Itoa(max(1, retry)))
			http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
			return
		}
	}
	// The body is received before a slot is taken: the slots are shared by every site on the
	// node, and how long a client takes to send must not keep one.
	var raw []byte
	if r.Method == http.MethodPost && r.Body != nil {
		// Best effort: a response writer without deadlines still has the size limit.
		controller := http.NewResponseController(w)
		_ = controller.SetReadDeadline(time.Now().Add(bodyReceiveTimeout))
		var err error
		raw, err = io.ReadAll(io.LimitReader(r.Body, flagsMaxBodyBytes+1))
		_ = controller.SetReadDeadline(time.Time{})
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if len(raw) > flagsMaxBodyBytes {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
	}

	if s.flagsInflight != nil {
		select {
		case s.flagsInflight <- struct{}{}:
			defer func() { <-s.flagsInflight }()
		default:
			w.Header().Set("Retry-After", "1")
			http.Error(w, "too many concurrent requests", http.StatusTooManyRequests)
			return
		}
	}

	var keys []string
	var attrs map[string]string

	if r.Method == http.MethodPost {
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

	key := t.flagsKey
	if len(key) < 16 {
		key = s.localPowKey
	}
	rawCookie := cookie(r, flagsCookieBase, secure)
	visitorID, ok := verifyVisitorCookie(rawCookie, host, key)
	if !ok {
		visitorID = mintVisitorID()
		setCookie(w, flagsCookieBase, signVisitorCookie(visitorID, host, key), flagsCookieMaxAge, secure)
	}

	if attrs == nil {
		attrs = map[string]string{}
	}
	attrs["host"] = host

	digest := e.flags.Digest
	if digest == "" {
		digest = flags.Digest(flags.Empty)
	}
	resp := edgeFlagsResponse{
		Digest: digest,
		Flags:  flags.EvaluateEdge(flags.Document{Flags: e.flags.Flags}, visitorID, attrs, keys),
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_ = json.NewEncoder(w).Encode(resp)
	}
}
