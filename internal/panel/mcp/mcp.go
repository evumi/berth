// Package mcp serves the panel's remote MCP endpoint (/mcp, Streamable HTTP, stateless). The
// tools are cli/mcpserver's, the same as `berth mcp`; their Doer here dispatches each call
// in-process into the /api/v1 handler with the caller's own bearer token, so authentication,
// scopes, roles, org binding, rate limits and audits all run exactly as for the CLI. This
// package never touches the store.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/evumi/berth/cli/mcpserver"
	"github.com/evumi/berth/internal/core"
	"github.com/evumi/berth/internal/panel/auth"
	"github.com/evumi/berth/internal/panel/oauth"
	"github.com/evumi/berth/internal/panel/store"
)

const (
	// Path is where Handler is mounted.
	Path = "/mcp"
	// MetadataPath is the RFC 9728 protected resource metadata; MetadataPath+Path names /mcp.
	MetadataPath = "/.well-known/oauth-protected-resource"

	maxRequestBytes = 1 << 20
	// maxResponseBytes bounds what one dispatched call may return before the tools truncate it.
	maxResponseBytes = 4 << 20
	defaultRate      = 120
)

// Settings are the operator's switches (panel flags).
type Settings struct {
	Enabled bool
	// MaxResultBytes is where tool results are truncated (0: 24 KiB).
	MaxResultBytes int
	// ScopeChallenge answers a call that lacks a scope with HTTP 403 and an
	// insufficient_scope challenge instead of a tool error.
	ScopeChallenge bool
	// RateLimit is tool calls per user per minute (0: 120).
	RateLimit int
}

// Config wires the endpoint.
type Config struct {
	// API is the /api/v1 handler (api.New); every tool call goes through it.
	API      http.Handler
	Bearer   auth.BearerAuthenticator
	PanelURL func() string
	Version  string
	Settings Settings
	Now      func() time.Time
	Log      *slog.Logger
}

// Handler serves /mcp.
type Handler struct {
	cfg     Config
	sdk     *sdk.StreamableHTTPHandler
	limiter *limiter
}

type serverKey struct{}

// New builds the endpoint.
func New(cfg Config) *Handler {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Settings.RateLimit <= 0 {
		cfg.Settings.RateLimit = defaultRate
	}
	h := &Handler{cfg: cfg, limiter: newLimiter(cfg.Settings.RateLimit, time.Minute, cfg.Now)}
	h.sdk = sdk.NewStreamableHTTPHandler(func(r *http.Request) *sdk.Server {
		s, _ := r.Context().Value(serverKey{}).(*sdk.Server)
		return s
	}, &sdk.StreamableHTTPOptions{
		Stateless: true,
		// Only a bearer token authenticates here, so a rebound DNS name gains nothing; and
		// Traefik reaches the panel on loopback with the public Host.
		DisableLocalhostProtection:   true,
		MaxRequestBodyBytes:          maxRequestBytes,
		PropagateRequestCancellation: true,
		Logger:                       cfg.Log,
	})
	return h
}

// Resource is the resource identifier of /mcp (RFC 8707): the panel URL + Path.
func (h *Handler) Resource() string { return Resource(h.cfg.PanelURL()) }

// Resource is the /mcp resource identifier for a panel URL.
func Resource(panelURL string) string { return strings.TrimSuffix(panelURL, "/") + Path }

// MetadataURL is where /mcp's protected resource metadata lives.
func MetadataURL(panelURL string) string {
	return strings.TrimSuffix(panelURL, "/") + MetadataPath + Path
}

// CORS lets any origin call /mcp: only an Authorization header authenticates, and browsers
// never attach one on their own, so a cross-site page gets nothing it could not get itself.
// Credentials are never allowed.
func CORS(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, Mcp-Protocol-Version, Mcp-Session-Id, Last-Event-ID")
	h.Set("Access-Control-Expose-Headers", "WWW-Authenticate, Mcp-Session-Id")
	h.Set("Access-Control-Max-Age", "600")
	h.Add("Vary", "Origin")
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	CORS(w)
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !h.cfg.Settings.Enabled {
		writeJSONError(w, http.StatusNotFound, "not_found", "the MCP endpoint is turned off on this panel")
		return
	}
	// The session cookie never authenticates /mcp, and it is not passed on.
	tok, ok := bearer(r)
	if !ok {
		h.unauthorized(w, "", "a bearer token is required")
		return
	}
	b, err := h.cfg.Bearer.AuthenticateBearer(r.Context(), tok)
	if err != nil {
		if errors.Is(err, core.ErrUnauthorized) || errors.Is(err, core.ErrNotFound) {
			h.unauthorized(w, "invalid_token", "the access token is invalid or expired")
			return
		}
		h.cfg.Log.ErrorContext(r.Context(), "mcp authenticate", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	if b.IsMachine() || (b.Resource != "" && b.Resource != store.OAuthResourceMCP) {
		h.unauthorized(w, "invalid_token", "the access token is not for this resource")
		return
	}
	var ch *challenge
	if h.cfg.Settings.ScopeChallenge && r.Method == http.MethodPost {
		ch = &challenge{clientID: b.ClientID, have: b.Scopes}
	}
	d := &dispatcher{api: h.cfg.API, bearer: b, authorization: r.Header.Get("Authorization"), remoteAddr: r.RemoteAddr, host: r.Host,
		userAgent: r.UserAgent(), forwardedFor: r.Header.Get("X-Forwarded-For"), forwardedProto: r.Header.Get("X-Forwarded-Proto"), challenge: ch}
	srv := mcpserver.New(mcpserver.Options{
		Doer: d, Version: h.cfg.Version, Panel: strings.TrimSuffix(h.cfg.PanelURL(), "/"),
		HighRisk: r.URL.Query().Get("high_risk") == "1", Surface: mcpserver.SurfaceRemote,
		MaxResultBytes: h.cfg.Settings.MaxResultBytes, Logger: h.cfg.Log,
		GrantedScopes: b.Scopes, MissingScope: func(scope string) {
			if ch != nil {
				ch.missing(scope)
			}
		},
	})
	srv.AddReceivingMiddleware(h.toolCalls(b.User.ID))
	r = r.WithContext(context.WithValue(r.Context(), serverKey{}, srv))
	if ch == nil {
		h.sdk.ServeHTTP(w, r)
		return
	}
	cw := &challengeWriter{w: w, ch: ch, metadata: MetadataURL(h.cfg.PanelURL())}
	h.sdk.ServeHTTP(cw, r)
	cw.finish()
}

type toolKey struct{}

// ResourceReadTool is the tool name audits and logs give a resources/read.
const ResourceReadTool = "resources/read"

// toolCalls limits tool calls and resource reads per user and tells the dispatcher which tool
// is calling, so the API records every MCP action.
func (h *Handler) toolCalls(userID string) sdk.Middleware {
	return func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
			var tool string
			switch r := req.(type) {
			case *sdk.CallToolRequest:
				tool = r.Params.Name
			case *sdk.ReadResourceRequest:
				tool = ResourceReadTool
			default:
				return next(ctx, method, req)
			}
			if ok, wait := h.limiter.allow(userID); !ok {
				msg := "too many tool calls; retry in " + wait.Round(time.Second).String()
				if tool == ResourceReadTool {
					return nil, errors.New(msg)
				}
				return &sdk.CallToolResult{IsError: true, Content: []sdk.Content{&sdk.TextContent{Text: msg}}}, nil
			}
			return next(context.WithValue(ctx, toolKey{}, tool), method, req)
		}
	}
}

func bearer(r *http.Request) (string, bool) {
	v := r.Header.Get("Authorization")
	scheme, tok, ok := strings.Cut(v, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(tok) == "" {
		return "", false
	}
	return strings.TrimSpace(tok), true
}

// unauthorized is a 401 that tells an MCP client where to sign in (RFC 9728 §5.1).
func (h *Handler) unauthorized(w http.ResponseWriter, code, msg string) {
	v := `Bearer resource_metadata="` + MetadataURL(h.cfg.PanelURL()) + `", scope="` + strings.Join(oauth.MCPDefaultScopes(), " ") + `"`
	if code != "" {
		v += `, error="` + code + `"`
	}
	w.Header().Set("WWW-Authenticate", v)
	writeJSONError(w, http.StatusUnauthorized, "unauthorized", msg)
}

func writeJSONError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

// limiter allows n events per user and window.
type limiter struct {
	mu     sync.Mutex
	n      int
	window time.Duration
	now    func() time.Time
	users  map[string]*bucket
}

type bucket struct {
	start time.Time
	count int
}

func newLimiter(n int, window time.Duration, now func() time.Time) *limiter {
	return &limiter{n: n, window: window, now: now, users: map[string]*bucket{}}
}

func (l *limiter) allow(user string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.now()
	if len(l.users) > 10000 {
		for k, b := range l.users {
			if t.Sub(b.start) >= l.window {
				delete(l.users, k)
			}
		}
	}
	b := l.users[user]
	if b == nil || t.Sub(b.start) >= l.window {
		b = &bucket{start: t}
		l.users[user] = b
	}
	if b.count >= l.n {
		return false, b.start.Add(l.window).Sub(t)
	}
	b.count++
	return true, 0
}

// MetadataHandler serves the protected resource metadata of /mcp (RFC 9728) at MetadataPath
// and MetadataPath+Path. Everything follows the panel's current URL.
func (h *Handler) MetadataHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		CORS(w)
		switch r.Method {
		case http.MethodOptions:
			w.WriteHeader(http.StatusNoContent)
			return
		case http.MethodGet, http.MethodHead:
		default:
			writeJSONError(w, http.StatusMethodNotAllowed, "invalid", "method not allowed")
			return
		}
		if !h.cfg.Settings.Enabled {
			writeJSONError(w, http.StatusNotFound, "not_found", "the MCP endpoint is turned off on this panel")
			return
		}
		panel := strings.TrimSuffix(h.cfg.PanelURL(), "/")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=300")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"resource":                 Resource(panel),
			"authorization_servers":    []string{panel + oauth.Path},
			"scopes_supported":         oauth.GrantableScopes(""),
			"bearer_methods_supported": []string{"header"},
			"resource_name":            "Berth",
		})
	})
}
